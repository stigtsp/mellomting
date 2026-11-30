// Package routing maps public model names to one eligible backend per
// request and its upstream model name (PLAN §13, §19, §70, §93).
//
// Strategies (PLAN §19): single, round-robin, weighted-round-robin,
// least-inflight, weighted-least-inflight. single/round-robin/WRR are
// deterministic for a given configuration; the least-inflight variants
// pick by live admission load, which changes with concurrent traffic, so
// their selection order is not deterministic across calls. There is no
// latency learning in v1.
//
// Passive health (PLAN §70): a backend that fails at the connection
// level is marked temporarily unavailable with an exponentially growing
// cooldown that resets on the first observed success. The state is
// bounded (one entry per configured backend).
package routing

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"mellomting/internal/config"
	"mellomting/internal/discovery"
)

var (
	// ErrUnknownModel is returned when a public model name is not
	// configured.
	ErrUnknownModel = errors.New("unknown model")
	// ErrNoEligibleBackend is returned when a model has backends but
	// none is selectable right now (all excluded by the caller or all
	// temporarily unavailable per passive health).
	ErrNoEligibleBackend = errors.New("no eligible backend")
)

// supportedStrategies is the router's acceptance set, derived from the
// canonical config.SupportedStrategies list so the config validator and
// the router can never drift (FIX-24b).
var supportedStrategies = func() map[string]bool {
	m := make(map[string]bool, len(config.SupportedStrategies))
	for _, s := range config.SupportedStrategies {
		m[s] = true
	}
	return m
}()

// Passive-health timing (PLAN §70): short base cooldown, exponential
// growth, capped. Deliberately not configuration: the operator controls
// availability through backends, not through internal heuristics.
const (
	healthBaseCooldown = 5 * time.Second
	healthMaxCooldown  = time.Minute
	healthShiftCap     = 16
)

// Target is the routing decision for one request.
type Target struct {
	// PublicModel is the client-visible model name.
	PublicModel string
	// Backend is the configured backend name.
	Backend string
	// Upstream is the model name to send to the backend.
	Upstream string
	// Type is "generation", "embedding", or "decision".
	Type string
}

// replica is one configured backend behind a public model.
type replica struct {
	name     string
	upstream string
	weight   int
	// card is what an attached replica's server reports of the model:
	// its window and capabilities (PLAN §104, MODEL_METADATA_DESIGN §1).
	// A configured replica's lives in Router.static, since it changes.
	card discovery.Model
}

type modelEntry struct {
	typ      string
	strategy string
	replicas []replica
	policy   config.ModelPolicy
}

// Router maps public models to their backend replicas and applies the
// per-model strategy, the caller's exclusion set, and passive health.
// It is safe for concurrent use.
type Router struct {
	models map[string]modelEntry
	order  []string

	health   *health
	inflight func(backendName string) int

	rrMu sync.Mutex
	rr   map[string]uint64 // per-model round-robin counter

	wrrMu sync.Mutex
	wrr   map[string]*wrrState // per-model smooth weighted round-robin

	// Attached-agent models (PLAN §104): public name -> its owning key
	// and replicas, each an attachment's backend. Static models are
	// immutable and take precedence; this table changes as agents attach
	// and detach.
	dynMu sync.RWMutex
	dyn   map[string]dynModel

	// static is what each configured backend's server last reported of
	// the model it serves, by backend name; SetReported keeps it.
	staticMu sync.RWMutex
	static   map[string]discovery.Model
}

// dynModel is one attached model: the agent key that registered it and
// the attachments serving it.
type dynModel struct {
	owner    string
	replicas []replica
}

var (
	// ErrStaticModel is returned when an attached agent advertises a
	// name a configured model already uses: configuration always wins.
	ErrStaticModel = errors.New("model name is configured statically")
	// ErrModelOwned is returned when another agent key already serves
	// the name: replicas may only join a name their own key registered,
	// so one key cannot intercept another key's traffic.
	ErrModelOwned = errors.New("model name is served by another agent key")
)

// AddDynamic routes publicModel to an attached agent's backend, which
// serves it as card.ID (PLAN §104). owner is the agent key's ID:
// attachments of the same key may serve one name, balanced
// least-inflight; another key cannot join it. card carries what the
// agent's server reports of the model.
func (r *Router) AddDynamic(publicModel, backendName string, card discovery.Model, owner string) error {
	if _, ok := r.models[publicModel]; ok {
		return ErrStaticModel
	}
	r.dynMu.Lock()
	defer r.dynMu.Unlock()
	m, exists := r.dyn[publicModel]
	if exists && m.owner != owner {
		return ErrModelOwned
	}
	if slices.ContainsFunc(m.replicas, func(rep replica) bool { return rep.name == backendName }) {
		return nil
	}
	m.owner = owner
	m.replicas = append(m.replicas, replica{name: backendName, upstream: card.ID, weight: 1, card: card})
	r.dyn[publicModel] = m
	return nil
}

