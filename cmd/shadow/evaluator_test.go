package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

const (
	testPrompt   = `{"model":"fixture","messages":[{"role":"user","content":"private prompt"}],"max_tokens":9000}`
	testAnswer   = `{"choices":[{"message":{"role":"assistant","content":"approved"}}]}`
	engineBearer = "Bearer engine-secret"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func testEvaluator(now func() time.Time) *evaluator {
	conf := options{
		target: "http://candidate:8000" + chatEndpoint, model: "fixture", key: "engine-secret",
		pattern: regexp.MustCompile("^approved$"), maxBytes: 256, maxTokens: 32, concurrency: 1,
		timeout: time.Second, retention: 3 * time.Second, labels: `candidate_revision="r1"`,
	}
	return newEvaluator(conf, now)
}

func postCopy(e *evaluator, payload string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, chatEndpoint, strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer client-secret")
	req.Header.Set("Cookie", "session=client-cookie")
	w := httptest.NewRecorder()
	e.ServeHTTP(w, req)
	return w
}

func readMetrics(e *evaluator) string {
	w := httptest.NewRecorder()
	e.metricsHandler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return w.Body.String()
}

func TestEvaluatorScoresBoundedCopyAndExpiresOnlyAggregate(t *testing.T) {
	t.Parallel()
	now := time.Unix(1800, 0)
	e := testEvaluator(func() time.Time { return now })
	e.client.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Authorization") != engineBearer || req.Header.Get("Cookie") != "" {
			t.Error("candidate received original client credentials")
		}
		body, err := io.ReadAll(req.Body)
		if err != nil || !strings.Contains(string(body), `"max_tokens":32`) || strings.Contains(string(body), "9000") {
			t.Error("candidate token budget does not match the configured bound")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(testAnswer))}, nil
	})
	if w := postCopy(e, testPrompt); w.Code != http.StatusNoContent || w.Body.Len() != 0 {
		t.Fatalf("expected no candidate response in the mirror reply, got %d", w.Code)
	}
	metrics := readMetrics(e)
	if !strings.Contains(metrics, `llmcp_evaluation_samples{candidate_revision="r1"} 1`) ||
		!strings.Contains(metrics, `llmcp_evaluation_score{candidate_revision="r1"} 1`) {
		t.Fatal("expected one passing revision-scoped result")
	}
	for _, sensitive := range []string{"private prompt", "approved", "client-secret", "engine-secret", "client-cookie"} {
		if strings.Contains(metrics, sensitive) {
			t.Fatal("request or response content leaked into the exported aggregate")
		}
	}
	now = now.Add(3 * time.Second)
	if strings.Contains(readMetrics(e), "llmcp_evaluation_samples") {
		t.Fatal("expired evidence remained available")
	}
}

func TestEvaluatorSkipsStreamingToolsMalformedAndOversizedCopies(t *testing.T) {
	t.Parallel()
	e := testEvaluator(func() time.Time { return time.Unix(1800, 0) })
	e.client.Transport = transportFunc(func(_ *http.Request) (*http.Response, error) {
		t.Fatal("an ineligible copy was forwarded to the candidate")
		return nil, nil
	})
	for _, input := range []string{
		strings.Replace(testPrompt, `"max_tokens":9000`, `"stream":true`, 1),
		strings.Replace(testPrompt, `"max_tokens":9000`, `"tools":[{}]`, 1),
		strings.Replace(testPrompt, `"user"`, `"tool"`, 1),
		strings.Replace(testPrompt, `"private prompt"`, `[{"type":"image_url"}]`, 1),
		strings.Repeat("x", 257),
	} {
		if w := postCopy(e, input); w.Code != http.StatusUnprocessableEntity || w.Body.Len() != 0 {
			t.Fatalf("expected an empty rejected response, got %d", w.Code)
		}
	}
}

func TestEvaluatorDropsCopiesWhenAtCapacity(t *testing.T) {
	t.Parallel()
	e := testEvaluator(func() time.Time { return time.Unix(1800, 0) })
	entered := make(chan struct{})
	release := make(chan struct{})
	e.client.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
		close(entered)
		select {
		case <-release:
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(testAnswer))}, nil
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	})
	finished := make(chan struct{})
	t.Cleanup(func() {
		close(release)
		<-finished
	})
	go func() {
		postCopy(e, testPrompt)
		close(finished)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("first copy did not reach candidate")
	}
	if w := postCopy(e, testPrompt); w.Code != http.StatusTooManyRequests {
		t.Fatalf("expected a dropped copy at capacity, got %d", w.Code)
	}
	if !strings.Contains(readMetrics(e), `outcome="busy"} 1`) {
		t.Fatal("expected observable overload")
	}
}
