// Package inflight tracks the requests a daemon is serving right now,
// so an operator can watch them (PLAN §43). It holds only what a
// request already carries — who is calling, what it is doing, how long
// it has been doing it — and forgets a request the moment it finishes,
// so its size is bounded by max_inflight_requests rather than by
// traffic. Beside it, a fixed ring keeps the outcome of the last
// RecentCap requests to finish, metadata only.
//
// Nothing here is on the request's critical path except a mutex per
// state change, and every method is safe on a nil handle: a daemon with
// no registry runs the same code without a nil check at each call site.
package inflight

import (
	"cmp"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Phase is what a request is doing at the moment it is observed. The
// set mirrors the pipeline's real stages, so a stuck request says where
// it is stuck rather than only that it is slow.
type Phase string

const (
	// PhaseReading is reading the client's request body.
	PhaseReading Phase = "reading"
	// PhaseRouting is resolving the model and backend, and being
	// admitted against the key's limits and token quota.
	PhaseRouting Phase = "routing"
	// PhaseQueued is waiting for a backend concurrency slot: the
	// backend is busy, and this request has not been sent yet.
	PhaseQueued Phase = "queued"
	// PhaseWaiting has sent the request upstream and is waiting for the
	// model to produce its first byte.
	PhaseWaiting Phase = "waiting"
	// PhaseStreaming is relaying a response as it arrives.
	PhaseStreaming Phase = "streaming"
	// PhaseSending is writing a buffered response back to the client.
	PhaseSending Phase = "sending"
)

// Record is one live request, as observed. It is the wire form: the
// daemon serves it and `mellomting top` renders it, so both sides read
// one definition.
type Record struct {
	RequestID string `json:"request_id"`
	KeyID     string `json:"key_id"`
	KeyName   string `json:"key_name"`
	Remote    string `json:"remote"`
	UserAgent string `json:"user_agent,omitempty"`
	Endpoint  string `json:"endpoint"`
	Model     string `json:"model,omitempty"`
	Backend   string `json:"backend,omitempty"`
	Phase     Phase  `json:"phase"`
	// AgeMillis is how long the request has been in the daemon.
	AgeMillis int64 `json:"age_ms"`
	// PhaseMillis is how long it has been in its current phase, so a
	// request queued 0.2s and waiting 2m reads differently from one
	// queued 2m.
	PhaseMillis int64 `json:"phase_ms"`
	// TTFBMillis is when its first response byte was relayed, measured
	// from the start; 0 until then.
	TTFBMillis int64 `json:"ttfb_ms,omitempty"`
	BytesIn    int64 `json:"bytes_in"`
	BytesOut   int64 `json:"bytes_out"`
	// Tokens is what the backend has reported so far. It stays 0 until
	// a response carries usage, which for a stream is its final chunk —
	// an unfinished request has no token count to show, and inventing
	// one would be worse than showing none.
	Tokens int64 `json:"tokens"`
}

// Finished is one request after it ended, as the access log's request
// line records it: who, where, the outcome and its size. It holds no
// content — no prompt, response, or header beyond the user agent.
type Finished struct {
	RequestID string `json:"request_id"`
	KeyID     string `json:"key_id"`
	KeyName   string `json:"key_name"`
	// Model is a model a route knows, else empty: a client's unknown
	// model string is not repeated here.
	Model string `json:"model,omitempty"`
	// Server is the inference server or connector attachment of the last
	// attempt, as the stats name it.
	Server     string `json:"server,omitempty"`
	Endpoint   string `json:"endpoint"`
	Status     int    `json:"status"`
	ErrorClass string `json:"error_class,omitempty"` // "ok" on success
	// DurationMillis runs from the request's start to its end;
	// TTFBMillis to its first response byte, 0 with none.
	DurationMillis int64 `json:"duration_ms"`
	TTFBMillis     int64 `json:"ttfb_ms,omitempty"`
	// Tokens are what accounting charged, split as the backend
	// reported.
	TokensIn  int64  `json:"tokens_in,omitempty"`
	TokensOut int64  `json:"tokens_out,omitempty"`
	BytesOut  int64  `json:"bytes_out,omitempty"`
	UserAgent string `json:"user_agent,omitempty"`
	// FinishedMillis is when it ended, in Unix milliseconds.
	FinishedMillis int64 `json:"finished_ms"`
}

// RecentCap bounds the finished requests kept. 64 fills top's request
// table a few times over, enough to see what just failed between two
// polls; at a few hundred bytes each (the user agent is cut to 200)
// the ring stays near 32 KB of memory and of every /stats reply.
const RecentCap = 64

// Registry holds the live requests, and the last RecentCap to finish.
type Registry struct {
	wake   atomic.Pointer[chan struct{}]
	mu     sync.Mutex
	live   map[*Request]struct{}
	recent [RecentCap]Finished
	next   int // where the next finished request goes
	count  int // filled slots, up to RecentCap
}

// Changes closes on the next live change. Readers share one wakeup until
// they take another snapshot; traffic never queues events for slow viewers.
func (r *Registry) Changes() <-chan struct{} {
	if r == nil {
		return nil
	}
	for {
		if ch := r.wake.Load(); ch != nil {
			return *ch
		}
		ch := make(chan struct{})
		if r.wake.CompareAndSwap(nil, &ch) {
			return ch
		}
	}
}

func (r *Registry) changed() {
	if ch := r.wake.Load(); ch != nil && r.wake.CompareAndSwap(ch, nil) {
		close(*ch)
	}
}

// New builds an empty registry.
func New() *Registry {
	return &Registry{live: make(map[*Request]struct{})}
}

// Request is one request's handle. Its immutable fields are set at
// Begin; the rest change as the request moves through the pipeline.
type Request struct {
	reg     *Registry
	started time.Time

	requestID, keyID, keyName   string
	remote, userAgent, endpoint string

	mu         sync.Mutex
	phase      Phase
	phaseSince time.Time
	firstByte  time.Duration
	model      string
	backend    string
	bytesIn    int64
	bytesOut   int64
	tokens     int64
	finished   *Finished
}

// Begin records a request that has just been admitted. The returned
// handle must be ended, which is what keeps the registry bounded.
func (r *Registry) Begin(requestID, keyID, keyName, remote, userAgent, endpoint string) *Request {
	if r == nil {
		return nil
	}
	req := &Request{
		reg:       r,
		started:   time.Now(),
		requestID: requestID,
		keyID:     keyID,
		keyName:   keyName,
		remote:    remote,
		userAgent: userAgent,
		endpoint:  endpoint,
		phase:     PhaseReading,
	}
	req.phaseSince = req.started
	r.mu.Lock()
	r.live[req] = struct{}{}
	r.mu.Unlock()
	r.changed()
	return req
}

// End forgets the request, and keeps its outcome among the recent ones
// when Finish recorded it.
func (q *Request) End() {
	if q == nil {
		return
	}
	q.mu.Lock()
	f := q.finished
	q.mu.Unlock()
	r := q.reg
	r.mu.Lock()
	delete(r.live, q)
	if f != nil {
		r.recent[r.next] = *f
		r.next = (r.next + 1) % RecentCap
		r.count = min(r.count+1, RecentCap)
	}
	r.mu.Unlock()
	r.changed()
}

// Finish records how the request ended, for End to keep. Request ID,
// key, endpoint and user agent are the handle's own.
func (q *Request) Finish(f Finished) {
	if q == nil {
		return
	}
	f.RequestID, f.KeyID, f.KeyName = q.requestID, q.keyID, q.keyName
	f.Endpoint, f.UserAgent = q.endpoint, q.userAgent
	q.mu.Lock()
	q.finished = &f
	q.mu.Unlock()
}

// Recent returns the last requests to finish, newest first.
func (r *Registry) Recent() []Finished {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Finished, 0, r.count)
	for i := 1; i <= r.count; i++ {
		out = append(out, r.recent[(r.next-i+RecentCap)%RecentCap])
	}
	return out
}

