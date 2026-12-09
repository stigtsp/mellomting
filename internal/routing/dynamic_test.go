package routing

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"mellomting/internal/config"
	"mellomting/internal/discovery"
)

func connectorsOnlyRouter(t *testing.T) *Router {
	t.Helper()
	r, err := New(&config.Config{Connectors: config.Connectors{Enabled: true}}, nil)
	if err != nil {
		t.Fatalf("a connectors-only router needs no static model: %v", err)
	}
	return r
}

func TestDynamicModelsLifecycle(t *testing.T) {
	r := connectorsOnlyRouter(t)
	if err := r.AddDynamic("lab/m1", "connector-a", discovery.Model{ID: "m1"}, "k1", ""); err != nil {
		t.Fatal(err)
	}
	if err := r.AddDynamic("lab/m1", "connector-b", discovery.Model{ID: "m1"}, "k1", ""); err != nil {
		t.Fatal(err)
	}
	// Re-adding the same pair is a no-op, not a second replica.
	_ = r.AddDynamic("lab/m1", "connector-a", discovery.Model{ID: "m1"}, "k1", "")
	if err := r.AddDynamic("lab/m2", "connector-a", discovery.Model{ID: "m2"}, "k1", ""); err != nil {
		t.Fatal(err)
	}
	if got := r.List(); !slices.Equal(got, []string{"lab/m1", "lab/m2"}) {
		t.Fatalf("List = %v", got)
	}
	if r.TypeOf("lab/m1") != "" {
		t.Fatal("attached models have no type: the server decides which endpoints serve them")
	}
	if up, ok := r.UpstreamForModel("lab/m2", "connector-a"); !ok || up != "m2" {
		t.Fatalf("UpstreamForModel = %q %v", up, ok)
	}
	seen := map[string]bool{}
	for range 4 {
		tg, err := r.Select("lab/m1", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		seen[tg.Backend] = true
	}
	if tg, err := r.Select("lab/m1", []string{"connector-a"}, nil); err != nil || tg.Backend != "connector-b" {
		t.Fatalf("exclusion: %v %v", tg, err)
	}

	// In-flight selections can hold this snapshot while the connector detaches.
	before, _ := r.lookup("lab/m1")
	r.RemoveDynamic("connector-a")
	if before.replicas[0].name != "connector-a" || before.replicas[1].name != "connector-b" {
		t.Fatalf("detaching changed an in-flight lookup: %v", before.replicas)
	}
	if r.Has("lab/m2") {
		t.Fatal("a model whose only replica detached must disappear")
	}
	if tg, err := r.Select("lab/m1", nil, nil); err != nil || tg.Backend != "connector-b" {
		t.Fatalf("remaining replica: %v %v", tg, err)
	}
	r.RemoveDynamic("connector-b")
	if len(r.List()) != 0 || r.Has("lab/m1") {
		t.Fatal("all attached models must be gone")
	}
	if _, err := r.Select("lab/m1", nil, nil); !errors.Is(err, ErrUnknownModel) {
		t.Fatalf("Select after detach: %v", err)
	}
}

func TestDynamicCannotShadowStatic(t *testing.T) {
	cfg := &config.Config{
		Connectors: config.Connectors{Enabled: true},
		Backends:   map[string]config.Backend{"b": {UpstreamModel: "m"}},
		Models:     map[string]config.Model{"lab/m1": {Type: "generation", Strategy: "single", Backends: []config.BackendRef{{Name: "b"}}}},
	}
	r, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.AddDynamic("lab/m1", "connector-a", discovery.Model{ID: "m1"}, "k1", ""); !errors.Is(err, ErrStaticModel) {
		t.Fatalf("got %v, want ErrStaticModel", err)
	}
	if tg, _ := r.Select("lab/m1", nil, nil); tg.Backend != "b" {
		t.Fatal("the static model must keep routing to its backend")
	}
}

func TestNoModelsWithoutConnectors(t *testing.T) {
	if _, err := New(&config.Config{}, nil); err == nil {
		t.Fatal("a router with no models and connectors disabled must be refused")
	}
}

// A model that leaves takes its tie-break history with it, so a connector
// registering and dropping names cannot grow the router.
func TestRemoveDynamicForgetsPicks(t *testing.T) {
	r := connectorsOnlyRouter(t)
	for i := range 50 {
		name := fmt.Sprintf("lab/m%d", i)
		for _, b := range []string{"connector-a", "connector-b"} {
			if err := r.AddDynamic(name, b, discovery.Model{ID: "m"}, "k1", ""); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := r.Select(name, nil, nil); err != nil {
			t.Fatal(err)
		}
		r.RemoveDynamic("connector-a")
		r.RemoveDynamic("connector-b")
	}
	r.rrMu.Lock()
	defer r.rrMu.Unlock()
	if len(r.picked) != 0 {
		t.Fatalf("%d models' picks kept after they left", len(r.picked))
	}
}

func TestLocalDiscoveryRefresh(t *testing.T) {
	r := connectorsOnlyRouter(t)
	cards := map[string]discovery.Model{"m": {ID: "m"}, "org/m": {ID: "org/m"}}
	r.SetDiscovered("a", "*", cards)
	r.SetDiscovered("b", "*", cards)
	r.SetDiscovered("c", "lab", cards)
	if got := r.List(); !slices.Equal(got, []string{"lab/m", "lab/org/m", "m"}) {
		t.Fatal(got)
	}
	if err := r.AddDynamic("m", "connector", cards["m"], "key", ""); !errors.Is(err, ErrModelOwned) {
		t.Fatal(err)
	}
	r.SetDiscovered("a", "*", nil)
	cards["m"] = discovery.Model{ID: "m", ContextLength: 4096}
	r.SetDiscovered("b", "*", cards)
	if got := r.Info("m"); got.ContextLength != 4096 {
		t.Fatal(got)
	}
	if target, err := r.Select("m", nil, nil); err != nil || target.Backend != "b" {
		t.Fatal(target, err)
	}
	r.SetDiscovered("b", "*", nil)
	if r.Has("m") || !r.Has("lab/m") {
		t.Fatal(r.List())
	}
}

func TestLocalDiscoveryTakesConnectorName(t *testing.T) {
	r := connectorsOnlyRouter(t)
	cards := map[string]discovery.Model{"m": {ID: "m"}}
	attach := func(name, backend string) {
		t.Helper()
		if err := r.AddDynamic(name, backend, cards["m"], "key", ""); err != nil {
			t.Fatal(err)
		}
	}
	attach("lab/m", "connector-a")
	attach("lab/m", "connector-b")
	attach("lab/other", "connector-a")
	for range 2 {
		r.SetDiscovered("local", "lab", cards)
		for _, b := range []string{"connector-a", "connector-b"} {
			if _, ok := r.UpstreamForModel("lab/m", b); ok {
				t.Fatalf("displaced connector %s still routes lab/m", b)
			}
		}
		if got, err := r.Select("lab/m", nil, nil); err != nil || got.Backend != "local" {
			t.Fatalf("selected %v, %v", got, err)
		}
		if _, ok := r.UpstreamForModel("lab/other", "connector-a"); !ok {
			t.Fatal("lost unrelated connector route")
		}
		r.SetDiscovered("local", "lab", nil)
		if r.Has("lab/m") {
			t.Fatal("withdrawing local discovery resurrected a displaced route")
		}
		attach("lab/m", "connector-a")
	}
}
