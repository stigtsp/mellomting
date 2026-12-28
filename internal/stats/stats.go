// Package stats keeps the last few minutes of traffic, per second, for
// `mellomting top` (PLAN §43.2): completed requests, refusals and the
// limit behind each, bytes, tokens, latency, and once-a-second gauges
// of in-flight work and backend load.
//
// It exists because a request a limit refuses never enters the
// in-flight registry, so a view of live requests alone shows a calm
// table while clients are being turned away.
//
// Memory is bounded by construction: a fixed ring of one-second buckets
// per series, at most MaxSeries series per dimension (names beyond fold
// into OtherID), and series idle for the whole window are dropped. Every
// method is safe on a nil *Store, so a daemon without an admin socket
// runs the same call sites with nothing recorded.
package stats

import (
	"maps"
	"slices"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// Window is how far back the store remembers.
	Window = 300 * time.Second
	slots  = int(Window / time.Second)
	// MaxSeries bounds the series of each dimension (keys, models,
	// servers, replicas). Model names arrive from connectors and server names from
	// attachments, which reconnect under new names, so neither is
	// bounded by configuration.
	MaxSeries = 64

	// MaxID bounds a series ID or name in bytes. Callers pass routed
	// names; this is the backstop if one passes a client's string.
	MaxID = 256
	// OtherID names the series that collects whatever is past
	// MaxSeries.
	OtherID = "(other)"
	// maxClasses bounds the error classes kept per series. The classes
	// are the proxy's own fixed set; the bound is a backstop.
	maxClasses = 32
)

// Refusal is the limit that turned a request away.
type Refusal string

// Refusals, in the order the export lists them.
const (
	GlobalInflight Refusal = "global_inflight"
	SourceRate     Refusal = "source_rate"
	GlobalRate     Refusal = "global_rate"
	Auth           Refusal = "auth"
	KeyRate        Refusal = "key_rate"
	KeyConcurrency Refusal = "key_concurrency"
	Quota          Refusal = "quota"
	BackendQueue   Refusal = "backend_queue"
	Draining       Refusal = "draining"
	// BodyBudget is the memory shared by request bodies being read
	// (max_buffered_request_bytes × max_inflight_requests).
	BodyBudget Refusal = "body_budget"
)

var refusals = [...]Refusal{GlobalInflight, SourceRate, GlobalRate, Auth, KeyRate, KeyConcurrency, Quota, BackendQueue, Draining, BodyBudget}

func refusalIndex(r Refusal) int {
	for i, x := range refusals {
		if x == r {
			return i
		}
	}
	return -1
}

// terminalRefusal maps the error classes with which the proxy ends a
// request because of a limit, rather than a failure, to the limit.
func terminalRefusal(class string) (Refusal, bool) {
	switch class {
	case "queue_full", "queue_timeout":
		return BackendQueue, true
	case "token_quota":
		return Quota, true
	case "overload":
		return Draining, true
	case "body_budget":
		return BodyBudget, true
	}
	return "", false
}

// Sample is one finished request, as the access log records it. Server
// is the inference server (or connector attachment), not the per-model
// backend name. Tokens are what accounting charged. Affinity is how
// session affinity placed it: "home", "spill", or empty.
type Sample struct {
	KeyID, KeyName, Model, Server string
	Affinity                      string
	Status                        int
	ErrorClass                    string
	BytesIn, BytesOut             int64
	TokensIn, TokensOut           int64
	// Estimated tokens are a charge for usage nobody reported, not a
	// count: no speed is read off them.
	Estimated      bool
	TTFB, Duration time.Duration
	// Stream is a streamed response, whose tokens after the first byte
	// measure the server's decode speed for one request.
	Stream bool
	// Retries is the attempts after the first that reached a backend;
	// Fallbacks is those of them made on a different backend than the
	// attempt before. Rescued is a success that needed a retry.
	Retries, Fallbacks int
	Rescued            bool
}

// Gauges is one second's view of live load, taken off the request path.
type Gauges struct {
	GlobalInflight int
	Keys           map[string]KeyGauge    // by key ID
	Servers        map[string]ServerGauge // by server name
}