// SetReported records what a configured backend's server reports of
// the model the backend serves; the zero Model forgets it.
func (r *Router) SetReported(backendName string, card discovery.Model) {
	r.staticMu.Lock()
	defer r.staticMu.Unlock()
	if card == (discovery.Model{}) {
		delete(r.static, backendName)
		return
	}
	r.static[backendName] = card
}

// Info is what /v1/models advertises of a model.
type Info struct {
	// ContextLength is 0 when unknown.
	ContextLength int
	Caps          discovery.Capabilities
	// MaxOutputTokens is the configured output cap, 0 when none.
	MaxOutputTokens int
	// Type is "generation", "embedding" or "decision"; "" for an
	// attached model, whose type is not declared.
	Type string
}

// Info returns what to advertise of a model: the smallest window its
// replicas report and what all of those that report can do, since a
// request may land on any of them; a configured policy.context_length
// overrides the window (MODEL_METADATA_DESIGN §1-2).
func (r *Router) Info(publicModel string) Info {
	var cards []discovery.Model
	var info Info
	if m, ok := r.models[publicModel]; ok {
		info = Info{ContextLength: m.policy.ContextLength, MaxOutputTokens: m.policy.MaxOutputTokens, Type: m.typ}
		r.staticMu.RLock()
		for _, rep := range m.replicas {
			cards = append(cards, r.static[rep.name])
		}
		r.staticMu.RUnlock()
	} else {
		r.dynMu.RLock()
		for _, rep := range r.dyn[publicModel].replicas {
			cards = append(cards, rep.card)
		}
		r.dynMu.RUnlock()
	}
	caps := make([]discovery.Capabilities, len(cards))
	window := 0
	for i, c := range cards {
		caps[i] = c.Caps
		if c.ContextLength > 0 && (window == 0 || c.ContextLength < window) {
			window = c.ContextLength
		}
	}
	if info.ContextLength == 0 {
		info.ContextLength = window
	}
	info.Caps = discovery.Intersect(caps...)
	return info
}

// RemoveDynamic drops every route to an attached agent's backend; a
// model left without replicas disappears.
func (r *Router) RemoveDynamic(backendName string) {
	r.dynMu.Lock()
	defer r.dynMu.Unlock()
	for name, m := range r.dyn {
		m.replicas = slices.DeleteFunc(slices.Clone(m.replicas), func(rep replica) bool { return rep.name == backendName })
		if len(m.replicas) == 0 {
			delete(r.dyn, name)
		} else {
			r.dyn[name] = m
		}
	}
	r.health.recordSuccess(backendName)
}

// lookup returns a model's entry, static first.
func (r *Router) lookup(publicModel string) (modelEntry, bool) {
	if e, ok := r.models[publicModel]; ok {
		return e, true
	}
	r.dynMu.RLock()
	defer r.dynMu.RUnlock()
	m, ok := r.dyn[publicModel]
	if !ok {
		return modelEntry{}, false
	}
	// No type: a server's model list does not say whether a model
	// generates or embeds, so both endpoints are left to the server.
	return modelEntry{strategy: "least-inflight", replicas: slices.Clone(m.replicas)}, true
}

// wrrState is the classic smooth weighted round-robin state indexed by
// replica position within the model.
type wrrState struct {
	current []int
}

