// Package activation implements the request gate shared by an activator's listeners.
package activation

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"k8s.io/utils/clock"
)

// Identity binds a demand observation to one Kubernetes resource.
type Identity struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	UID       string `json:"uid"`
}

// Demand is an atomic, current observation from one process.
type Demand struct {
	Identity
	Epoch      string `json:"epoch"`
	Observed   int64  `json:"observedUnixMillis"`
	Open       bool   `json:"open"`
	Pending    int    `json:"pending"`
	InFlight   int    `json:"inFlight"`
	IdleSince  int64  `json:"idleSinceUnixMillis"`
	IdleMillis int64  `json:"idleMillis"`
	Activity   uint64 `json:"activity"`
}

// Configuration provides bounded resource limits and a rotating credential source.
type Configuration struct {
	Identity
	Token            func() ([]byte, error)
	WaitTimeout      time.Duration
	MaxPending       int
	MaxRequestBytes  int64
	MaxBufferedBytes int64
}

// Gate coordinates traffic admission and controller-owned drain decisions.
type Gate struct {
	conf      Configuration
	mu        sync.Mutex
	state     Demand
	stopping  bool
	buffered  int64
	idleSince time.Time
	changed   chan struct{}
	registry  *prometheus.Registry
	wait      prometheus.Histogram
	outcomes  *prometheus.CounterVec
}

// New starts closed. Only an authenticated controller can open the gate.
func New(conf Configuration) (*Gate, error) {
	if conf.Namespace == "" || conf.Name == "" || conf.UID == "" || conf.Token == nil ||
		conf.WaitTimeout <= 0 || conf.MaxPending < 1 || conf.MaxRequestBytes < 1 ||
		conf.MaxBufferedBytes < conf.MaxRequestBytes {
		return nil, errors.New("invalid activator configuration")
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	registry := prometheus.NewRegistry()
	identity := prometheus.Labels{"namespace": conf.Namespace, "model_deployment": conf.Name}
	gate := &Gate{
		conf: conf, state: Demand{Identity: conf.Identity, Epoch: hex.EncodeToString(id[:])},
		changed: make(chan struct{}), registry: registry,
		wait: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:        "llmcp_activation_queue_wait_seconds",
			Help:        "Time a cold request waited before forwarding to a ready backend.",
			ConstLabels: identity, Buckets: []float64{0.1, 0.5, 1, 2, 5, 10, 30, 60, 120, 300},
		}),
		outcomes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "llmcp_activation_requests_total", Help: "Requests rejected or admitted by the activation gate.",
			ConstLabels: identity,
		}, []string{"outcome"}),
	}
	registry.MustRegister(gate.wait, gate.outcomes)
	return gate, nil
}

// ControlHandler exposes authenticated demand, the atomic drain operation, and metrics.
func (g *Gate) ControlHandler(ready func(context.Context, bool) bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.Handle("GET /metrics", g.auth(promhttp.HandlerFor(g.registry, promhttp.HandlerOpts{})))
	mux.Handle("GET /demand", g.auth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.writeDemand(w)
	})))
	mux.Handle("POST /drain", g.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if !g.matchesEpoch(r) || r.Header.Get("X-LLMCP-Activity") != strconv.FormatUint(g.state.Activity, 10) ||
			g.state.Pending != 0 || g.state.InFlight != 0 {
			w.WriteHeader(http.StatusConflict)
			return
		}
		g.state.Open = false
		g.writeDemand(w)
	})))
	mux.Handle("POST /open", g.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ready(r.Context(), r.Header.Get("X-LLMCP-Backend") == "candidate") {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		if !g.matchesEpoch(r) || g.stopping {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if !g.state.Open {
			g.state.Open = true
			g.markIdle()
			g.notify()
		}
		g.writeDemand(w)
	})))
	return mux
}

func (g *Gate) matchesEpoch(r *http.Request) bool {
	return r.Header.Get("If-Match") == g.state.Epoch
}

func (g *Gate) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, err := g.conf.Token()
		actual, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if err != nil || !bearer || len(token) < 32 || subtle.ConstantTimeCompare([]byte(actual), token) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// writeDemand requires the state lock.