// KeyGauge is a key's live state. AtLimit is whether its in-flight count
// was at its concurrent_requests bound when sampled.
type KeyGauge struct {
	Name     string
	Inflight int
	AtLimit  bool
}

// ServerGauge is a server's live state: the edge's admission, and the
// server's own report when it publishes metrics. The counters are the
// engine's totals since it started; the store keeps what each second
// added. CacheHitRate stands in for the cache counters on an engine that
// reports only a ratio, weighted by the prompt tokens of the second.
type ServerGauge struct {
	Admitted, Queued int
	HasMetrics       bool
	Running, Waiting int
	KVPercent        float64
	HasKV            bool

	Preemptions      float64
	PromptTokens     float64
	GenerationTokens float64
	// HasTokens is an engine that counts its prompt and generated
	// tokens, so their per-second deltas are its prefill and decode.
	HasTokens bool
	// ReadAt is when the engine was read, Unix milliseconds: a sample
	// repeating a reading adds nothing, and a new one's deltas cover the
	// time since the last. Zero takes each sample as a new reading.
	ReadAt                  int64
	HasCache                bool
	CacheHits, CacheQueries float64
	CacheHitRate            float64
}

// speedEdges are the per-stream decode speed histogram's upper bounds
// in tokens a second; the last bucket is open.
var speedEdges = [...]float64{5, 10, 15, 20, 30, 40, 50, 75, 100, 150, 200, 300}

const speedBuckets = len(speedEdges) + 1

func speedIndex(v float64) int {
	for i, e := range speedEdges {
		if v <= e {
			return i
		}
	}
	return len(speedEdges)
}

// streamSpeed is a streamed request's decode speed: the tokens after its
// first, over the time after its first byte. ok is false where that
// says little: too few tokens, or too short a stream to time.
func streamSpeed(smp Sample) (float64, bool) {
	gen := smp.Duration - smp.TTFB
	if !smp.Stream || smp.Estimated || smp.TTFB <= 0 || smp.TokensOut < 8 || gen < 250*time.Millisecond {
		return 0, false
	}
	return float64(smp.TokensOut-1) / gen.Seconds(), true
}

// histEdges are the duration and TTFB histograms' upper bounds in
// milliseconds; the last bucket is open.
var histEdges = [...]int64{100, 250, 500, 1000, 2500, 5000, 10000, 30000, 60000, 120000, 300000}

const histBuckets = len(histEdges) + 1

func histIndex(ms int64) int {
	for i, e := range histEdges {
		if ms <= e {
			return i
		}
	}
	return len(histEdges)
}

type bucket struct {
	sec            int64 // unix second this slot holds; stale otherwise
	ok, c4xx, c5xx uint32
	broken         uint32 // of ok: a stream that failed after its headers
	refused        uint32
	refusals       [len(refusals)]uint32
	// Retry counters land on the series of the request's final server
	// (and its key and model), which is where the request is counted.
	retries, fallbacks, rescued uint32
	bytesIn, bytesOut           int64
	tokIn, tokOut, tokEst       int64 // tokEst is the part of tokOut nobody counted
	ttfbSum                     int64 // ms
	ttfbN                       uint32
	durSum                      int64 // ms
	hist                        [histBuckets]uint32
	// ttfbHist is time to first byte on the duration histogram's
	// edges. It costs 48 bytes a bucket: 14 KB a series, about 2.8 MB
	// with every dimension at MaxSeries.
	ttfbHist [histBuckets]uint32
	// gauges
	gauged           bool
	inflight         uint32
	atLimit          bool
	admitted, queued uint32
	metrics          bool
	running, waiting uint32
	kv               float32
	hasKV            bool
	// What the engine's counters added this second.
	preempted            uint32
	hasCache             bool
	cacheHit, cacheQuery uint32
	hasTok               bool
	prefill, decode      uint32
	// tokSpan is the seconds prefill and decode cover: engines are read
	// every few seconds, or later after a failed read.
	tokSpan uint16
	// speed counts streamed requests by decode speed, on speedEdges.
	speed [speedBuckets]uint16
	// Session affinity's placements, on the request's final server.
	home, spill uint32
}

type classRing struct {
	secs [slots]int64
	n    [slots]uint32
}