// New builds a Router from validated configuration (PLAN §93).
// inflight reports current per-backend load for the *-inflight
// strategies; it may be nil (treated as zero load).
func New(cfg *config.Config, inflight func(string) int) (*Router, error) {
	if len(cfg.Models) == 0 && !cfg.Agents.Enabled {
		return nil, errors.New("routing: at least one public model is required")
	}
	if inflight == nil {
		inflight = func(string) int { return 0 }
	}
	r := &Router{
		models:   make(map[string]modelEntry, len(cfg.Models)),
		rr:       make(map[string]uint64, len(cfg.Models)),
		wrr:      make(map[string]*wrrState, len(cfg.Models)),
		health:   newHealth(time.Now),
		inflight: inflight,
		dyn:      make(map[string]dynModel),
		static:   make(map[string]discovery.Model),
	}
	names := make([]string, 0, len(cfg.Models))
	for name, m := range cfg.Models {
		if len(m.Backends) == 0 {
			return nil, fmt.Errorf("routing: model %q has no backends", name)
		}
		if !supportedStrategies[m.Strategy] {
			return nil, fmt.Errorf("routing: model %q has unsupported strategy %q", name, m.Strategy)
		}
		reps := make([]replica, 0, len(m.Backends))
		for _, ref := range m.Backends {
			b, ok := cfg.Backends[ref.Name]
			if !ok {
				return nil, fmt.Errorf("routing: model %q references unknown backend %q", name, ref.Name)
			}
			if b.UpstreamModel == "" {
				return nil, fmt.Errorf("routing: backend %q has no upstream_model", ref.Name)
			}
			w := max(ref.Weight, 1)
			reps = append(reps, replica{name: ref.Name, upstream: b.UpstreamModel, weight: w})
		}
		r.models[name] = modelEntry{typ: m.Type, strategy: m.Strategy, replicas: reps, policy: m.Policy}
		names = append(names, name)
	}
	slices.Sort(names)
	r.order = names
	return r, nil
}

// Select picks the backend for one attempt of a request (PLAN §19, §22).
// exclude removes the backends already tried for this request
// (fallback never repeats a tried backend while others remain).
func (r *Router) Select(publicModel string, exclude []string) (Target, error) {
	entry, ok := r.lookup(publicModel)
	if !ok {
		return Target{}, ErrUnknownModel
	}
	cands := make([]int, 0, len(entry.replicas))
	for i, rep := range entry.replicas {
		if excluded(exclude, rep.name) || r.health.unavailable(rep.name) {
			continue
		}
		cands = append(cands, i)
	}
	if len(cands) == 0 {
		return Target{}, ErrNoEligibleBackend
	}

	pick := cands[0]
	switch entry.strategy {
	case "single":
		pick = cands[0]
	case "round-robin":
		r.rrMu.Lock()
		r.rr[publicModel]++
		n := r.rr[publicModel] - 1
		r.rrMu.Unlock()
		// Rotate over the whole replica ring and take the first
		// eligible one, rather than indexing into the candidate slice.
		// The counter is shared per model while the candidate set
		// shrinks with exclusions and health cooldowns, so indexing by
		// len(cands) locks the counter's parity onto a subset: with the
		// proxy's retry loop (one Select per attempt, with a growing
		// exclude list) three equal replicas received 200/400/600 of
		// 1200 picks, and with two replicas one never saw a first
		// attempt at all. Rotating over the full ring keeps the
		// counter's meaning independent of how many replicas happen to
		// be eligible.
		start := int(n % uint64(len(entry.replicas)))
		for k := range entry.replicas {
			if i := (start + k) % len(entry.replicas); slices.Contains(cands, i) {
				pick = i
				break
			}
		}
	case "weighted-round-robin":
		// nextWRR returns a replica index (drawn from cands); unlike
		// "round-robin" it is not a position within cands, so no outer
		// indexing is applied here.
		pick = r.nextWRR(publicModel, entry, cands)
	case "least-inflight":
		best := cands[0]
		for _, i := range cands[1:] {
			if r.inflight(entry.replicas[i].name) < r.inflight(entry.replicas[best].name) {
				best = i
			}
		}
		pick = best
	case "weighted-least-inflight":
		best := cands[0]
		bestScore := score(entry.replicas[best], r.inflight)
		for _, i := range cands[1:] {
			if s := score(entry.replicas[i], r.inflight); s < bestScore {
				best, bestScore = i, s
			}
		}
		pick = best
	default:
		// New validates the strategy against config.SupportedStrategies,
		// but that coupling is one-directional: a name added there but
		// not here would otherwise fall through with pick unset and
		// return a replica that may be excluded or in cooldown, which
		// the proxy would then retry against for its whole budget.
		return Target{}, fmt.Errorf("routing: unimplemented strategy %q", entry.strategy)
	}
	rep := entry.replicas[pick]
	return Target{
		PublicModel: publicModel,
		Backend:     rep.name,
		Upstream:    rep.upstream,
		Type:        entry.typ,
	}, nil
}

// score is the weighted least-inflight score (PLAN §19, approximate):
// (inflight + 1) / weight.
func score(rep replica, inflight func(string) int) float64 {
	return float64(inflight(rep.name)+1) / float64(rep.weight)
}

