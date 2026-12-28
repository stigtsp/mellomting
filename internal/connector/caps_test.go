package connector

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"mellomting/internal/auth"
	"mellomting/internal/config"
)

func TestAttachmentCapsCountDrainingSeparately(t *testing.T) {
	g := NewRegistry(config.Connectors{MaxAttachments: 4, MaxAttachmentsPerKey: 2}, nil, 0, nil)
	add := func(key string, draining bool) {
		a := &attachment{name: fmt.Sprintf("a%d", len(g.atts)), keyID: key}
		a.draining.Store(draining)
		g.atts[a.name] = a
	}
	replaceable := false // of the last full
	full := func(key string) (limit string) {
		g.mu.Lock()
		defer g.mu.Unlock()
		limit, replaceable = g.fullLocked(key)
		return limit
	}

	add("k1", false)
	add("k1", false)
	if full("k1") == "" || !replaceable {
		t.Fatal("two live attachments of k1 must reach max_attachments_per_key=2, and draining one must be offered")
	}
	// k1 replaces one: the old one drains and no longer holds the slot.
	g.atts["a0"].draining.Store(true)
	if got := full("k1"); got != "" {
		t.Fatalf("a draining attachment must not block its replacement: %s", got)
	}
	// Draining connections are still bounded: twice the per-key cap.
	add("k1", true)
	add("k1", true)
	if got := full("k1"); got != "connectors.max_attachments_per_key" || replaceable {
		t.Fatalf("k1 with 1 live + 3 draining: got %q, want the per-key limit, which draining cannot lift", got)
	}
	// The global cap counts live attachments, bounded at twice for all.
	add("k2", false)
	add("k2", false)
	add("k3", false)
	if got := full("k4"); got != "connectors.max_attachments" || replaceable {
		t.Fatalf("4 live attachments: got %q, want the global limit, and k4 has nothing to drain", got)
	}
}

// Connectors racing for the last slots: exactly the cap's worth of
// reservations succeed, and the rest are refused before any upgrade.
func TestReserveIsAtomicAtTheCap(t *testing.T) {
	g := NewRegistry(config.Connectors{MaxAttachments: 16, MaxAttachmentsPerKey: 3}, nil, 0, nil)
	key := &auth.Key{ID: "0000000000000001", Name: "gpu", Connector: "lab"}
	var ok atomic.Int32
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			if _, limit, _ := g.Reserve(key, "127.0.0.1", nil); limit == "" {
				ok.Add(1)
			}
		})
	}
	wg.Wait()
	if ok.Load() != 3 {
		t.Fatalf("%d reservations succeeded, want exactly 3", ok.Load())
	}
}

// A connector can ask for fewer slots than connectors.max_concurrency, never
// more; a missing or malformed value leaves the edge's.
func TestConnectorConcurrency(t *testing.T) {
	for in, want := range map[string]int{"": 6, "1": 1, "5": 5, "6": 6, "7": 6, "0": 6, "-2": 6, "x": 6, "99999999999999999999": 6} {
		if got := connectorConcurrency(in, 6); got != want {
			t.Errorf("connectorConcurrency(%q) = %d, want %d", in, got, want)
		}
	}
	g := NewRegistry(config.Connectors{MaxAttachments: 4, MaxAttachmentsPerKey: 4, MaxConcurrency: 6}, nil, 0, nil)
	key := &auth.Key{ID: "0000000000000001", Name: "gpu", Connector: "lab"}
	if _, limit, _ := g.Reserve(key, "127.0.0.1", http.Header{ConcurrencyHeader: {"1"}}); limit != "" {
		t.Fatal(limit)
	}
	if s := g.Snapshot(); len(s) != 1 || s[0].MaxConcurrency != 1 {
		t.Fatalf("snapshot %+v", s)
	}
}

// The connector sends attach.max_concurrency when set, asks the server only
// when it is not and attach.metrics allows, and otherwise sends nothing.
func TestConcurrencyChoice(t *testing.T) {
	ctx := context.Background()
	if n := concurrency(ctx, Options{MaxConcurrency: 2, Metrics: true}); n != 2 {
		t.Fatalf("explicit: %d", n)
	}
	if n := concurrency(ctx, Options{Metrics: false}); n != 0 {
		t.Fatalf("metrics off asked the server: %d", n)
	}
}