type series struct {
	id, name string
	// model and server name a replica series.
	model, server string
	last          int64 // newest second with data
	ring          [slots]bucket
	errors        map[string]*classRing
	// prev is a server's last engine counters, to take deltas from.
	prev *counters
	// minutes are a server's token totals a minute, for averages longer
	// than the window.
	minutes [minuteSlots]minute
}

type counters struct {
	preempt, prompt, gen, hits, queries float64
	// readAt and sec are when the reading was taken and sampled.
	readAt, sec int64
}

// minuteSlots is how many minutes of token totals a server keeps: the
// longest average top shows is 15 minutes.
const minuteSlots = 15

// minute is a server's tokens in one minute: the engine's prefill and
// decode, and the output tokens the edge counted at each request's end,
// which stand in for decode when the engine counts none.
type minute struct {
	min                  int64 // unix minute this slot holds; stale otherwise
	prefill, decode, out int64
	engine               bool
}

func (se *series) minuteAt(sec int64) *minute {
	mn := sec / 60
	m := &se.minutes[mn%minuteSlots]
	if m.min != mn {
		*m = minute{min: mn}
	}
	return m
}

// Store holds the window. It is safe for concurrent use.
type Store struct {
	clock  func() time.Time
	mu     sync.Mutex
	global series
	dims   [4]map[string]*series // key, model, server, replica
}

var dimNames = [4]string{"key", "model", "server", "replica"}

const (
	dimKey = iota
	dimModel
	dimServer
	// dimReplica is one model on one server: the server's share of the
	// model, which neither series alone shows.
	dimReplica
)

// New builds an empty store. clock is time.Now when nil.
func New(clock func() time.Time) *Store {
	if clock == nil {
		clock = time.Now
	}
	s := &Store{clock: clock}
	for i := range s.dims {
		s.dims[i] = make(map[string]*series)
	}
	return s
}

// slot returns the bucket for sec, resetting it if it held an older
// second.
func (se *series) slot(sec int64) *bucket {
	b := &se.ring[sec%int64(slots)]
	if b.sec != sec {
		*b = bucket{sec: sec}
	}
	if sec > se.last {
		se.last = sec
	}
	return b
}

// lookup finds or creates a series; past MaxSeries it returns the
// dimension's OtherID series. An empty id records nothing.
func (s *Store) lookup(dim int, id, name string) *series {
	if id == "" {
		return nil
	}
	id, name = clip(id), clip(name)
	m := s.dims[dim]
	if se, ok := m[id]; ok {
		if name != "" && se.name != name {
			se.name = name
		}
		return se
	}
	if len(m) >= MaxSeries {
		id, name = OtherID, OtherID
		if se, ok := m[id]; ok {
			return se
		}
	}
	se := &series{id: id, name: name}
	m[id] = se
	return se
}

