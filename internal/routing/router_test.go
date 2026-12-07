package routing

import (
	"strings"
	"testing"
	"time"

	"mellomting/internal/config"
)

func testConfig() *config.Config {
	return &config.Config{
		Backends: map[string]config.Backend{
			"back-a": {BaseURL: "http://127.0.0.1:8001", UpstreamModel: "Up/A"},
			"back-b": {BaseURL: "http://127.0.0.1:8002", UpstreamModel: "Up/B"},
			"back-c": {BaseURL: "http://127.0.0.1:8003", UpstreamModel: "Up/C"},
		},
		Models: map[string]config.Model{
			"qwen-coder": {
				Type:     "generation",
				Strategy: "least-inflight",
				Backends: []config.BackendRef{
					{Name: "back-a"},
					{Name: "back-b"},
				},
			},
			"embed-small": {
				Type:     "embedding",
				Strategy: "single",
				Backends: []config.BackendRef{{Name: "back-b"}},
			},
		},
	}
}

func TestSelectLeastInflight(t *testing.T) {
	t.Parallel()
	r, err := New(testConfig(), func(name string) Load {
		switch name {
		case "back-a":
			return Load{Inflight: 7}
		case "back-b":
			return Load{Inflight: 2}
		}
		return Load{}
	})
	if err != nil {
		t.Fatal(err)
	}
	t1, err := r.Select("qwen-coder", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if t1.Backend != "back-b" {
		t.Fatalf("least-inflight picked %q, want back-b (2 < 7)", t1.Backend)
	}
	if t1.Upstream != "Up/B" || t1.PublicModel != "qwen-coder" || t1.Type != "generation" {
		t.Fatalf("target = %+v", t1)
	}

	// A tie goes to the replica chosen longest ago, first in order when
	// none has been: a client that waits for each answer, so finds every
	// replica idle, alternates rather than staying on the first.
	r2, _ := New(testConfig(), func(string) Load { return Load{Inflight: 3} })
	var got []string
	for range 4 {
		tie, _ := r2.Select("qwen-coder", nil, nil)
		got = append(got, tie.Backend)
	}
	if strings.Join(got, " ") != "back-a back-b back-a back-b" {
		t.Fatalf("ties went to %v", got)
	}
	// Fewer in flight still wins over a tie-break.
	r3, _ := New(testConfig(), func(name string) Load {
		if name == "back-a" {
			return Load{Inflight: 1}
		}
		return Load{}
	})
	for range 3 {
		if tg, _ := r3.Select("qwen-coder", nil, nil); tg.Backend != "back-b" {
			t.Fatalf("picked %q over an idle replica", tg.Backend)
		}
	}
}

func TestSelectRoundRobin(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Backends: map[string]config.Backend{
			"back-a": {BaseURL: "http://127.0.0.1:8001", UpstreamModel: "Up/A"},
			"back-b": {BaseURL: "http://127.0.0.1:8002", UpstreamModel: "Up/B"},
		},
		Models: map[string]config.Model{
			"m": {Type: "generation", Strategy: "round-robin",
				Backends: []config.BackendRef{{Name: "back-a"}, {Name: "back-b"}}},
		},
	}
	r, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"back-a", "back-b", "back-a", "back-b"}
	for i, w := range want {
		t1, err := r.Select("m", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if t1.Backend != w {
			t.Fatalf("pick %d = %q, want %q", i, t1.Backend, w)
		}
	}
}

