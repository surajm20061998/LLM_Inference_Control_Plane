// Package main runs the inference proxy and its private demand endpoint.
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/activation"
)

func main() {
	var conf activation.Configuration
	var primary, candidate, tokenFile, health string
	flag.StringVar(&conf.Namespace, "namespace", "", "ModelDeployment namespace")
	flag.StringVar(&conf.Name, "name", "", "ModelDeployment name")
	flag.StringVar(&conf.UID, "uid", "", "ModelDeployment UID")
	flag.StringVar(&primary, "backend", "", "primary or shared backend URL")
	flag.StringVar(&candidate, "candidate", "", "Gateway canary backend URL")
	flag.StringVar(&health, "health-path", "/health", "serving backend readiness path")
	flag.StringVar(&tokenFile, "token-file", "/var/run/llmcp-activation/token", "mounted control credential")
	flag.DurationVar(&conf.WaitTimeout, "wait-timeout", 90*time.Second, "maximum cold request wait")
	flag.IntVar(&conf.MaxPending, "max-pending", 32, "maximum cold requests in flight")
	flag.Int64Var(&conf.MaxRequestBytes, "max-request-bytes", 262144, "maximum incoming body bytes")
	flag.Int64Var(&conf.MaxBufferedBytes, "max-buffered-bytes", 4194304, "maximum combined reserved body bytes")
	flag.Parse()
	conf.Token = func() ([]byte, error) { return os.ReadFile(tokenFile) }
	gate, err := activation.New(conf)
	if err != nil {
		log.Fatal(err)
	}
	target := backendURL(primary)
	canary := backendURL(candidate)
	primaryReady, canaryReady := readinessCheck(target, health), readinessCheck(canary, health)
	servers := []*http.Server{
		server(":8080", gate.Handler(target)),
		server(":8081", gate.Handler(canary)),
		server(":9090", gate.ControlHandler(func(ctx context.Context, candidate bool) bool {
			if candidate {
				return canaryReady(ctx)
			}
			return primaryReady(ctx)
		})),
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errs := make(chan error, len(servers))
	for _, srv := range servers {
		go func() { errs <- srv.ListenAndServe() }()
	}
	select {
	case <-ctx.Done():
	case <-errs:
		log.Print("Activator listener stopped")
	}
	gate.Stop()
	shutdown, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, srv := range servers {
		if err := srv.Shutdown(shutdown); err != nil {
			_ = srv.Close()
		}
	}
}

func backendURL(raw string) *url.URL {
	target, err := url.Parse(raw)
	if err != nil || target.Scheme != "http" || target.Hostname() == "" || target.User != nil ||
		target.Path != "" || target.RawQuery != "" || target.Fragment != "" {
		log.Fatal("Invalid activator backend URL")
	}
	return target
}

func readinessCheck(target *url.URL, health string) func(context.Context) bool {
	client := &http.Client{
		Timeout:       1500 * time.Millisecond,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	endpoint := target.JoinPath(health).String()
	return func(ctx context.Context) bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return false
		}
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode >= 200 && resp.StatusCode < 300
	}
}

func server(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr: addr, Handler: handler, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 10 * time.Second,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 64 << 10,
	}
}
