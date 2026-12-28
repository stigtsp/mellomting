package modelinfo

import (
	"context"
	"maps"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"mellomting/internal/discovery"
	"mellomting/internal/testsupport"
)

// The edge reports each configured backend's card, only for the models
// it is configured for, keeps the last one while the server cannot be
// read, and forgets a model the server stops listing.
func TestPoll(t *testing.T) {
	f := &fake{routes: map[string]string{
		"GET /v1/models":  `{"object":"list","data":[{"object":"model","id":"qwen3.8-flash-next","max_model_len":262144,"root":"/models/x"},{"object":"model","id":"other"}]}`,
		"GET /model_info": sglangInfo,
	}}
	var mu sync.Mutex
	got := map[string]discovery.Model{}
	set := func(b string, c discovery.Model) { mu.Lock(); got[b] = c; mu.Unlock() }
	snapshot := func() map[string]discovery.Model {
		mu.Lock()
		defer mu.Unlock()
		return maps.Clone(got)
	}
	ctx := t.Context()
	done := make(chan struct{})
	t.Cleanup(func() { <-done })
	go func() {
		defer close(done)
		Poll(ctx, []Server{{Name: "s", Do: f.do, Backends: map[string][]string{"qwen3.8-flash-next": {"b1", "b2"}}}}, 10*time.Millisecond, nil, set, testsupport.DiscardLogger())
	}()

	want := discovery.Model{ID: "qwen3.8-flash-next", ContextLength: 262144,
		Caps: discovery.Capabilities{Known: true, Tools: true, Reasoning: true, Image: true}}
	waitUntil(t, func() bool { s := snapshot(); return s["b1"] == want && s["b2"] == want })
	if _, ok := snapshot()["other"]; ok {
		t.Fatal("reported an unconfigured model")
	}

	f.mu.Lock()
	f.status = 503
	f.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	if snapshot()["b1"] != want {
		t.Fatal("an unreadable server lost its details")
	}

	f.mu.Lock()
	f.status = 0
	f.routes["GET /v1/models"] = `{"object":"list","data":[{"object":"model","id":"other"}]}`
	f.mu.Unlock()
	waitUntil(t, func() bool { return snapshot()["b1"] == (discovery.Model{}) })
}

// A server that never answers does not hold up the models of the others.
func TestPollReadsServersAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		start := time.Now()
		hung := func(ctx context.Context, _, _ string, _ []byte, _ int64) (int, []byte, error) {
			<-ctx.Done()
			return 0, nil, ctx.Err()
		}
		up := &fake{routes: map[string]string{"GET /v1/models": `{"object":"list","data":[{"object":"model","id":"m"}]}`}}
		var took time.Duration
		var wg sync.WaitGroup
		wg.Go(func() {
			Poll(ctx, []Server{
				{Name: "a", Do: hung, Discovered: func(map[string]discovery.Model) {}},
				{Name: "b", Do: up.do, Discovered: func(map[string]discovery.Model) { took = time.Since(start); cancel() }},
			}, time.Minute, nil, func(string, discovery.Model) {}, testsupport.DiscardLogger())
		})
		wg.Wait()
		if took != 0 {
			t.Fatalf("the healthy server's models took %s", took)
		}
	})
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRequestRefreshCooldown(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	refresh := make(chan struct{})
	done := make(chan bool, 1)
	start := time.Now()
	go func() { done <- waitForRefresh(ctx, refresh, 20*time.Millisecond, time.Hour) }()
	select {
	case refresh <- struct{}{}:
		if time.Since(start) < 20*time.Millisecond {
			t.Fatal("refreshed during cooldown")
		}
	case <-ctx.Done():
		t.Fatal("stale snapshot did not accept refresh")
	}
	if !<-done {
		t.Fatal("refresh canceled")
	}
}
