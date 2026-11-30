package modelinfo

import (
	"context"
	"sync"
	"testing"
	"time"

	"mellomting/internal/discovery"
	"mellomting/internal/testsupport"
)

// The edge reports each configured backend's card, only for the models
// it is configured for, keeps the last one while the server cannot be
// read, and forgets a model the server stops listing.
func TestPoll(t *testing.T) {
	f := &fake{routes: map[string]string{
		"GET /v1/models":      `{"object":"list","data":[{"object":"model","id":"qwen3.8-flash-next","max_model_len":262144,"root":"/models/x"},{"object":"model","id":"other"}]}`,
		"GET /get_model_info": sglangInfo,
	}}
	var mu sync.Mutex
	got := map[string]discovery.Model{}
	set := func(b string, c discovery.Model) { mu.Lock(); got[b] = c; mu.Unlock() }
	snapshot := func() map[string]discovery.Model {
		mu.Lock()
		defer mu.Unlock()
		out := map[string]discovery.Model{}
		for k, v := range got {
			out[k] = v
		}
		return out
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	go func() {
		defer close(done)
		Poll(ctx, []Server{{Name: "s", Do: f.do, Backends: map[string][]string{"qwen3.8-flash-next": {"b1", "b2"}}}}, 10*time.Millisecond, set, testsupport.DiscardLogger())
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