func (g *Gate) writeDemand(w http.ResponseWriter) {
	state := g.state
	now := (clock.RealClock{}).Now()
	state.Observed = now.UnixMilli()
	if !g.idleSince.IsZero() {
		state.IdleSince = g.idleSince.UnixMilli()
		state.IdleMillis = now.Sub(g.idleSince).Milliseconds()
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(state)
}

func (g *Gate) notify() {
	close(g.changed)
	g.changed = make(chan struct{})
}

// Stop refuses new requests and wakes queued clients during graceful shutdown.
func (g *Gate) Stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stopping = true
	g.state.Open = false
	g.notify()
}

// Handler sends a request to exactly one serving backend and flushes responses incrementally.
func (g *Gate) Handler(target *url.URL) http.Handler {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	// A new upstream connection per client request prevents transport-level
	// replay on stale pooled connections, including requests with idempotency keys.
	transport.DisableKeepAlives = true
	proxy := &httputil.ReverseProxy{
		Rewrite:   func(r *httputil.ProxyRequest) { r.SetURL(target) },
		Transport: transport, FlushInterval: -1, ErrorLog: log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { unavailable(w) },
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.forward(w, r, proxy)
	})
}

func (g *Gate) forward(w http.ResponseWriter, r *http.Request, proxy http.Handler) {
	// SSE is an HTTP response stream. Upgrade tunnels have a different drain lifecycle.
	if r.Header.Get("Upgrade") != "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	reserve := r.ContentLength
	if reserve < 0 {
		reserve = g.conf.MaxRequestBytes
	}
	if reserve > g.conf.MaxRequestBytes {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	started := (clock.RealClock{}).Now()
	cold, status := g.reserve(reserve)
	if status != 0 {
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(status)
		return
	}
	pending := cold
	defer func() { g.release(reserve, pending) }()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, reserve))
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
		} else {
			w.WriteHeader(http.StatusBadRequest)
		}
		return
	}
	if cold {
		ctx, cancel := context.WithDeadline(r.Context(), started.Add(g.conf.WaitTimeout))
		defer cancel()
		if !g.await(ctx) {
			if r.Context().Err() == nil {
				g.outcomes.WithLabelValues("cold_timeout").Inc()
				unavailable(w)
			}
			return
		}
		pending = false
		g.wait.Observe((clock.RealClock{}).Since(started).Seconds())
	}
	g.outcomes.WithLabelValues("forwarded").Inc()
	if len(body) != 0 {
		r.Body = io.NopCloser(bytes.NewReader(body))
	} else {
		r.Body = http.NoBody
	}
	r.ContentLength = int64(len(body))
	r.TransferEncoding = nil
	r.GetBody = nil
	proxy.ServeHTTP(w, r)
}

func (g *Gate) reserve(size int64) (bool, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopping {
		return false, http.StatusServiceUnavailable
	}
	if size > g.conf.MaxBufferedBytes-g.buffered || !g.state.Open && g.state.Pending >= g.conf.MaxPending {
		g.outcomes.WithLabelValues("overflow").Inc()
		return false, http.StatusTooManyRequests
	}
	g.buffered += size
	g.state.Activity++
	g.idleSince = time.Time{}
	if g.state.Open {
		g.state.InFlight++
		return false, 0
	}
	g.state.Pending++
	return true, 0
}

func (g *Gate) await(ctx context.Context) bool {
	for ctx.Err() == nil {
		g.mu.Lock()
		switch {
		case g.stopping:
			g.mu.Unlock()
			return false
		case g.state.Open && ctx.Err() == nil:
			g.state.Pending--
			g.state.InFlight++
			g.mu.Unlock()
			return true
		}
		changed := g.changed
		g.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
	}
	return false
}

func (g *Gate) release(size int64, pending bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.buffered -= size
	if pending {
		g.state.Pending--
	} else {
		g.state.InFlight--
	}
	g.markIdle()
}

func (g *Gate) markIdle() {
	if g.state.Pending == 0 && g.state.InFlight == 0 {
		g.idleSince = (clock.RealClock{}).Now()
	}
}

func unavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	http.Error(w, "Inference backend unavailable", http.StatusServiceUnavailable)
}