func TestSelectExcludeAndNone(t *testing.T) {
	t.Parallel()
	r, err := New(testConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t1, err := r.Select("qwen-coder", []string{"back-a"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if t1.Backend != "back-b" {
		t.Fatalf("exclude back-a -> %q, want back-b", t1.Backend)
	}
	if _, err := r.Select("qwen-coder", []string{"back-a", "back-b"}, nil); err != ErrNoEligibleBackend {
		t.Fatalf("all excluded: err = %v", err)
	}
}

func TestPassiveHealth(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	h := newHealth(func() time.Time { return now })

	if h.unavailable("back-a") {
		t.Fatal("fresh backend marked unavailable")
	}
	h.recordFailure("back-a")
	if !h.unavailable("back-a") {
		t.Fatal("failure did not cool down the backend")
	}
	// Cooldown grows with consecutive failures and is capped.
	first := h.states["back-a"].until
	now = now.Add(3 * time.Second) // still inside the first (5s) cooldown
	if !h.unavailable("back-a") {
		t.Fatal("backend admitted inside its own cooldown")
	}
	h.recordFailure("back-a") // streak 2: 10s cooldown
	second := h.states["back-a"].until
	if !second.After(first.Add(healthBaseCooldown)) {
		t.Fatalf("cooldown did not grow: first=%v second=%v", first, second)
	}
	now = now.Add(healthMaxCooldown + 2*time.Second) // well past any cap
	if h.unavailable("back-a") {
		t.Fatal("cooldown did not expire (cap exceeded)")
	}

	// Success clears the state.
	now = time.Unix(1000, 0)
	h.recordFailure("back-b")
	h.recordSuccess("back-b")
	if h.unavailable("back-b") {
		t.Fatal("success did not clear the state")
	}
}

func TestHealthExcludesFromSelection(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	r, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	r.health = newHealth(func() time.Time { return now })

	t1, err := r.Select("qwen-coder", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if t1.Backend != "back-a" {
		t.Fatalf("baseline = %q, want back-a", t1.Backend)
	}

	r.RecordFailure("back-a")
	t2, err := r.Select("qwen-coder", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if t2.Backend != "back-b" {
		t.Fatalf("after failure = %q, want back-b", t2.Backend)
	}

	// Both cooling down: nothing selectable.
	r.RecordFailure("back-b")
	if _, err := r.Select("qwen-coder", nil, nil); err != ErrNoEligibleBackend {
		t.Fatalf("all cooling: err = %v", err)
	}

	// Success re-admits.
	r.RecordSuccess("back-a")
	t3, _ := r.Select("qwen-coder", []string{"back-b"}, nil)
	if t3.Backend != "back-a" {
		t.Fatalf("after success = %q, want back-a", t3.Backend)
	}
}

func TestSelectUnknownAndAccessors(t *testing.T) {
	t.Parallel()
	r, err := New(testConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Select("nope", nil, nil); err != ErrUnknownModel {
		t.Fatalf("err = %v", err)
	}
	// provider/model syntax must not implicitly resolve.
	if _, err := r.Select("provider/qwen-coder", nil, nil); err != ErrUnknownModel {
		t.Fatalf("provider/model syntax accepted: %v", err)
	}
	if r.Has("qwen-coder") != true || r.Has("nope") != false {
		t.Fatal("Has wrong")
	}
	if got := r.List(); len(got) != 2 || got[0] != "embed-small" || got[1] != "qwen-coder" {
		t.Fatalf("List = %v", got)
	}
	if r.TypeOf("embed-small") != "embedding" {
		t.Fatalf("TypeOf = %q", r.TypeOf("embed-small"))
	}
	if up, ok := r.UpstreamForModel("qwen-coder", "back-a"); !ok || up != "Up/A" {
		t.Fatalf("UpstreamForModel = %q %v", up, ok)
	}
	if _, ok := r.UpstreamForModel("qwen-coder", "ghost"); ok {
		t.Fatal("UpstreamForModel ghost should fail")
	}
	if _, ok := r.UpstreamForModel("nope", "back-a"); ok {
		t.Fatal("UpstreamForModel of an unknown model should fail")
	}
}

func TestNewRejectsBadShapes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		mut  func(*config.Config)
	}{
		{"no models", func(c *config.Config) { c.Models = nil }},
		{"model without backends", func(c *config.Config) {
			m := c.Models["qwen-coder"]
			m.Backends = nil
			c.Models["qwen-coder"] = m
		}},
		{"unknown backend ref", func(c *config.Config) {
			m := c.Models["qwen-coder"]
			m.Backends = []config.BackendRef{{Name: "ghost"}}
			c.Models["qwen-coder"] = m
		}},
		{"unsupported strategy", func(c *config.Config) {
			m := c.Models["qwen-coder"]
			m.Strategy = "latency-learning"
			c.Models["qwen-coder"] = m
		}},
	}
	for _, tc := range cases {
		cfg := testConfig()
		tc.mut(cfg)
		if _, err := New(cfg, nil); err == nil {
			t.Fatalf("%s: accepted", tc.name)
		}
	}
}

// FIX-24b (T-Q6 style): the config validator and the router must agree
// on the routing strategy set. The router derives its acceptance list
// from config.SupportedStrategies, so this test guards against drift
// (e.g. someone re-introducing a literal list in either package).
func TestStrategySetAgreesWithConfig(t *testing.T) {
	t.Parallel()

	// Every canonical strategy is accepted by the router.
	for _, s := range config.SupportedStrategies {
		cfg := testConfig()
		m := cfg.Models["qwen-coder"]
		m.Strategy = s
		cfg.Models["qwen-coder"] = m
		if _, err := New(cfg, nil); err != nil {
			t.Fatalf("router rejects canonical strategy %q: %v", s, err)
		}
	}

	// A strategy outside the canonical set is rejected.
	cfg := testConfig()
	m := cfg.Models["qwen-coder"]
	m.Strategy = "latency-learning"
	cfg.Models["qwen-coder"] = m
	if _, err := New(cfg, nil); err == nil {
		t.Fatal("router accepted a non-canonical strategy")
	}
}

// Round-robin must stay fair when the candidate set shrinks. The counter
// is shared per model while exclusions and health cooldowns remove
// replicas, so indexing into the candidate slice by len(cands) used to
// lock the counter's parity onto a subset: with the proxy's retry loop
// (one Select per attempt, with a growing exclude list) three equal
// replicas received 200/400/600 of 1200 picks, and two replicas left one
// of them never receiving a first attempt.
func TestRoundRobinFairWhenCandidatesShrink(t *testing.T) {
	cfg := &config.Config{
		Backends: map[string]config.Backend{
			"A": {UpstreamModel: "U"}, "B": {UpstreamModel: "U"}, "C": {UpstreamModel: "U"},
		},
		Models: map[string]config.Model{
			"m": {Type: "generation", Strategy: "round-robin", Backends: []config.BackendRef{
				{Name: "A"}, {Name: "B"}, {Name: "C"},
			}},
		},
	}
	r, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	// The proxy's retry shape: attempt 0 over all replicas, attempt 1
	// excluding whichever was just tried.
	const requests = 600
	counts := map[string]int{}
	for range requests {
		first, err := r.Select("m", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		counts[first.Backend]++
		second, err := r.Select("m", []string{first.Backend}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if second.Backend == first.Backend {
			t.Fatalf("Select returned the excluded backend %q", first.Backend)
		}
		counts[second.Backend]++
	}
	// 1200 picks over 3 replicas; allow a small remainder, not a 2x skew.
	const want = requests * 2 / 3
	for _, name := range []string{"A", "B", "C"} {
		if got := counts[name]; got < want-len(counts) || got > want+len(counts) {
			t.Errorf("backend %s got %d picks, want ~%d (counts: %v)", name, got, want, counts)
		}
	}
}

// A strategy accepted by config but not implemented by Select must fail
// at construction rather than silently returning replica 0, which may be
// excluded or in cooldown.
func TestUnimplementedStrategyIsNotSilent(t *testing.T) {
	cfg := &config.Config{
		Backends: map[string]config.Backend{"A": {UpstreamModel: "U"}, "B": {UpstreamModel: "U"}},
		Models: map[string]config.Model{
			"m": {Type: "generation", Strategy: "round-robin", Backends: []config.BackendRef{
				{Name: "A"}, {Name: "B"},
			}},
		},
	}
	r, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Reach past New's validation the way a future config-only addition
	// would: the router entry carries a strategy Select does not handle.
	e := r.models["m"]
	e.strategy = "not-implemented"
	r.models["m"] = e

	if _, err := r.Select("m", []string{"A"}, nil); err == nil {
		t.Fatal("Select accepted an unimplemented strategy instead of failing closed")
	}
}

func TestCooldownUntil(t *testing.T) {
	cfg := &config.Config{
		Backends: map[string]config.Backend{"back-a": {BaseURL: "http://127.0.0.1:8001", UpstreamModel: "Up/A"}},
		Models:   map[string]config.Model{"m": {Type: "generation", Strategy: "single", Backends: []config.BackendRef{{Name: "back-a"}}}},
	}
	r, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := r.CooldownUntil("back-a"); ok {
		t.Fatal("healthy backend reported in cooldown")
	}
	r.RecordFailure("back-a")
	if until, ok := r.CooldownUntil("back-a"); !ok || !until.After(time.Now()) {
		t.Fatalf("after failure: %v %v", until, ok)
	}
	r.RecordSuccess("back-a")
	if _, ok := r.CooldownUntil("back-a"); ok {
		t.Fatal("success left the cooldown")
	}
}
