package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

const maxResponseBytes = 256 << 10

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model     string        `json:"model"`
	Messages  []chatMessage `json:"messages"`
	MaxTokens int           `json:"max_tokens"`
}

type evaluator struct {
	conf   options
	now    func() time.Time
	client *http.Client
	slots  chan struct{}
	counts [4]atomic.Uint64
	mu     sync.Mutex
	scores []scoreBucket
}

type scoreBucket struct {
	second        int64
	total, passed uint64
}

const (
	outcomeSkipped = iota
	outcomeBusy
	outcomeFailed
	outcomeScored
)

func newEvaluator(conf options, now func() time.Time) *evaluator {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &evaluator{
		conf: conf, now: now, slots: make(chan struct{}, conf.concurrency),
		scores: make([]scoreBucket, int(conf.retention/time.Second)),
		client: &http.Client{Transport: transport, Timeout: conf.timeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

func (e *evaluator) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost || req.URL.Path != chatEndpoint {
		http.NotFound(w, req)
		return
	}
	select {
	case e.slots <- struct{}{}:
		defer func() { <-e.slots }()
	default:
		e.counts[outcomeBusy].Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}

	ctx, cancel := context.WithTimeout(req.Context(), e.conf.timeout)
	defer cancel()
	payload, ok := e.shadowRequest(w, req)
	if !ok {
		e.counts[outcomeSkipped].Add(1)
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	score, ok := e.scoreCandidate(ctx, payload)
	if !ok {
		e.counts[outcomeFailed].Add(1)
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	e.record(score)
	e.counts[outcomeScored].Add(1)
	w.WriteHeader(http.StatusNoContent)
}

func (e *evaluator) shadowRequest(w http.ResponseWriter, req *http.Request) (chatRequest, bool) {
	contentType, _, _ := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if contentType != "application/json" || req.ContentLength > e.conf.maxBytes {
		return chatRequest{}, false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, e.conf.maxBytes))
	if err != nil {
		return chatRequest{}, false
	}
	var input struct {
		chatRequest
		Stream    bool            `json:"stream"`
		Tools     json.RawMessage `json:"tools"`
		Functions json.RawMessage `json:"functions"`
	}
	if json.Unmarshal(body, &input) != nil || input.Stream || len(input.Tools) != 0 || len(input.Functions) != 0 ||
		input.Model != e.conf.model || len(input.Messages) == 0 {
		return chatRequest{}, false
	}
	for _, message := range input.Messages {
		switch message.Role {
		case "system", "user", "assistant":
		default:
			return chatRequest{}, false
		}
	}
	// Rebuild the body from plain-text messages and operator-owned options.
	// Headers, tool metadata, multimodal inputs and client generation options
	// cannot influence the independent candidate request.
	input.MaxTokens = e.conf.maxTokens
	return input.chatRequest, true
}

func (e *evaluator) scoreCandidate(ctx context.Context, payload chatRequest) (bool, bool) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return false, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.conf.target, bytes.NewReader(encoded))
	if err != nil {
		return false, false
	}
	req.Header.Set("Content-Type", "application/json")
	if e.conf.key != "" {
		req.Header.Set("Authorization", "Bearer "+e.conf.key)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return false, false
	}
	defer resp.Body.Close() //nolint:errcheck // the evaluation already owns the outcome
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(body) > maxResponseBytes {
		return false, false
	}
	var answer struct {
		Choices []struct {
			Message *chatMessage `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(body, &answer) != nil || len(answer.Choices) == 0 || answer.Choices[0].Message == nil {
		return false, true
	}
	message := answer.Choices[0].Message
	return message.Content != "" && message.Role == "assistant" && e.conf.pattern.MatchString(message.Content), true
}

func (e *evaluator) record(passed bool) {
	second := e.now().Unix()
	e.mu.Lock()
	defer e.mu.Unlock()
	slot := &e.scores[second%int64(len(e.scores))]
	if slot.second != second {
		*slot = scoreBucket{second: second}
	}
	slot.total++
	if passed {
		slot.passed++
	}
}

func (e *evaluator) snapshot() scoreBucket {
	second := e.now().Unix()
	e.mu.Lock()
	defer e.mu.Unlock()
	var out scoreBucket
	for _, bucket := range e.scores {
		if bucket.second > second || second-bucket.second >= int64(len(e.scores)) {
			continue
		}
		out.total += bucket.total
		out.passed += bucket.passed
		out.second = max(out.second, bucket.second)
	}
	return out
}

func (e *evaluator) metricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = fmt.Fprintln(w, "# TYPE llmcp_shadow_requests_total counter")
		for i, name := range []string{"skipped", "busy", "failed", "scored"} {
			_, _ = fmt.Fprintf(w, "llmcp_shadow_requests_total{%s,outcome=%q} %d\n", e.conf.labels, name, e.counts[i].Load())
		}
		current := e.snapshot()
		if current.total == 0 {
			return
		}
		_, _ = fmt.Fprintln(w, "# TYPE llmcp_evaluation_samples gauge")
		_, _ = fmt.Fprintf(w, "llmcp_evaluation_samples{%s} %d\n", e.conf.labels, current.total)
		_, _ = fmt.Fprintln(w, "# TYPE llmcp_evaluation_score gauge")
		score := float64(current.passed) / float64(current.total)
		_, _ = fmt.Fprintf(w, "llmcp_evaluation_score{%s} %g\n", e.conf.labels, score)
		_, _ = fmt.Fprintln(w, "# TYPE llmcp_evaluation_completed_timestamp_seconds gauge")
		_, _ = fmt.Fprintf(w, "llmcp_evaluation_completed_timestamp_seconds{%s} %d\n", e.conf.labels, current.second)
	})
	return mux
}
