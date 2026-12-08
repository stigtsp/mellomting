package main

import (
	"context"
	"mellomting/internal/discovery"
	"mellomting/internal/modelinfo"
	"mellomting/internal/routing"
	"slices"
	"testing"
	"time"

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
	got := modelInfoServers(cfg, clients, nil)
	if len(got) != 1 || got[0].Name != "gpu" {
		t.Fatalf("servers %+v", got)
	}
	b := got[0].Backends["b"]
	slices.Sort(b)
	if len(got[0].Backends) != 2 || !slices.Equal(got[0].Backends["a"], []string{"gpu-a"}) || !slices.Equal(b, []string{"gpu-b", "gpu-b2"}) {
		t.Fatalf("backends %v", got[0].Backends)
	}
}

func TestDiscoveredServerRoutes(t *testing.T) {
	server := testsupport.FakeModelsServer(t, "vendor/model")
	cfg, err := config.Parse([]byte("version: 1\nserver:\n  listen: 127.0.0.1:8080\nservers:\n  local:\n    url: " + server.URL + "\n    namespace: lab\n    metrics: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	router, err := routing.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	clients, err := newBackendClients(cfg, backend.Policy{Mode: "loopback-only"}, nil, testsupport.DiscardLogger())
	if err != nil {
		t.Fatal(err)
	}
	servers := modelInfoServers(cfg, clients, router)
	if len(servers) != 1 {
		t.Fatal(servers)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	set := servers[0].Discovered
	servers[0].Discovered = func(cards map[string]discovery.Model) { set(cards); cancel() }
	modelinfo.Poll(ctx, servers, time.Minute, nil, router.SetReported, testsupport.DiscardLogger())
	target, err := router.Select("lab/vendor/model", nil, nil)
	if err != nil || clients[target.Backend] == nil || target.Upstream != "vendor/model" {
		t.Fatal(target, err)
	}
}
