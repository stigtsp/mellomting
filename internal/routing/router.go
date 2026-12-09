// Package routing maps public model names to one eligible backend per
// request and its upstream model name (PLAN §13, §19, §70, §93).
//
// Strategies (PLAN §19): single, round-robin, least-inflight. single and
// round-robin are deterministic for a given configuration; least-inflight
// picks by live admission load, which changes with concurrent traffic, so
// its selection order is not deterministic across calls. There is no
// latency learning in v1.
//
// Session affinity (docs/SESSION_AFFINITY.md): a least-inflight request
// that carries a session digest goes to the replica its digest ranks
// highest by rendezvous hashing, so a conversation's turns find the
// engine's prefix cache, and to the next in rank while that one has no
// free admission slot.
//
// Passive health (PLAN §70): a backend that fails at the connection
// level is marked temporarily unavailable with an exponentially growing
// cooldown that resets on the first observed success. The state is
// bounded: one entry per routable backend.
package routing

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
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
	// Affinity is how a session digest placed the request: "home" on its
	// first-ranked replica, "spill" on another, "" when it played no part.
	Affinity string
}

// Load is a backend's admission state: Inflight counts queued and
// admitted requests, Capacity the admission slots (0 when unknown).
type Load struct {
	Inflight, Admitted, Capacity int
}

// replica is one backend behind a public model.
type replica struct {
	name     string
	upstream string
	// affinity is what session affinity ranks the replica by: a stable
	// identity, so a session keeps its replica across a connector's
	// reattach, when its backend name changes. The backend name for
	// configured replicas, whose names are stable.
	affinity string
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

	health *health
	load   func(backendName string) Load

	rrMu sync.Mutex
	rr   map[string]uint64 // per-model round-robin counter
	// picked is when least-inflight last chose each replica of a model,
	// as a count of picks, to break its ties.
	picked map[string]map[string]uint64
	picks  uint64

	// Attached-connector models (PLAN §104): public name -> its owning key
	// and replicas, each an attachment's backend. Static models are
	// immutable and take precedence; this table changes as connectors attach
	// and detach.
	dynMu sync.RWMutex
	dyn   map[string]dynModel

	// static is what each configured backend's server last reported of
	// the model it serves, by backend name; SetReported keeps it.
	staticMu sync.RWMutex
	static   map[string]discovery.Model
}

// dynModel is one attached model: the connector key that registered it and
// the attachments serving it.
type dynModel struct {
	owner    string
	replicas []replica
}

var (
	// ErrStaticModel is returned when an attached connector advertises a
	// name a configured model already uses: configuration always wins.
	ErrStaticModel = errors.New("model name is configured statically")
	// ErrModelOwned is returned when another connector key already serves
	// the name: replicas may only join a name their own key registered,
	// so one key cannot intercept another key's traffic.
	ErrModelOwned = errors.New("model name is served by another connector key")
)

// AddDynamic routes publicModel to an attached connector's backend, which
// serves it as card.ID (PLAN §104). owner is the connector key's ID:
// attachments of the same key may serve one name, balanced
// least-inflight; another key cannot join it. card carries what the
// connector's server reports of the model. affinity is the attachment's
// stable identity for session affinity, "" for the backend name.
func (r *Router) AddDynamic(publicModel, backendName string, card discovery.Model, owner, affinity string) error {
	if _, ok := r.models[publicModel]; ok {
		return ErrStaticModel
	}
	r.dynMu.Lock()
	defer r.dynMu.Unlock()
	return r.addDynamic(publicModel, backendName, card, owner, affinity)
}

