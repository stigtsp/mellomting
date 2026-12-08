package routing

import (
	"fmt"
	"maps"
	"testing"

	"mellomting/internal/config"
	"mellomting/internal/discovery"
)

// replicaRouter serves one least-inflight model from n configured
// backends b0..b(n-1), whose load is read from loads.
func replicaRouter(t *testing.T, n int, strategy string, loads map[string]Load) *Router {
	t.Helper()
	cfg := &config.Config{Backends: map[string]config.Backend{}, Models: map[string]config.Model{}}
	var refs []config.BackendRef
	for i := range n {
		name := fmt.Sprintf("b%d", i)
		cfg.Backends[name] = config.Backend{UpstreamModel: "up"}
		refs = append(refs, config.BackendRef{Name: name})
	}
	cfg.Models["m"] = config.Model{Type: "generation", Strategy: strategy, Backends: refs}
	r, err := New(cfg, func(name string) Load { return loads[name] })
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func session(i int) []byte { return fmt.Appendf(nil, "session-digest-%d", i) }

func pick(t *testing.T, r *Router, s []byte, exclude ...string) Target {
	t.Helper()
	tg, err := r.Select("m", exclude, s)
	if err != nil {
		t.Fatal(err)
	}
	return tg
}

// A session keeps its replica whatever the others' load, and sessions
// spread over the replicas rather than piling onto the first.
func TestSessionAffinityStickyAndSpread(t *testing.T) {
	loads := map[string]Load{}
	r := replicaRouter(t, 4, "least-inflight", loads)
	counts := map[string]int{}
	for i := range 400 {
		home := pick(t, r, session(i))
		if home.Affinity != "home" {
			t.Fatalf("session %d: affinity %q, want home", i, home.Affinity)
		}
		// Least-inflight alone would move it to an idler replica.
		for name := range loads {
			delete(loads, name)
		}
		loads[home.Backend] = Load{Inflight: 5, Admitted: 5, Capacity: 16}
		if again := pick(t, r, session(i)); again.Backend != home.Backend {
			t.Fatalf("session %d moved from %s to %s", i, home.Backend, again.Backend)
		}
		counts[home.Backend]++
	}
	for name, n := range counts {
		if n < 60 || n > 140 {
			t.Errorf("%s got %d of 400 sessions: %v", name, n, counts)
		}
	}
	if len(counts) != 4 {
		t.Errorf("sessions reached %d of 4 replicas", len(counts))
	}
}

// A replica that leaves moves only its own sessions, and one that joins
// takes sessions without moving any between the others.
func TestSessionAffinityMinimalMovement(t *testing.T) {
	r3 := replicaRouter(t, 3, "least-inflight", nil)
	r4 := replicaRouter(t, 4, "least-inflight", nil)
	moved := 0
	for i := range 300 {
		before, after := pick(t, r3, session(i)).Backend, pick(t, r4, session(i)).Backend
		if before != after {
			if after != "b3" {
				t.Fatalf("session %d moved %s -> %s, not to the new replica", i, before, after)
			}
			moved++
		}
	}
	if moved == 0 || moved > 120 {
		t.Errorf("%d of 300 sessions moved to the fourth replica", moved)
	}
}

// Without a free slot on its home the session spills to the next ranked
// replica, and back home once one frees up; with every slot taken it
// goes to the least loaded.
func TestSessionAffinitySpill(t *testing.T) {
	loads := map[string]Load{}
	r := replicaRouter(t, 3, "least-inflight", loads)
	s := session(7)
	home := pick(t, r, s).Backend
	loads[home] = Load{Inflight: 4, Admitted: 4, Capacity: 4}
	spill := pick(t, r, s)
	if spill.Backend == home || spill.Affinity != "spill" {
		t.Fatalf("full home: %+v", spill)
	}
	// The spill target is the session's second choice, stable too.
	if again := pick(t, r, s); again.Backend != spill.Backend {
		t.Fatalf("spill moved from %s to %s", spill.Backend, again.Backend)
	}
	loads[home] = Load{Inflight: 3, Admitted: 3, Capacity: 4}
	if back := pick(t, r, s); back.Backend != home || back.Affinity != "home" {
		t.Fatalf("freed home: %+v", back)
	}

	for name, l := range map[string]Load{"b0": {9, 4, 4}, "b1": {6, 4, 4}, "b2": {8, 4, 4}} {
		loads[name] = l
	}
	if full := pick(t, r, s); full.Backend != "b1" {
		t.Fatalf("all full: %+v, want the least loaded b1", full)
	}
	// Capacity 0 is unknown, never full.
	maps.Copy(loads, map[string]Load{"b0": {Inflight: 50}, "b1": {Inflight: 50}, "b2": {Inflight: 50}})
	if got := pick(t, r, s); got.Backend != home {
		t.Fatalf("unknown capacity: %+v, want home %s", got, home)
	}
}

// A retry excludes the tried replica and lands on the session's next
// choice; a replica in cooldown is skipped the same way.
func TestSessionAffinityExcludeAndHealth(t *testing.T) {
	r := replicaRouter(t, 3, "least-inflight", nil)
	s := session(3)
	home := pick(t, r, s).Backend
	next := pick(t, r, s, home)
	if next.Backend == home || next.Affinity != "home" {
		// Among the eligible replicas the next is now first-ranked.
		t.Fatalf("retry: %+v", next)
	}
	r.RecordFailure(home)
	if got := pick(t, r, s); got.Backend != next.Backend {
		t.Fatalf("cooldown: %s, want %s", got.Backend, next.Backend)
	}
}

// The operator's explicit strategies keep their order; with one replica
// there is nothing to place.
func TestSessionAffinityOnlyLeastInflight(t *testing.T) {
	rr := replicaRouter(t, 3, "round-robin", nil)
	seen := map[string]bool{}
	for range 3 {
		tg := pick(t, rr, session(1))
		seen[tg.Backend] = true
		if tg.Affinity != "" {
			t.Fatalf("round-robin placed by session: %+v", tg)
		}
	}
	if len(seen) != 3 {
		t.Fatalf("round-robin with a session visited %v", seen)
	}
	one := replicaRouter(t, 1, "least-inflight", nil)
	if tg := pick(t, one, session(1)); tg.Backend != "b0" || tg.Affinity != "" {
		t.Fatalf("single replica: %+v", tg)
	}
}

// A connector that reattaches gets a new backend name but keeps its
// instance, and so its sessions.
func TestSessionAffinityAcrossReattach(t *testing.T) {
	r := connectorsOnlyRouter(t)
	add := func(name, instance string) {
		t.Helper()
		if err := r.AddDynamic("ns/m", name, discovery.Model{ID: "m"}, "k1", instance); err != nil {
			t.Fatal(err)
		}
	}
	add("connector-k-1", "aaaa")
	add("connector-k-2", "bbbb")
	homes := map[int]string{}
	for i := range 50 {
		tg, err := r.Select("ns/m", nil, session(i))
		if err != nil {
			t.Fatal(err)
		}
		homes[i] = tg.Backend
	}
	// connector-k-1 drops and comes back as connector-k-3.
	r.RemoveDynamic("connector-k-1")
	add("connector-k-3", "aaaa")
	for i := range 50 {
		tg, _ := r.Select("ns/m", nil, session(i))
		want := homes[i]
		if want == "connector-k-1" {
			want = "connector-k-3"
		}
		if tg.Backend != want {
			t.Fatalf("session %d: %s after reattach, want %s", i, tg.Backend, want)
		}
	}
}
