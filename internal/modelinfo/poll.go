package modelinfo

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"time"

	"mellomting/internal/discovery"
)

// Server is one configured inference server the edge reads model
// details from, for the models it is configured to serve.
type Server struct {
	Name string
	Do   Request
	// Backends maps each upstream model id the server is configured to
	// serve to the backends that send it there.
	Backends map[string][]string
}

// PollInterval is how often the edge re-reads its servers: a model's
// window or capabilities change only when its operator restarts or
// reconfigures it.
const PollInterval = time.Minute

// Poll reads each server's model list and what its API adds, at once and
// then every interval until ctx ends, and reports each backend's
// card through set. A server that cannot be read keeps what it last
// reported: the details are advisory, and a busy server is not a changed
// one.
func Poll(ctx context.Context, servers []Server, interval time.Duration, set func(backend string, card discovery.Model), log *slog.Logger) {
	caches := make([]*Cache, len(servers))
	last := make([]map[string]discovery.Model, len(servers))
	for i := range servers {
		caches[i] = &Cache{}
		last[i] = map[string]discovery.Model{}
	}
	for {
		for i, s := range servers {
			cards, err := Read(ctx, s.Do, caches[i], func(id string) bool { return s.Backends[id] != nil })
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				log.Debug("model details unavailable", "server", s.Name, "error", err)
				continue
			}
			for upstream, backends := range s.Backends {
				card := cards[upstream]
				if card == last[i][upstream] {
					continue
				}
				last[i][upstream] = card
				for _, b := range backends {
					set(b, card)
				}
				if card.ID == "" {
					log.Info("server no longer lists model", "server", s.Name, "model", upstream)
				} else {
					log.Info("model details", "server", s.Name, "model", upstream,
						"context_length", card.ContextLength, "capabilities", capsText(card.Caps))
				}
			}
		}
		// Jittered so edges restarted together do not read in step.
		d := interval + time.Duration(rand.Int64N(int64(interval)/10+1))
		select {
		case <-ctx.Done():
			return
		case <-time.After(d):
		}
	}
}

// Read is one server's model list, by id, with what its API adds for
// the models keep accepts; the rest are left out.
func Read(ctx context.Context, do Request, cache *Cache, keep func(id string) bool) (map[string]discovery.Model, error) {
	rctx, cancel := context.WithTimeout(ctx, Timeout)
	status, data, err := do(rctx, "GET", "/v1/models", nil, discovery.MaxResponseBytes+1)
	cancel()
	if err != nil {
		return nil, err
	}
	if status != 200 {
		return nil, errors.New("/v1/models: unexpected status")
	}
	models, err := discovery.ParseModelCards(bytes.NewReader(data), discovery.MaxResponseBytes, discovery.MaxModels)
	if err != nil {
		return nil, err
	}
	kept := models[:0]
	for _, m := range models {
		if keep(m.ID) {
			kept = append(kept, m)
		}
	}
	out := make(map[string]discovery.Model, len(kept))
	for _, m := range Enrich(ctx, do, kept, cache) {
		out[m.ID] = m
	}
	return out, nil
}

// capsText is a log field for c: "unknown", or the parameters and input
// modalities it reports.
func capsText(c discovery.Capabilities) string {
	if !c.Known {
		return "unknown"
	}
	out := ""
	for _, s := range append(c.Parameters(), c.InputModalities()...) {
		if out != "" {
			out += " "
		}
		out += s
	}
	if c.Embedding {
		out = "embeddings"
	}
	return out
}
