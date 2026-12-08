package connector_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"mellomting/internal/auth"
	"mellomting/internal/backend"
	"mellomting/internal/config"
	"mellomting/internal/connector"
)

// countingBackend serves model m, counts its chat completions, and fails
// any that carries the edge's session token: the connector strips it.
func countingBackend(t *testing.T, n *atomic.Int64) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprint(w, `{"object":"list","data":[{"id":"m","object":"model"}]}`)
		case "/v1/chat/completions":
			if r.Header.Get(backend.AffinityHeader) != "" {
				http.Error(w, "edge session token leaked to backend", http.StatusBadRequest)
				return
			}
			n.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"c","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

// Two connectors of one key serve one model: each session's turns reach one
// of them, the sessions use both, and neither local server sees the
// token the edge sends the connectors.
func TestConnectorSessionAffinity(t *testing.T) {
	e := newEdge(t, config.Connectors{}, map[string]auth.Key{
		"gpu":   {Connector: "lab"},
		"alice": {Models: []string{"lab/*"}},
	})
	var n1, n2 atomic.Int64
	e.runConnector(t, "gpu", countingBackend(t, &n1).URL)
	e.runConnector(t, "gpu", countingBackend(t, &n2).URL)
	// Both replicas registered, not just the first to attach.
	waitFor(t, "both replicas", func() bool {
		snap := e.registry.Snapshot()
		if len(snap) != 2 {
			return false
		}
		for _, a := range snap {
			if _, ok := e.router.UpstreamForModel("lab/m", a.Name); !ok {
				return false
			}
		}
		return true
	})

	used := map[bool]int{}
	for i := range 12 {
		b1, b2 := n1.Load(), n2.Load()
		body := fmt.Sprintf(`{"model":"lab/m","messages":[{"role":"user","content":"hi"}],"prompt_cache_key":"conv-%d"}`, i)
		for range 3 {
			if code, out := e.do(t, "POST", "/v1/chat/completions", "alice", body); code != 200 {
				t.Fatalf("chat: %d %s", code, out)
			}
		}
		d1, d2 := n1.Load()-b1, n2.Load()-b2
		if d1 != 3 && d2 != 3 {
			t.Fatalf("conversation %d split: %d and %d", i, d1, d2)
		}
		used[d1 == 3]++
	}
	if used[true] == 0 || used[false] == 0 {
		t.Fatalf("all conversations on one connector: %v", used)
	}
}

func TestValidInstance(t *testing.T) {
	for s, want := range map[string]bool{
		"0123456789abcdef0123456789abcdef":  true,
		"0123456789ABCDEF0123456789abcdef":  false,
		"0123456789abcdef0123456789abcde":   false,
		"0123456789abcdef0123456789abcdef0": false,
		"":                                  false,
		"0123456789abcdef0123456789abcdeg":  false,
	} {
		if connector.ValidInstance(s) != want {
			t.Errorf("%q: %v", s, !want)
		}
	}
}
