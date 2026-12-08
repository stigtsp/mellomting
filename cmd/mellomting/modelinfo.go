package main

import (
	"cmp"
	"context"
	"log/slog"
	"slices"

	"mellomting/internal/backend"
	"mellomting/internal/config"
	"mellomting/internal/discovery"
	"mellomting/internal/modelinfo"
	"mellomting/internal/routing"
)

// Read each server once through its configured credential and egress policy.
// Explicit decision-only and metrics-disabled mappings need no metadata probe.
func modelInfoServers(cfg *config.Config, clients map[string]*backend.Client, router *routing.Router) []modelinfo.Server {
	generative := map[string]bool{}
	for _, m := range cfg.Models {
		if m.Type == "decision" {
			continue
		}
		for _, ref := range m.Backends {
			generative[ref.Name] = true
		}
	}
	byName := map[string]*modelinfo.Server{}
	for name, b := range cfg.Backends {
		if ((!generative[name] || b.NoMetrics) && b.Namespace == "") || clients[name] == nil {
			continue
		}
		server := cmp.Or(b.Server, name)
		s, ok := byName[server]
		if !ok {
			s = &modelinfo.Server{Name: server, Do: clients[name].Ask, Backends: map[string][]string{}}
			byName[server] = s
		}
		if b.Namespace != "" {
			s.Discovered = func(cards map[string]discovery.Model) { router.SetDiscovered(name, b.Namespace, cards) }
			continue
		}
		s.Backends[b.UpstreamModel] = append(s.Backends[b.UpstreamModel], name)
	}
	out := make([]modelinfo.Server, 0, len(byName))
	for _, s := range byName {
		out = append(out, *s)
	}
	slices.SortFunc(out, func(a, b modelinfo.Server) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

// pollModelInfo keeps the router's view of what configured servers
// report until ctx ends.
func pollModelInfo(ctx context.Context, cfg *config.Config, clients map[string]*backend.Client, router *routing.Router, refresh <-chan struct{}, log *slog.Logger) {
	servers := modelInfoServers(cfg, clients, router)
	if len(servers) == 0 {
		return
	}
	modelinfo.Poll(ctx, servers, modelinfo.PollInterval, refresh, router.SetReported, log)
}