// Phase records what the request is doing now.
func (q *Request) Phase(p Phase) {
	if q == nil {
		return
	}
	q.mu.Lock()
	if q.phase != p {
		q.phase, q.phaseSince = p, time.Now()
	}
	q.mu.Unlock()
	q.reg.changed()
}

// Target records the model and backend once routing has chosen them.
func (q *Request) Target(model, backend string) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.model, q.backend = model, backend
	q.mu.Unlock()
	q.reg.changed()
}

// Read records how many request bytes were accepted.
func (q *Request) Read(n int) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.bytesIn = int64(n)
	q.mu.Unlock()
	q.reg.changed()
}

// Wrote adds response bytes as they are relayed.
func (q *Request) Wrote(n int) {
	if q == nil || n <= 0 {
		return
	}
	q.mu.Lock()
	q.bytesOut += int64(n)
	if q.firstByte == 0 {
		q.firstByte = max(time.Since(q.started), time.Millisecond)
	}
	q.mu.Unlock()
	q.reg.changed()
}

// TTFB reports when the first response byte was relayed, measured from
// the start; 0 until then.
func (q *Request) TTFB() time.Duration {
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.firstByte
}

// Tokens records the token count a backend has reported.
func (q *Request) Tokens(n int64) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.tokens = n
	q.mu.Unlock()
	q.reg.changed()
}

// Snapshot returns the live requests, oldest first — the order an
// operator wants, because the request that has been running longest is
// the one worth looking at.
func (r *Registry) Snapshot() []Record {
	if r == nil {
		return nil
	}
	now := time.Now()
	r.mu.Lock()
	out := make([]Record, 0, len(r.live))
	for req := range r.live {
		out = append(out, req.record(now))
	}
	r.mu.Unlock()
	slices.SortFunc(out, func(a, b Record) int {
		if c := cmp.Compare(b.AgeMillis, a.AgeMillis); c != 0 {
			return c
		}
		return cmp.Compare(a.RequestID, b.RequestID)
	})
	return out
}

func (q *Request) record(now time.Time) Record {
	q.mu.Lock()
	defer q.mu.Unlock()
	return Record{
		RequestID:   q.requestID,
		KeyID:       q.keyID,
		KeyName:     q.keyName,
		Remote:      q.remote,
		UserAgent:   q.userAgent,
		Endpoint:    q.endpoint,
		Model:       q.model,
		Backend:     q.backend,
		Phase:       q.phase,
		AgeMillis:   now.Sub(q.started).Milliseconds(),
		PhaseMillis: now.Sub(q.phaseSince).Milliseconds(),
		TTFBMillis:  q.firstByte.Milliseconds(),
		BytesIn:     q.bytesIn,
		BytesOut:    q.bytesOut,
		Tokens:      q.tokens,
	}
}
