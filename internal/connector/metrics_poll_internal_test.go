package connector

import (
	"context"
	"sync"
	"testing"
	"time"

	"mellomting/internal/backendmetrics"
	"mellomting/internal/config"
)

// A reading older than the bound is not shown: a draining attachment is
// never polled again and would otherwise keep its last report.
func TestStaleConnectorMetricsDropped(t *testing.T) {
	g := NewRegistry(config.Connectors{MaxConcurrency: 4}, nil, 1<<20, nil)
	a := &attachment{name: "connector-lab-1", counters: &counters{}, since: time.Now()}
	a.draining.Store(true)
	a.metrics.Store(&backendmetrics.Reading{Engine: "vllm", HasQueue: true, Running: 3, At: time.Now()})
	g.atts[a.name] = a
	if r := g.Snapshot(); len(r) != 1 || r[0].Metrics == nil {
		t.Fatalf("fresh reading not shown: %+v", r)
	}
	a.metrics.Store(&backendmetrics.Reading{Engine: "vllm", HasQueue: true, Running: 3,
		At: time.Now().Add(-backendmetrics.Stale - time.Second)})
	if r := g.Snapshot(); len(r) != 1 || r[0].Metrics != nil {
		t.Fatalf("stale reading shown: %+v", r[0].Metrics)
	}
}

// A slow connector holds one slot, not the others' schedule; no attachment
// is polled twice at once, and no more than maxMetricsPolls run.
func TestConnectorPollsConcurrentAndBounded(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	running, peak := 0, 0
	calls := map[*attachment]int{}
	slow := &attachment{name: "slow"}
	polls := newMetricsPolls(func(ctx context.Context, a *attachment) time.Duration {
		mu.Lock()
		running++
		peak = max(peak, running)
		calls[a]++
		mu.Unlock()
		if a == slow {
			<-release
		}
		mu.Lock()
		running--
		mu.Unlock()
		return time.Millisecond
	})
	ready := []*attachment{slow}
	for range 3 * maxMetricsPolls {
		ready = append(ready, &attachment{})
	}
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	for {
		polls.start(ctx, time.Now(), ready)
		mu.Lock()
		done := 0
		for _, a := range ready[1:] {
			if calls[a] > 0 {
				done++
			}
		}
		mu.Unlock()
		if done == len(ready)-1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d fast connectors polled while one hung", done, len(ready)-1)
		}
		time.Sleep(2 * time.Millisecond)
	}
	mu.Lock()
	if calls[slow] != 1 || peak > maxMetricsPolls {
		t.Fatalf("slow polled %d times, peak %d", calls[slow], peak)
	}
	mu.Unlock()
	close(release)
}
