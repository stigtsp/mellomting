package main

import (
	"cmp"
	"context"
	"log/slog"
	"slices"

	"mellomting/internal/backend"
	"mellomting/internal/config"
	"mellomting/internal/modelinfo"
	"mellomting/internal/routing"
)

// modelInfoServers lists the configured servers the edge reads model
// details from for /v1/models (MODEL_METADATA_DESIGN §1, §3a): each
// once, through one of its backend clients, which carries the server's
// network policy and credential. A server only decision models route to
// is left out, having no /v1/models to read, and so is one with
// metrics: false: an operator who stopped the edge reading a server,
// such as a third-party gateway, has not asked for new reads of it.
func modelInfoServers(cfg *config.Config, clients map[string]*backend.Client) []modelinfo.Server {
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
		if !generative[name] || b.NoMetrics || clients[name] == nil {
			continue
		}
		server := cmp.Or(b.Server, name)
		s, ok := byName[server]
		if !ok {
			s = &modelinfo.Server{Name: server, Do: clients[name].Ask, Backends: map[string][]string{}}
			byName[server] = s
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
func pollModelInfo(ctx context.Context, cfg *config.Config, clients map[string]*backend.Client, router *routing.Router, log *slog.Logger) {
	servers := modelInfoServers(cfg, clients)
	if len(servers) == 0 {
		return
	}
	modelinfo.Poll(ctx, servers, modelinfo.PollInterval, router.SetReported, log)
}