func (r *Router) addDynamic(publicModel, backendName string, card discovery.Model, owner, affinity string) error {
	m, exists := r.dyn[publicModel]
	if exists && m.owner != owner {
		return ErrModelOwned
	}
	if slices.ContainsFunc(m.replicas, func(rep replica) bool { return rep.name == backendName }) {
		return nil
	}
	m.owner = owner
	// Lookups keep their prefix after releasing dynMu. Appending leaves
	// it intact, and RemoveDynamic copies the survivors on detach.
	m.replicas = append(m.replicas, replica{name: backendName, upstream: card.ID, card: card, affinity: cmp.Or(affinity, backendName)})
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

// RemoveDynamic drops every route to an attached connector's backend; a
// model left without replicas disappears.
func (r *Router) RemoveDynamic(backendName string) {
	r.dynMu.Lock()
	defer r.dynMu.Unlock()
	r.removeDynamic(backendName, nil)
	r.health.recordSuccess(backendName)
}

func (r *Router) removeDynamic(backendName string, keep map[string]discovery.Model) {
	for name, m := range r.dyn {
		i := slices.IndexFunc(m.replicas, func(rep replica) bool { return rep.name == backendName })
		if i < 0 {
			continue
		}
		if card, ok := keep[name]; ok {
			if m.replicas[i].card != card {
				m.replicas = slices.Clone(m.replicas)
				m.replicas[i].card = card
				r.dyn[name] = m
			}
			continue
		}
		if len(m.replicas) == 1 {
			delete(r.dyn, name)
			// Its pick history goes with it, or names a connector
			// registered and dropped would pile up.
			r.rrMu.Lock()
			delete(r.picked, name)
			delete(r.rr, name)
			r.rrMu.Unlock()
		} else {
			m.replicas = slices.Concat(m.replicas[:i], m.replicas[i+1:])
			r.dyn[name] = m
		}
	}
}

// SetDiscovered replaces one local server’s routes under the same lock used
// for connector registration. The empty owner is reserved for local servers.
func (r *Router) SetDiscovered(backendName, namespace string, cards map[string]discovery.Model) {
	public := make(map[string]discovery.Model, len(cards))
	for _, card := range cards {
		name, err := config.ConnectorRegisteredName(namespace, card.ID, "")
		if err == nil {
			public[name] = card
		}
	}
	r.dynMu.Lock()
	defer r.dynMu.Unlock()
	r.removeDynamic(backendName, public)
	for name, card := range public {
		if _, static := r.models[name]; static {
			continue
		}
		// Local discovery outranks an attachment regardless of registration
		// order. Drop every connector replica before publishing the local one.
		if r.dyn[name].owner != "" {
			delete(r.dyn, name)
		}
		_ = r.addDynamic(name, backendName, card, "", "")
	}
}

// LocalModels returns discovered public names grouped by configured backend.
func (r *Router) LocalModels() map[string][]string {
	r.dynMu.RLock()
	defer r.dynMu.RUnlock()
	out := map[string][]string{}
	for name, m := range r.dyn {
		if m.owner == "" {
			for _, rep := range m.replicas {
				out[rep.name] = append(out[rep.name], name)
			}
		}
	}
	return out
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
	return modelEntry{strategy: "least-inflight", replicas: m.replicas}, true
}

// New builds a Router from validated configuration (PLAN §93).
// inflight reports current per-backend load for least-inflight; it may
// be nil (treated as zero load).
func New(cfg *config.Config, load func(string) Load) (*Router, error) {
	if len(cfg.Models) == 0 && !cfg.Connectors.Enabled && !cfg.DiscoversModels() {
		return nil, errors.New("routing: at least one public model is required")
	}
	if load == nil {
		load = func(string) Load { return Load{} }
	}
	r := &Router{
		models: make(map[string]modelEntry, len(cfg.Models)),
		rr:     make(map[string]uint64, len(cfg.Models)),
		picked: make(map[string]map[string]uint64, len(cfg.Models)),
		health: newHealth(time.Now),
		load:   load,
		dyn:    make(map[string]dynModel),
		static: make(map[string]discovery.Model),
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
			reps = append(reps, replica{name: ref.Name, upstream: b.UpstreamModel, affinity: ref.Name})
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
// (fallback never repeats a tried backend while others remain). session
// is the request's session digest, nil for none; only least-inflight
// models use it, since the other strategies are the operator's explicit
// choice of order.
func (r *Router) Select(publicModel string, exclude []string, session []byte) (Target, error) {
	entry, ok := r.lookup(publicModel)
	if !ok {
		return Target{}, ErrUnknownModel
	}
	eligible := func(rep replica) bool {
		return !slices.Contains(exclude, rep.name) && !r.health.unavailable(rep.name)
	}
	pick := slices.IndexFunc(entry.replicas, eligible)
	if pick < 0 {
		return Target{}, ErrNoEligibleBackend
	}
	switch entry.strategy {
	case "single":
	case "round-robin":
		r.rrMu.Lock()
		r.rr[publicModel]++
		n := r.rr[publicModel] - 1
		r.rrMu.Unlock()
		// Rotate over all replicas so exclusions do not skew the counter.
		// If there's no eligible replica from start onward, pick already
		// holds the first eligible one after wrapping.
		start := int(n % uint64(len(entry.replicas)))
		if start > pick {
			if i := slices.IndexFunc(entry.replicas[start:], eligible); i >= 0 {
				pick = start + i
			}
		}
	case "least-inflight":
		if len(session) > 0 {
			if i, placed := r.bySession(publicModel, entry.replicas, eligible, session); i >= 0 {
				rep := entry.replicas[i]
				return Target{PublicModel: publicModel, Backend: rep.name, Upstream: rep.upstream, Type: entry.typ, Affinity: placed}, nil
			}
		}
		pick = r.leastInflight(publicModel, entry.replicas, eligible, pick)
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

// leastInflight returns the eligible replica with the fewest requests,
// and of those tied the one it chose longest ago; first is the first
// eligible one. Taking the first in order on a tie sent every request of
// a client that waits for each answer to the same replica, as each
// arrived to find all of them idle.
func (r *Router) leastInflight(model string, reps []replica, eligible func(replica) bool, first int) int {
	r.rrMu.Lock()
	defer r.rrMu.Unlock()
	last := r.picked[model]
	pick, low := first, r.load(reps[first].name).Inflight
	for i := first + 1; i < len(reps); i++ {
		if !eligible(reps[i]) {
			continue
		}
		n := r.load(reps[i].name).Inflight
		if n < low || (n == low && last[reps[i].name] < last[reps[pick].name]) {
			pick, low = i, n
		}
	}
	r.notePickLocked(model, reps, reps[pick].name)
	return pick
}

// notePick records that a least-inflight model placed a request on
// backend, so its next tie goes elsewhere.
func (r *Router) notePick(model string, reps []replica, backend string) {
	r.rrMu.Lock()
	defer r.rrMu.Unlock()
	r.notePickLocked(model, reps, backend)
}

// notePickLocked keeps only the model's current replicas, so names of
// attachments that came and went do not pile up.
func (r *Router) notePickLocked(model string, reps []replica, backend string) {
	last := r.picked[model]
	if len(last) > len(reps) {
		live := make(map[string]uint64, len(reps))
		for _, rep := range reps {
			if v, ok := last[rep.name]; ok {
				live[rep.name] = v
			}
		}
		last = live
	}
	if last == nil {
		last = make(map[string]uint64, len(reps))
	}
	r.picks++
	last[backend] = r.picks
	r.picked[model] = last
}

// bySession ranks the eligible replicas for a session digest by
// rendezvous hashing and returns the first with a free admission slot:
// "home" when it is the top-ranked one, else "spill". With every slot
// taken it returns the least-inflight replica, so a session never waits
// in one queue while another replica idles. -1 when fewer than two are
// eligible, where there is nothing to choose.
//
// Rendezvous hashing keeps no table and moves only the sessions of a
// replica that leaves or joins. The digest is keyed, so the ranking
// cannot be computed without the edge's secret.
func (r *Router) bySession(model string, reps []replica, eligible func(replica) bool, session []byte) (int, string) {
	type ranked struct {
		i     int
		score uint64
	}
	var order []ranked
	for i, rep := range reps {
		if eligible(rep) {
			order = append(order, ranked{i, affinityScore(session, rep.affinity)})
		}
	}
	if len(order) < 2 {
		return -1, ""
	}
	slices.SortFunc(order, func(a, b ranked) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		// Two attachments of one connector share an identity while the old
		// one drains; the name keeps the order total.
		return cmp.Or(cmp.Compare(reps[a.i].affinity, reps[b.i].affinity), cmp.Compare(reps[a.i].name, reps[b.i].name))
	})
	placed := func(i int) string {
		if i == order[0].i {
			return "home"
		}
		return "spill"
	}
	for _, o := range order {
		if l := r.load(reps[o.i].name); l.Capacity <= 0 || l.Admitted < l.Capacity {
			// Recorded so a request without a session that ties next
			// goes elsewhere.
			r.notePick(model, reps, reps[o.i].name)
			return o.i, placed(o.i)
		}
	}
	i := r.leastInflight(model, reps, eligible, slices.IndexFunc(reps, eligible))
	return i, placed(i)
}

// affinityScore is one replica's rendezvous score for a session digest.
func affinityScore(session []byte, affinity string) uint64 {
	h := sha256.New()
	h.Write(session)
	h.Write([]byte{0})
	h.Write([]byte(affinity))
	return binary.BigEndian.Uint64(h.Sum(nil))
}

// Has reports whether the public model exists.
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
	states map[string]*hState
}

func newHealth(now func() time.Time) *health {
	return &health{now: now, states: make(map[string]*hState)}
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
	s.until = h.now().Add(min(healthBaseCooldown<<shift, healthMaxCooldown))
}

func (h *health) recordSuccess(name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.states, name)
}