// clip cuts s to MaxID bytes on a rune boundary. Unchanged strings are
// returned as is, so the common path does not allocate.
func clip(s string) string {
	if len(s) <= MaxID {
		return s
	}
	n := MaxID
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// replica finds or creates the series of model on server.
func (s *Store) replica(model, server string) *series {
	if model == "" || server == "" {
		return nil
	}
	model, server = clip(model), clip(server)
	se := s.lookup(dimReplica, model+"\x00"+server, server)
	if se != nil && se.id != OtherID {
		se.model, se.server = model, server
	}
	return se
}

func (se *series) addError(class string, sec int64) {
	if class == "" {
		return
	}
	if se.errors == nil {
		se.errors = make(map[string]*classRing)
	}
	r, ok := se.errors[class]
	if !ok {
		if len(se.errors) >= maxClasses {
			class = OtherID
			r = se.errors[class]
		}
		if r == nil {
			r = &classRing{}
			se.errors[class] = r
		}
	}
	i := sec % int64(slots)
	if r.secs[i] != sec {
		r.secs[i], r.n[i] = sec, 0
	}
	r.n[i]++
}

// Record counts a finished request. A request a limit ended (queue
// full or timed out, quota, draining) counts as a refusal, not as an
// error or a completed request.
func (s *Store) Record(smp Sample) {
	if s == nil {
		return
	}
	sec := s.clock().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	targets := [5]*series{&s.global,
		s.lookup(dimKey, smp.KeyID, smp.KeyName),
		s.lookup(dimModel, smp.Model, smp.Model),
		s.lookup(dimServer, smp.Server, smp.Server),
		s.replica(smp.Model, smp.Server)}
	if smp.Affinity == "home" || smp.Affinity == "spill" {
		for _, se := range targets[2:] {
			if se != nil {
				if b := se.slot(sec); smp.Affinity == "home" {
					b.home++
				} else {
					b.spill++
				}
			}
		}
	}
	// A request that retried and was then refused still retried.
	for _, se := range targets {
		if se != nil && (smp.Retries > 0 || smp.Fallbacks > 0) {
			b := se.slot(sec)
			b.retries += clampU32(smp.Retries)
			b.fallbacks += clampU32(smp.Fallbacks)
			if smp.Rescued {
				b.rescued++
			}
		}
	}
	if r, ok := terminalRefusal(smp.ErrorClass); ok && smp.Status >= 400 {
		i := refusalIndex(r)
		for _, se := range targets {
			if se != nil {
				b := se.slot(sec)
				b.refused++
				b.refusals[i]++
			}
		}
		return
	}
	// A 2xx with an error class is a response that broke after its
	// headers: it counts under ok, which is the status the client got,
	// and under broken, so a reader can tell it from a success. A client
	// that canceled its request is not a failure of the server:
	// pressing stop mid-answer would otherwise read as an error rate.
	broken := smp.Status < 400 && smp.ErrorClass != "" && smp.ErrorClass != "ok" &&
		smp.ErrorClass != "client_canceled"
	ttfb, dur := smp.TTFB.Milliseconds(), smp.Duration.Milliseconds()
	speed, timed := streamSpeed(smp)
	if se := targets[3]; se != nil && smp.TokensOut > 0 && !smp.Estimated {
		se.minuteAt(sec).out += smp.TokensOut
	}
	for _, se := range targets {
		if se == nil {
			continue
		}
		b := se.slot(sec)
		switch {
		case smp.Status >= 500:
			b.c5xx++
		case smp.Status >= 400:
			b.c4xx++
		default:
			b.ok++
			if broken {
				b.broken++
			}
		}
		if smp.Status >= 500 || broken {
			se.addError(smp.ErrorClass, sec)
		}
		b.bytesIn += smp.BytesIn
		b.bytesOut += smp.BytesOut
		b.tokIn += smp.TokensIn
		b.tokOut += smp.TokensOut
		if smp.Estimated {
			b.tokEst += smp.TokensOut
		}
		if smp.TTFB > 0 {
			b.ttfbSum += ttfb
			b.ttfbN++
			b.ttfbHist[histIndex(ttfb)]++
		}
		b.durSum += dur
		b.hist[histIndex(dur)]++
		if timed {
			if i := speedIndex(speed); b.speed[i] < 1<<16-1 {
				b.speed[i]++
			}
		}
	}
}

// Refuse counts a request a limit turned away before the proxy saw it.
// Empty identifiers are unattributed (an unauthenticated refusal).
func (s *Store) Refuse(r Refusal, keyID, keyName, model, server string) {
	if s == nil {
		return
	}
	i := refusalIndex(r)
	if i < 0 {
		return
	}
	sec := s.clock().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, se := range [5]*series{&s.global,
		s.lookup(dimKey, keyID, keyName),
		s.lookup(dimModel, model, model),
		s.lookup(dimServer, server, server),
		s.replica(model, server)} {
		if se != nil {
			b := se.slot(sec)
			b.refused++
			b.refusals[i]++
		}
	}
}

// Sample records this second's gauges, and drops series idle for the
// whole window. The daemon calls it once a second.
func (s *Store) Sample(g Gauges) {
	if s == nil {
		return
	}
	sec := s.clock().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.global.slot(sec)
	b.gauged, b.inflight = true, clampU32(g.GlobalInflight)
	for id, kg := range g.Keys {
		if se := s.lookup(dimKey, id, kg.Name); se != nil {
			b := se.slot(sec)
			b.gauged = true
			// Folded keys share a slot: keep the peak.
			b.inflight = max(b.inflight, clampU32(kg.Inflight))
			b.atLimit = b.atLimit || kg.AtLimit
		}
	}
	var folded ServerGauge
	var other *bucket
	for _, name := range slices.Sorted(maps.Keys(g.Servers)) {
		sg := g.Servers[name]
		if se := s.lookup(dimServer, name, name); se != nil {
			b := se.slot(sec)
			if se.id == OtherID {
				other = b
				folded.Admitted += int(clampU32(sg.Admitted))
				folded.Queued += int(clampU32(sg.Queued))
				if sg.HasMetrics {
					folded.HasMetrics = true
					folded.Running += int(clampU32(sg.Running))
					folded.Waiting += int(clampU32(sg.Waiting))
				}
				continue
			}
			b.gauged = true
			b.admitted, b.queued = clampU32(sg.Admitted), clampU32(sg.Queued)
			// A minute a server existed counts toward its 15-minute
			// mean, tokens or not.
			se.minuteAt(sec)
			if sg.HasMetrics {
				b.metrics = true
				b.running, b.waiting = clampU32(sg.Running), clampU32(sg.Waiting)
				b.kv = float32(sg.KVPercent)
				b.hasKV = sg.HasKV || sg.KVPercent > 0
				se.addCounters(b, sg)
			}
		}
	}
	if other != nil {
		other.gauged, other.metrics = true, folded.HasMetrics
		other.admitted, other.queued = clampU32(folded.Admitted), clampU32(folded.Queued)
		other.running, other.waiting = clampU32(folded.Running), clampU32(folded.Waiting)
	}
	s.pruneLocked(sec)
}

// addCounters records what the engine's counters added since the last
// sample. The first sample only sets the baseline, and a counter that
// went back (the engine restarted) adds nothing that second.
func (se *series) addCounters(b *bucket, sg ServerGauge) {
	b.hasCache = sg.HasCache
	b.hasTok = b.hasTok || sg.HasTokens
	prev := se.prev
	if prev != nil && sg.ReadAt != 0 && sg.ReadAt == prev.readAt {
		return
	}
	cur := counters{sg.Preemptions, sg.PromptTokens, sg.GenerationTokens, sg.CacheHits, sg.CacheQueries, sg.ReadAt, b.sec}
	se.prev = &cur
	if prev == nil {
		return
	}
	span := cur.sec - prev.sec
	if cur.readAt != 0 && prev.readAt != 0 {
		span = (cur.readAt - prev.readAt + 500) / 1000
	}
	// Deltas add up: two samples can fall in one second.
	add := func(dst *uint32, v uint32) { *dst = clampU32(int(*dst) + int(v)) }
	delta := func(now, before float64) uint32 {
		if now < before {
			return 0
		}
		return clampU32(int(min(now-before, 1<<31)))
	}
	add(&b.preempted, delta(cur.preempt, prev.preempt))
	if sg.HasTokens {
		p, d := delta(cur.prompt, prev.prompt), delta(cur.gen, prev.gen)
		add(&b.prefill, p)
		add(&b.decode, d)
		b.tokSpan = uint16(min(int64(b.tokSpan)+max(span, 1), 1<<16-1))
		m := se.minuteAt(b.sec)
		m.engine = true
		m.prefill += int64(p)
		m.decode += int64(d)
	}
	if !sg.HasCache {
		return
	}
	if cur.queries > 0 || prev.queries > 0 {
		add(&b.cacheHit, delta(cur.hits, prev.hits))
		add(&b.cacheQuery, delta(cur.queries, prev.queries))
	} else {
		q := delta(cur.prompt, prev.prompt)
		add(&b.cacheQuery, q)
		add(&b.cacheHit, uint32(float64(q)*min(max(sg.CacheHitRate, 0), 1)))
	}
	b.cacheHit = min(b.cacheHit, b.cacheQuery)
}

func (s *Store) pruneLocked(now int64) {
	for _, m := range s.dims {
		for id, se := range m {
			if se.last <= now-int64(slots) {
				delete(m, id)
			}
		}
	}
}

func clampU32(n int) uint32 {
	if n < 0 {
		return 0
	}
	if n > 1<<31 {
		return 1 << 31
	}
	return uint32(n)
}
