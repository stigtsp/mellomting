package routing

import (
	"testing"

	"mellomting/internal/config"
	"mellomting/internal/discovery"
)

// A model advertises the smallest window its replicas report and what
// every replica that reports can do, since a request may land on any of
// them; replicas reporting nothing do not veto, and policy's window
// wins.
func TestInfoAggregatesReplicas(t *testing.T) {
	cfg := &config.Config{
		Backends: map[string]config.Backend{
			"a": {UpstreamModel: "m"}, "b": {UpstreamModel: "m"}, "c": {UpstreamModel: "m"},
		},
		Models: map[string]config.Model{
			"m": {Type: "generation", Strategy: "least-inflight", Policy: config.ModelPolicy{MaxOutputTokens: 100},
				Backends: []config.BackendRef{{Name: "a"}, {Name: "b"}, {Name: "c"}}},
			"pinned": {Type: "generation", Strategy: "single", Policy: config.ModelPolicy{ContextLength: 1000},
				Backends: []config.BackendRef{{Name: "a"}}},
		},
		Connectors: config.Connectors{Enabled: true},
	}
	r, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Info("m"); got != (Info{MaxOutputTokens: 100, Type: "generation"}) {
		t.Fatalf("nothing reported: %+v", got)
	}
	r.SetReported("a", discovery.Model{ID: "m", ContextLength: 8192, Caps: discovery.Capabilities{Known: true, Tools: true, Image: true}})
	r.SetReported("b", discovery.Model{ID: "m", ContextLength: 4096, Caps: discovery.Capabilities{Known: true, Tools: true}})
	got := r.Info("m")
	if got.ContextLength != 4096 || got.Caps != (discovery.Capabilities{Known: true, Tools: true}) {
		t.Fatalf("got %+v", got)
	}
	if got := r.Info("pinned"); got.ContextLength != 1000 {
		t.Fatalf("policy window: %+v", got)
	}
	r.SetReported("b", discovery.Model{})
	if got := r.Info("m"); got.ContextLength != 8192 || !got.Caps.Image {
		t.Fatalf("after forgetting b: %+v", got)
	}

	if err := r.AddDynamic("lab/x", "connector-1", discovery.Model{ID: "x", ContextLength: 16384}, "k", ""); err != nil {
		t.Fatal(err)
	}
	if err := r.AddDynamic("lab/x", "connector-2", discovery.Model{ID: "x", ContextLength: 32768, Caps: discovery.Capabilities{Known: true, Reasoning: true}}, "k", ""); err != nil {
		t.Fatal(err)
	}
	if got := r.Info("lab/x"); got.ContextLength != 16384 || !got.Caps.Reasoning || got.Type != "" {
		t.Fatalf("attached: %+v", got)
	}
}
