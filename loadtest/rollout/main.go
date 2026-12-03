// Command rollout checks that a rolling update drops no request: it sends steady traffic to a
// service through its NodePort (kube-proxy, like a real load balancer would) while
// `kubectl rollout restart` replaces every pod, and counts what the clients see.
//
//	make k8s-rollout-test                                   # booking-api, GET /v1/events
//	make k8s-rollout-test ARGS="-deployments booking-api,payment-api,booking-worker"
//
// Requests are made non-replayable on purpose: Go's transport silently retries an idempotent
// request whose kept-alive connection the server closed, which would hide exactly the failures
// this test is looking for.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	url         = flag.String("url", "http://localhost:30080/v1/events", "URL to request (GET)")
	workers     = flag.Int("workers", 20, "concurrent clients, each with its own keep-alive connection")
	deployments = flag.String("deployments", "booking-api", "comma-separated deployments to restart, one after the other (empty: traffic only, for a baseline)")
	namespace   = flag.String("namespace", "ticket-booking", "namespace of the deployments")
	kubectl     = flag.String("kubectl", "kubectl", "kubectl binary")
	kubeContext = flag.String("context", "kind-ticket-booking", "kubectl context")
	settle      = flag.Duration("settle", 5*time.Second, "traffic before the first and after the last rollout")
	timeout     = flag.Duration("timeout", 2*time.Second, "per-request timeout")
	verbose     = flag.Bool("v", false, "print every failed request with its time")
	keepAlive   = flag.Bool("keepalive", true, "reuse connections (false: a new TCP connection per request)")
)

type result struct {
	at      time.Time
	latency time.Duration
	failure string // "" when the request succeeded with 2xx
}

func main() {
	flag.Parse()
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	if err := waitOK(30 * time.Second); err != nil {
		return err
	}
	ctx, stop := context.WithCancel(context.Background())
	results := make(chan result, 4096)
	var sent atomic.Int64
	var wg sync.WaitGroup
	for range *workers {
		wg.Go(func() { client(ctx, results, &sent) })
	}
	var all []result
	collected := make(chan struct{})
	go func() {
		for r := range results {
			all = append(all, r)
		}
		close(collected)
	}()

	log.Printf("==> %d clients → %s", *workers, *url)
	time.Sleep(*settle)
	start := time.Now()
	for _, d := range strings.Split(*deployments, ",") {
		if d == "" { // -deployments "": baseline, traffic only
			continue
		}
		log.Printf("==> kubectl rollout restart deployment/%s", d)
		if err := kube("rollout", "restart", "deployment/"+d); err != nil {
			stop()
			return err
		}
		if err := kube("rollout", "status", "deployment/"+d, "--timeout=5m"); err != nil {
			stop()
			return err
		}
	}
	rolled := time.Since(start)
	time.Sleep(*settle)
	stop()
	wg.Wait()
	close(results)
	<-collected

	return report(all, rolled)
}

// client sends requests one after the other on its own keep-alive connection.
func client(ctx context.Context, out chan<- result, sent *atomic.Int64) {
	c := &http.Client{
		Timeout:   *timeout,
		Transport: &http.Transport{MaxIdleConnsPerHost: 1, IdleConnTimeout: 90 * time.Second, DisableKeepAlives: !*keepAlive},
	}
	for ctx.Err() == nil {
		// A non-nil body without GetBody makes the request non-replayable (no silent retry).
		req, err := http.NewRequestWithContext(context.WithoutCancel(ctx), http.MethodGet, *url, io.NopCloser(strings.NewReader("")))
		if err != nil {
			out <- result{failure: err.Error()}
			return
		}
		sent.Add(1)
		start := time.Now()
		resp, err := c.Do(req)
		r := result{at: start, latency: time.Since(start)}
		switch {
		case err != nil:
			r.failure = classify(err)
		default:
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode/100 != 2 {
				r.failure = fmt.Sprintf("HTTP %d", resp.StatusCode)
			}
		}
		out <- r
		time.Sleep(10 * time.Millisecond) // ~100 req/s per client
	}
}

func classify(err error) string {
	s := err.Error()
	for _, k := range []string{"connection refused", "connection reset", "EOF", "Client.Timeout", "broken pipe", "server closed idle connection"} {
		if strings.Contains(s, k) {
			return k
		}
	}
	return s
}

func report(all []result, rolled time.Duration) error {
	failures := map[string]int{}
	var lat []time.Duration
	for _, r := range all {
		if r.failure != "" {
			failures[r.failure]++
			continue
		}
		lat = append(lat, r.latency)
	}
	slices.Sort(lat)
	q := func(f float64) time.Duration {
		if len(lat) == 0 {
			return 0
		}
		return lat[int(f*float64(len(lat)-1))].Round(time.Microsecond * 100)
	}
	failed := len(all) - len(lat)
	log.Printf("==> %d requests, %d failed (rollouts took %s)", len(all), failed, rolled.Round(time.Second))
	log.Printf("    latency of successful requests: p50 %s  p99 %s  max %s", q(0.5), q(0.99), q(1))
	if failed == 0 {
		log.Print("PASS: no request was dropped during the rollout")
		return nil
	}
	kinds := make([]string, 0, len(failures))
	for k := range failures {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		log.Printf("    %6d × %s", failures[k], k)
	}
	if *verbose {
		for _, r := range all {
			if r.failure != "" {
				log.Printf("    at %s after %s: %s", r.at.Format("15:04:05.000"), r.latency.Round(time.Millisecond), r.failure)
			}
		}
	}
	return errors.New("FAIL: requests were dropped during the rollout")
}

func waitOK(d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, *url, nil)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode/100 == 2 {
				return nil
			}
		}
		if time.Now().After(deadline) {
			if err == nil {
				err = errors.New("no 2xx response")
			}
			return fmt.Errorf("%s not answering (is the cluster up? make tilt-up): %w", *url, err)
		}
		time.Sleep(time.Second)
	}
}

func kube(args ...string) error {
	//nolint:gosec // the binary and arguments come from this tool's own flags, run by the developer
	cmd := exec.CommandContext(context.Background(), *kubectl, append([]string{"--context", *kubeContext, "-n", *namespace}, args...)...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}
