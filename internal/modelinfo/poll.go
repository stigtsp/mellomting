package modelinfo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"mellomting/internal/discovery"
)

// Server is one configured inference server the edge reads model
// details from, for the models it is configured to serve.
type Server struct {
	Name       string
	Do         Request
	Discovered func(map[string]discovery.Model)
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
func Poll(ctx context.Context, servers []Server, interval time.Duration, refresh <-chan struct{}, set func(backend string, card discovery.Model), log *slog.Logger) {
	caches := make([]*Cache, len(servers))
	last := make([]map[string]discovery.Model, len(servers))
	for i := range servers {
		caches[i] = &Cache{}
		last[i] = map[string]discovery.Model{}
	}
	// The callbacks and the log see one server at a time.
	var mu sync.Mutex
	poll := func(i int, s Server) {
		cards, err := Read(ctx, s.Do, caches[i], func(id string) bool { return s.Discovered != nil || s.Backends[id] != nil })
		if ctx.Err() != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			log.Debug("model details unavailable", "server", s.Name, "error", err)
			return
		}
		if s.Discovered != nil {
			s.Discovered(cards)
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
	for {
		// At once, so one that does not answer keeps no other's models
		// from being routed.
		var wg sync.WaitGroup
		for i, s := range servers {
			wg.Go(func() { poll(i, s) })
		}
		wg.Wait()
		if ctx.Err() != nil {
			return
		}
		// Jittered so edges restarted together do not read in step.
		d := interval + time.Duration(rand.Int64N(int64(interval)/10+1))
		if !waitForRefresh(ctx, refresh, 15*time.Second, d) {
			return
		}
	}
}

// The unbuffered refresh channel accepts a request only when the snapshot
// is old enough. Requests during a poll or its cooldown leave no queued work.
func waitForRefresh(ctx context.Context, refresh <-chan struct{}, ttl, interval time.Duration) bool {
	automatic := time.NewTimer(interval)
	defer automatic.Stop()
	if refresh != nil && ttl < interval {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(ttl):
		}
	} else {
		refresh = nil
	}
	select {
	case <-ctx.Done():
		return false
	case <-refresh:
		return true
	case <-automatic.C:
		return true
	}
}

// Read is one server's model list, by id, with what its API adds for
// the models keep accepts; the rest are left out.
func Read(ctx context.Context, do Request, cache *Cache, keep func(id string) bool) (map[string]discovery.Model, error) {
	models, err := Probe(ctx, do, discovery.MaxModels)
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
	if c.Embedding {
		return "embeddings"
	}
	return strings.Join(append(c.Parameters(), c.InputModalities()...), " ")
}

var ErrModelList = errors.New("model list rejected")

// Probe reads the bounded model list used by configured servers and connectors.
func Probe(ctx context.Context, do Request, maxModels int) ([]discovery.Model, error) {
	rctx, cancel := context.WithTimeout(ctx, Timeout)
	status, data, err := do(rctx, "GET", "/v1/models", nil, discovery.MaxResponseBytes+1)
	cancel()
	if err != nil {
		return nil, err
	}
	if status != 200 {
		return nil, fmt.Errorf("GET /v1/models: HTTP %d", status)
	}
	models, err := discovery.ParseModelCards(bytes.NewReader(data), discovery.MaxResponseBytes, maxModels)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrModelList, err)
	}
	return models, nil
}
