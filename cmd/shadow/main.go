// Package main serves bounded Gateway mirrors and exports aggregate quality evidence.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"syscall"
	"time"

	"k8s.io/utils/clock"
)

const chatEndpoint = "/v1/chat/completions"

type options struct {
	target, model, key     string
	pattern                *regexp.Regexp
	maxBytes               int64
	maxTokens, concurrency int
	timeout, retention     time.Duration
	labels                 string
}

func configuration() (options, error) {
	var o options
	flag.Int64Var(&o.maxBytes, "max-request-bytes", 16384, "maximum mirrored request body size")
	flag.IntVar(&o.maxTokens, "max-output-tokens", 128, "maximum candidate output tokens")
	flag.IntVar(&o.concurrency, "max-concurrency", 1, "maximum simultaneous evaluations")
	flag.DurationVar(&o.timeout, "timeout", 5*time.Second, "budget for one request")
	flag.DurationVar(&o.retention, "retention", 2*time.Minute, "aggregate evidence retention")
	flag.Parse()

	o.target = os.Getenv("LLMCP_SHADOW_TARGET")
	o.model = os.Getenv("LLMCP_SHADOW_MODEL")
	o.key = os.Getenv("LLMCP_SHADOW_ENGINE_KEY")
	pattern := os.Getenv("LLMCP_SHADOW_PATTERN")
	if err := o.validate(pattern); err != nil {
		return options{}, err
	}
	o.pattern = regexp.MustCompile(pattern)
	labels := []struct{ name, env string }{
		{"namespace", "LLMCP_SHADOW_NAMESPACE"},
		{"model_deployment", "LLMCP_SHADOW_DEPLOYMENT"},
		{"candidate_revision", "LLMCP_SHADOW_REVISION"},
		{"evaluation_run", "LLMCP_SHADOW_RUN"},
		{"dataset_version", "LLMCP_SHADOW_DATASET"},
		{"evaluator_version", "LLMCP_SHADOW_EVALUATOR"},
	}
	for _, label := range labels {
		value := os.Getenv(label.env)
		if value == "" {
			return options{}, errors.New("missing evaluation identity")
		}
		o.labels += label.name + "=" + strconv.Quote(value) + ","
	}
	o.labels = o.labels[:len(o.labels)-1]
	return o, nil
}

func (o options) validate(pattern string) error {
	target, err := url.Parse(o.target)
	if err != nil || target.Scheme != "http" || target.Hostname() == "" || target.User != nil ||
		target.Path != chatEndpoint || target.RawQuery != "" || target.Fragment != "" || o.model == "" {
		return errors.New("invalid candidate endpoint or model")
	}
	if o.maxBytes < 256 || o.maxBytes > 262144 || o.maxTokens < 1 || o.maxTokens > 512 ||
		o.concurrency < 1 || o.concurrency > 16 || o.timeout < time.Second || o.timeout > 30*time.Second ||
		o.retention < time.Second || o.retention > 10*time.Minute || o.retention%time.Second != 0 {
		return errors.New("invalid evaluator resource or time bounds")
	}
	if _, err := regexp.Compile(pattern); err != nil || len(pattern) == 0 || len(pattern) > 256 {
		return errors.New("invalid content pattern")
	}
	return nil
}

func main() {
	conf, err := configuration()
	if err != nil {
		log.Fatal(err)
	}
	evaluator := newEvaluator(conf, clock.RealClock{}.Now)
	requests := server(":8080", conf.timeout, evaluator)
	metrics := server(":9090", 5*time.Second, evaluator.metricsHandler())
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errs := make(chan error, 2)
	go func() { errs <- requests.ListenAndServe() }()
	go func() { errs <- metrics.ListenAndServe() }()

	select {
	case <-ctx.Done():
	case <-errs:
		log.Print("Shadow evaluator listener stopped")
	}
	shutdown, cancel := context.WithTimeout(context.Background(), conf.timeout)
	defer cancel()
	_ = requests.Shutdown(shutdown)
	_ = metrics.Shutdown(shutdown)
}

func server(addr string, timeout time.Duration, handler http.Handler) *http.Server {
	return &http.Server{
		Addr: addr, Handler: handler, ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout: timeout, WriteTimeout: timeout + time.Second,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 32 << 10,
	}
}
