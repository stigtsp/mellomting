package main

import (
	"slices"
	"testing"

	"mellomting/internal/backend"
	"mellomting/internal/config"
	"mellomting/internal/testsupport"
)

// Each server is read once, for every upstream model routed to it; a
// server only decision models use, or one with metrics: false, is not
// read.
func TestModelInfoServers(t *testing.T) {
	cfg := &config.Config{
		Backends: map[string]config.Backend{
			"gpu-a":  {Server: "gpu", BaseURL: "http://127.0.0.1:8000", UpstreamModel: "a"},
			"gpu-b":  {Server: "gpu", BaseURL: "http://127.0.0.1:8000", UpstreamModel: "b"},
			"gpu-b2": {Server: "gpu", BaseURL: "http://127.0.0.1:8000", UpstreamModel: "b"},
			"clef":   {Server: "clef", BaseURL: "http://127.0.0.1:8011", UpstreamModel: "clef"},
			"gw":     {Server: "gw", BaseURL: "http://127.0.0.1:9000", UpstreamModel: "g", NoMetrics: true},
		},
		Models: map[string]config.Model{
			"a":    {Type: "generation", Backends: []config.BackendRef{{Name: "gpu-a"}}},
			"b":    {Type: "generation", Backends: []config.BackendRef{{Name: "gpu-b"}, {Name: "gpu-b2"}}},
			"clef": {Type: "decision", Backends: []config.BackendRef{{Name: "clef"}}},
			"g":    {Type: "generation", Backends: []config.BackendRef{{Name: "gw"}}},
		},
	}
	clients := map[string]*backend.Client{}
	for name, b := range cfg.Backends {
		c, err := backend.New(backend.Options{Name: name, Cfg: b, Network: backend.Policy{Mode: "loopback-only"},
			MaxResponseBytes: 1 << 20, Log: testsupport.DiscardLogger()})
		if err != nil {
			t.Fatal(err)
		}
		clients[name] = c
	}
	got := modelInfoServers(cfg, clients)
	if len(got) != 1 || got[0].Name != "gpu" {
		t.Fatalf("servers %+v", got)
	}
	b := got[0].Backends["b"]
	slices.Sort(b)
	if len(got[0].Backends) != 2 || !slices.Equal(got[0].Backends["a"], []string{"gpu-a"}) || !slices.Equal(b, []string{"gpu-b", "gpu-b2"}) {
		t.Fatalf("backends %v", got[0].Backends)
	}
}
