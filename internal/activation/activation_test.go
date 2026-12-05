package activation

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testToken = "unit-test-activation-credential-0000"

func testGate(t *testing.T, timeout time.Duration) *Gate {
	t.Helper()
	gate, err := New(Configuration{
		Identity:    Identity{Namespace: "models", Name: "smoke", UID: "test-resource"},
		Token:       func() ([]byte, error) { return []byte(testToken), nil },
		WaitTimeout: timeout, MaxPending: 1, MaxRequestBytes: 256, MaxBufferedBytes: 256,
	})
	if err != nil {
		t.Fatal(err)
	}
	return gate
}

func management(t *testing.T, handler http.Handler, path string, sample *Demand) *httptest.ResponseRecorder {
	t.Helper()
	method := http.MethodGet
	if sample != nil {
		method = http.MethodPost
	}
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	if sample != nil {
		req.Header.Set("If-Match", sample.Epoch)
		req.Header.Set("X-LLMCP-Activity", strconv.FormatUint(sample.Activity, 10))
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w
}

func demand(t *testing.T, handler http.Handler) Demand {
	t.Helper()
	var sample Demand
	w := management(t, handler, "/demand", nil)
	if err := json.Unmarshal(w.Body.Bytes(), &sample); err != nil || w.Code != http.StatusOK {
		t.Fatalf("demand response %d: %v", w.Code, err)
	}
	return sample
}

func waitDemand(t *testing.T, handler http.Handler, matches func(Demand) bool) Demand {
	t.Helper()
	until := time.Now().Add(3 * time.Second)
	for time.Now().Before(until) {
		if sample := demand(t, handler); matches(sample) {
			return sample
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("demand did not reach the expected state")
	return Demand{}
}

func TestColdGateBoundsQueueAndDoesNotDrainAnOpenStream(t *testing.T) {
	t.Parallel()
	gate := testGate(t, 4*time.Second)
	control := gate.ControlHandler(func(context.Context, bool) bool { return true })
	entered := make(chan struct{}, 2)
	release := make(chan struct{}, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		if err := http.NewResponseController(w).Flush(); err != nil {
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(backend.Close)
	defer func() {
		select {
		case release <- struct{}{}:
		default:
		}
	}()
	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	handler := gate.Handler(target)
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("first")))
		result <- w
	}()
	pending := waitDemand(t, control, func(d Demand) bool { return d.Pending == 1 })
	overflow := httptest.NewRecorder()
	handler.ServeHTTP(overflow, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("second")))
	if overflow.Code != http.StatusTooManyRequests || overflow.Header().Get("Retry-After") == "" {
		t.Fatal("expected a bounded queue with a retry response")
	}
	if w := management(t, control, "/open", &pending); w.Code != http.StatusOK {
		t.Fatalf("open returned HTTP %d", w.Code)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("backend did not receive the awaited request")
	}
	stream := waitDemand(t, control, func(d Demand) bool { return d.InFlight == 1 && d.Pending == 0 })
	if w := management(t, control, "/drain", &stream); w.Code != http.StatusConflict {
		t.Fatalf("expected drain conflict during streaming, got %d", w.Code)
	}
	release <- struct{}{}
	select {
	case w := <-result:
		if !strings.Contains(w.Body.String(), "data: [DONE]") {
			t.Fatal("the admitted request did not stream to completion")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the admitted stream did not finish")
	}
}

func TestCanceledAndExpiredColdRequestsNeverReachTheBackend(t *testing.T) {
	t.Parallel()
	gate := testGate(t, 80*time.Millisecond)
	control := gate.ControlHandler(func(context.Context, bool) bool { return true })
	var calls atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	t.Cleanup(backend.Close)
	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	handler := gate.Handler(target)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	canceled := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader("one"))
	handler.ServeHTTP(httptest.NewRecorder(), canceled)
	expired := httptest.NewRecorder()
	handler.ServeHTTP(expired, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("two")))
	current := demand(t, control)
	if expired.Code != http.StatusServiceUnavailable || calls.Load() != 0 || current.Pending != 0 || current.InFlight != 0 {
		t.Fatalf("expected expiry without execution or leaked demand, got %d with %+v", expired.Code, current)
	}
	stale := current
	stale.Activity--
	if w := management(t, control, "/drain", &stale); w.Code != http.StatusConflict {
		t.Fatal("a stale activity observation closed the gate")
	}
}