// nextWRR runs one iteration of the classic smooth weighted round-robin
// (deterministic; ties resolve to the earlier replica position).
func (r *Router) nextWRR(model string, entry modelEntry, cands []int) int {
	r.wrrMu.Lock()
	defer r.wrrMu.Unlock()
	st := r.wrr[model]
	if st == nil {
		st = &wrrState{current: make([]int, len(entry.replicas))}
		r.wrr[model] = st
	}
	// The router is immutable for a given configuration, so the state
	// either already matches the replica count or was just created to
	// match; one conditional is enough.
	if len(st.current) != len(entry.replicas) {
		st = &wrrState{current: make([]int, len(entry.replicas))}
		r.wrr[model] = st
	}
	total := 0
	for _, i := range cands {
		st.current[i] += entry.replicas[i].weight
		total += entry.replicas[i].weight
	}
	best := cands[0]
	for _, i := range cands[1:] {
		if st.current[i] > st.current[best] {
			best = i
		}
	}
	st.current[best] -= total
	return best
}

func excluded(exclude []string, name string) bool {
	return slices.Contains(exclude, name)
}

// Has reports whether the public model exists (without saying more).
func (r *Router) Has(publicModel string) bool {
	_, ok := r.lookup(publicModel)
	return ok
}

// List returns the public model names, static and attached, sorted.
func (r *Router) List() []string {
	out := slices.Clone(r.order)
	r.dynMu.RLock()
	for name := range r.dyn {
		out = append(out, name)
	}
	r.dynMu.RUnlock()
	slices.Sort(out)
	return out
}

// TypeOf returns the model type ("generation", "embedding", or
// "decision").
func (r *Router) TypeOf(publicModel string) string {
	e, ok := r.lookup(publicModel)
	if !ok {
		return ""
	}
	return e.typ
}

// UpstreamForModel returns the upstream name backendName serves
// publicModel under, for static and attached models alike.
func (r *Router) UpstreamForModel(publicModel, backendName string) (string, bool) {
	e, ok := r.lookup(publicModel)
	if !ok {
		return "", false
	}
	for _, rep := range e.replicas {
		if rep.name == backendName {
			return rep.upstream, true
		}
	}
	return "", false
}

// RecordFailure marks a backend temporarily unavailable after a
// connection-level failure (PLAN §70). Cooldowns grow exponentially
// with consecutive failures and are capped.
func (r *Router) RecordFailure(backendName string) {
	// A failure reported after an attachment's routes were removed would
	// otherwise leave its state behind for good: attachment names are
	// never reused. The lock keeps RemoveDynamic, which clears the
	// state, from running between the check and the record.
	r.dynMu.RLock()
	defer r.dynMu.RUnlock()
	if !r.routableLocked(backendName) {
		return
	}
	r.health.recordFailure(backendName)
}

// routableLocked reports whether a model currently routes to
// backendName. The caller holds dynMu.
func (r *Router) routableLocked(backendName string) bool {
	for _, e := range r.models {
		if slices.ContainsFunc(e.replicas, func(rep replica) bool { return rep.name == backendName }) {
			return true
		}
	}
	for _, m := range r.dyn {
		if slices.ContainsFunc(m.replicas, func(rep replica) bool { return rep.name == backendName }) {
			return true
		}
	}
	return false
}

// RecordSuccess clears a backend's passive-health state after a
// response was received (PLAN §70).
func (r *Router) RecordSuccess(backendName string) {
	r.health.recordSuccess(backendName)
}

// CooldownUntil reports when a backend in passive-health cooldown
// becomes eligible again, for the admin view.
func (r *Router) CooldownUntil(backendName string) (time.Time, bool) {
	h := r.health
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.states[backendName]
	if !ok || !s.until.After(h.now()) {
		return time.Time{}, false
	}
	return s.until, true
}

// --- passive health (PLAN §70) ---

type hState struct {
	until  time.Time
	streak int
}

type health struct {
	mu     sync.Mutex
	now    func() time.Time
	base   time.Duration
	max    time.Duration
	states map[string]*hState
}

func newHealth(now func() time.Time) *health {
	return &health{
		now:    now,
		base:   healthBaseCooldown,
		max:    healthMaxCooldown,
		states: make(map[string]*hState),
	}
}

func (h *health) unavailable(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.states[name]
	return ok && s.until.After(h.now())
}

func (h *health) recordFailure(name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.states[name]
	if s == nil {
		s = &hState{}
		h.states[name] = s
	}
	s.streak++
	shift := min(s.streak-1, healthShiftCap)
	cooldown := min(h.base<<shift, h.max)
	s.until = h.now().Add(cooldown)
}

func (h *health) recordSuccess(name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.states, name)
}
