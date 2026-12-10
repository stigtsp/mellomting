package sim

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"mellomting/internal/adminapi"
	"mellomting/internal/inflight"
	"mellomting/internal/usagehist"
)

var start = time.Date(2026, 11, 18, 13, 23, 34, 0, time.UTC)

func TestSimDeterministic(t *testing.T) {
	a, _ := json.Marshal(New(7, start, nil).Snapshot(0))
	b, _ := json.Marshal(New(7, start, nil).Snapshot(0))
	if string(a) != string(b) {
		t.Fatal("same seed and time gave different data")
	}
	c, _ := json.Marshal(New(8, start, nil).Snapshot(0))
	if string(a) == string(c) {
		t.Fatal("seed ignored")
	}
}

func TestSimAdvancesWithClock(t *testing.T) {
	now := start
	s := New(1, start, func() time.Time { return now })
	first, _ := s.Stats(context.Background(), 0, -1)
	now = now.Add(3 * time.Second)
	next, _ := s.Stats(context.Background(), first.Stats.Seq, -1)
	if next.Stats.Seq != first.Stats.Seq+3 || len(next.Stats.Global.Buckets) != 3 {
		t.Fatalf("seq %d → %d, %d new buckets", first.Stats.Seq, next.Stats.Seq, len(next.Stats.Global.Buckets))
	}
	if first.Stats.Global.Refusals["key_concurrency"] == 0 || len(first.Connectors) != 1 || first.Connectors[0].Metrics.Waiting < 16 {
		t.Fatal("the screenshot scenario is missing")
	}
}

// Within one five-minute cycle every incident the attention box ranks
// shows up, so --simulate exercises all of it.
func TestSimScriptedIncidents(t *testing.T) {
	now := start
	s := New(3, start, func() time.Time { return now })
	var dropped, cooldown, queueing bool
	for range 300 {
		now = now.Add(time.Second)
		st, _ := s.Stats(context.Background(), 0, -1)
		dropped = dropped || st.Global.Accounting.Dropped > 0
		for _, srv := range st.Servers {
			cooldown = cooldown || len(srv.Health) > 0
		}
		queueing = queueing || st.Connectors[0].Metrics.Waiting > 0
	}
	if !dropped || !cooldown || !queueing {
		t.Fatalf("dropped=%v cooldown=%v queueing=%v", dropped, cooldown, queueing)
	}
}

// The window holds retries in vain, fallbacks and rescues, on the
// servers the script names.
func TestSimRetries(t *testing.T) {
	st := New(3, start, nil).Snapshot(0)
	var retries, fallbacks, rescued uint32
	for _, b := range st.Stats.Global.Buckets {
		retries, fallbacks, rescued = retries+b.Retries, fallbacks+b.Fallbacks, rescued+b.Rescued
	}
	if fallbacks == 0 || rescued <= fallbacks || retries <= rescued {
		t.Fatalf("retries %d fallbacks %d rescued %d", retries, fallbacks, rescued)
	}
	for _, se := range st.Stats.Series {
		if se.Dim == "server" && se.ID == "edge2" {
			var f uint32
			for _, b := range se.Buckets {
				f += b.Fallbacks
			}
			if f == 0 {
				t.Fatal("edge2 rescued nothing from gpu2")
			}
		}
	}
}

// The recently finished requests fill the ring, newest first, and hold
// failures as well as successes.
func TestSimRecent(t *testing.T) {
	rec := New(3, start, nil).Snapshot(0).Recent
	if len(rec) != inflight.RecentCap {
		t.Fatalf("%d recent", len(rec))
	}
	classes := map[string]bool{}
	for i, f := range rec {
		classes[f.ErrorClass] = true
		if i > 0 && f.FinishedMillis > rec[i-1].FinishedMillis {
			t.Fatal("not newest first")
		}
	}
	if !classes["ok"] || len(classes) < 3 {
		t.Fatalf("classes %v", classes)
	}
}

func TestSimUsageHistory(t *testing.T) {
	p := filepath.Join(t.TempDir(), "usage.jsonl")
	f, _ := os.Create(p)
	if err := New(3, start, nil).WriteUsage(f); err != nil {
		t.Fatal(err)
	}
	f.Close()
	h, err := usagehist.Open(p, start)
	if err != nil {
		t.Fatal(err)
	}
	from, _ := h.Covers()
	if start.Sub(from) < 6*24*time.Hour || len(h.Totals(usagehist.ByServer, usagehist.Span, start)) < 3 {
		t.Fatalf("history covers from %v, servers %v", from, h.Totals(usagehist.ByServer, usagehist.Span, start))
	}
}

func TestStreamKeepsRequestsAcrossHistoryFrames(t *testing.T) {
	s := New(11, start, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	var first adminapi.Stats
	frames := 0
	var partial bool
	err := s.Stream(ctx, 0, 0, func(st adminapi.Stats) {
		if frames == 0 {
			first = st
		} else if st.LiveOnly {
			partial = true
			if st.Stats.Seq != 0 || len(st.Logs) > 0 {
				t.Error("live frame repeated history")
			}
		} else {
			before := map[string]bool{}
			for _, r := range first.Requests {
				before[r.RequestID] = true
			}
			held := 0
			for _, r := range st.Requests {
				if before[r.RequestID] {
					held++
				}
			}
			if held == 0 || !partial || st.Stats.Seq <= first.Stats.Seq {
				t.Errorf("history rollover: %d held, partial=%t, seq=%d", held, partial, st.Stats.Seq)
			}
			cancel()
		}
		frames++
	})
	if err != context.Canceled || frames < 3 {
		t.Fatalf("stream ended after %d frames: %v", frames, err)
	}
}

func TestTrafficBurstsAreLocal(t *testing.T) {
	s := New(7, start, nil)
	st := s.Snapshot(0)
	f := traffic{requests: st.Requests, recent: st.Recent, now: start, rng: rand.New(rand.NewPCG(5, 9))}
	active := map[string]bool{}
	idle, finished := 0, 0
	for i := range 200 {
		before := slices.Clone(f.requests)
		changed := f.advance(start.Add(time.Duration(i+1) * 200 * time.Millisecond))
		n := 0
		for j, r := range f.requests {
			prev := before[j]
			if r.RequestID == prev.RequestID && r.Phase == prev.Phase && r.BytesOut == prev.BytesOut {
				continue
			}
			if r.Model != f.model {
				t.Fatal("unrelated model lit up")
			}
			if r.RequestID != prev.RequestID {
				finished++
			}
			n++
			active[r.Model] = true
		}
		if n == 0 {
			idle++
		}
		if changed != (n > 0) || n > 3 || len(f.recent) > inflight.RecentCap {
			t.Fatalf("unbounded or spurious activity: %d", n)
		}
	}
	if idle == 0 || finished == 0 || len(active) < 2 {
		t.Fatalf("insufficient variation: %d lulls, %d completions, %v", idle, finished, active)
	}
}
