package stats

import (
	"cmp"
	"encoding/json"
	"slices"
)

// BucketExport is one second of one series. Zero fields are omitted, so
// a quiet second costs a few bytes.
//
// OK, C4xx and C5xx count requests by the status the client got, and
// partition every request that was not refused. Broken is the part of
// OK whose delivery failed after headers. The series' Errors are the
// classes of C5xx and Broken, the requests a reader calls failed: a 4xx
// is the client's, and its class would pass for the cause of a failure.
// A client that canceled its request (client_canceled) is neither
// broken nor an error. A request finished without error is OK - Broken,
// and one that failed after it was attempted is C5xx + Broken. TTFBHist
// counts the TTFBN first bytes on HistEdgesMs as Hist counts durations.
// Retries counts attempts after a request's first, Fallbacks those of
// them on a different backend than the attempt before, and Rescued the
// requests that succeeded only after a retry; all three are counted on
// the request's final server.
type BucketExport struct {
	Seq       int64                  `json:"seq"`
	OK        uint32                 `json:"ok,omitempty"`
	Broken    uint32                 `json:"broken,omitempty"`
	C4xx      uint32                 `json:"c4xx,omitempty"`
	C5xx      uint32                 `json:"c5xx,omitempty"`
	Refused   uint32                 `json:"refused,omitempty"`
	Retries   uint32                 `json:"retries,omitempty"`
	Fallbacks uint32                 `json:"fallbacks,omitempty"`
	Rescued   uint32                 `json:"rescued,omitempty"`
	BytesIn   int64                  `json:"bin,omitempty"`
	BytesOut  int64                  `json:"bout,omitempty"`
	TokensIn  int64                  `json:"tin,omitempty"`
	TokensOut int64                  `json:"tout,omitempty"`
	TokensEst int64                  `json:"tout_est,omitempty"` // of TokensOut, charged but not counted by anyone
	TTFBSumMs int64                  `json:"ttfb_ms_sum,omitempty"`
	TTFBN     uint32                 `json:"ttfb_n,omitempty"`
	DurSumMs  int64                  `json:"dur_ms_sum,omitempty"`
	Hist      *[histBuckets]uint32   `json:"hist,omitempty"`
	TTFBHist  *[histBuckets]uint32   `json:"ttfb_hist,omitempty"`
	Gauged    bool                   `json:"gauged,omitempty"`
	Inflight  uint32                 `json:"inflight,omitempty"`
	AtLimit   bool                   `json:"at_limit,omitempty"`
	Admitted  uint32                 `json:"admitted,omitempty"`
	Queued    uint32                 `json:"queued,omitempty"`
	Metrics   bool                   `json:"metrics,omitempty"`
	Running   uint32                 `json:"running,omitempty"`
	Waiting   uint32                 `json:"waiting,omitempty"`
	KV        float32                `json:"kv,omitempty"`
	HasKV     bool                   `json:"has_kv,omitempty"`
	Preempted uint32                 `json:"preempted,omitempty"`
	HasCache  bool                   `json:"has_cache,omitempty"`
	CacheHit  uint32                 `json:"cache_hit,omitempty"`
	CacheQry  uint32                 `json:"cache_query,omitempty"`
	HasTokens bool                   `json:"has_tokens,omitempty"`
	Prefill   uint32                 `json:"prefill,omitempty"`
	Decode    uint32                 `json:"decode,omitempty"`
	TokSpan   uint16                 `json:"tok_span,omitempty"`
	Speed     *[speedBuckets]uint16  `json:"speed,omitempty"`
	Home      uint32                 `json:"home,omitempty"`
	Spill     uint32                 `json:"spill,omitempty"`
	Refusals  *[len(refusals)]uint32 `json:"refusals,omitempty"`
}

// SeriesExport is one series: its buckets newer than the caller's seq,
// and totals over the whole window. Buckets is null when the reply was
// truncated and this series lost them; the totals remain. A replica
// series (dim "replica") names its Model and Server.
type SeriesExport struct {
	Dim      string           `json:"dim"`
	ID       string           `json:"id"`
	Name     string           `json:"name,omitempty"`
	Model    string           `json:"model,omitempty"`
	Server   string           `json:"server,omitempty"`
	Requests int64            `json:"requests"`
	Buckets  []BucketExport   `json:"buckets"`
	Errors   map[string]int64 `json:"errors,omitempty"`
	Refusals map[string]int64 `json:"refusals,omitempty"`
	// Minutes are a server's token totals for each of its last minutes,
	// the current one included, oldest first.
	Minutes []MinuteExport `json:"minutes,omitempty"`
}

// MinuteExport is a server's tokens in one minute: the engine's prefill
// and decode when Engine, and the output tokens the edge counted as
// requests ended.
type MinuteExport struct {
	Minute  int64 `json:"minute"`
	Prefill int64 `json:"prefill,omitempty"`
	Decode  int64 `json:"decode,omitempty"`
	Out     int64 `json:"out,omitempty"`
	Engine  bool  `json:"engine,omitempty"`
}

// Export is the store as `GET /stats` serves it. Seq is the newest
// complete second; a client passes it back as since to get only what
// is newer. The second still being filled is never exported, so no
// client keeps a partial count.
type Export struct {
	Seq          int64   `json:"seq"`
	BucketMillis int64   `json:"bucket_ms"`
	HistEdgesMs  []int64 `json:"hist_edges_ms"`
	// SpeedEdges are the per-stream decode speed histogram's bounds, in
	// tokens a second.
	SpeedEdges   []float64      `json:"speed_edges,omitempty"`
	RefusalOrder []Refusal      `json:"refusal_order"`
	Truncated    bool           `json:"truncated,omitempty"`
	Global       SeriesExport   `json:"global"`
	Series       []SeriesExport `json:"series"`
}

// Since exports buckets newer than seq. When the reply would pass
// maxBytes, the least busy series give up their buckets first; the
// global series never does.
func (s *Store) Since(seq int64, maxBytes int) Export {
	if s == nil {
		return Export{}
	}
	now := s.clock().Unix()
	s.mu.Lock()
	s.pruneLocked(now)
	e := Export{
		Seq:          now - 1,
		BucketMillis: 1000,
		HistEdgesMs:  histEdges[:],
		SpeedEdges:   speedEdges[:],
		RefusalOrder: refusals[:],
		Global:       s.global.export("global", seq, now, true),
	}
	for d, m := range s.dims {
		for _, se := range m {
			e.Series = append(e.Series, se.export(dimNames[d], seq, now, false))
		}
	}
	slices.SortFunc(e.Series, func(a, b SeriesExport) int {
		if c := cmp.Compare(a.Dim, b.Dim); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	// The export holds copies; sizing it marshals, which is too slow to
	// do while every request waits on the lock.
	s.mu.Unlock()
	e.truncate(maxBytes)
	return e
}

// testHookTruncate runs as truncate starts, for tests.
var testHookTruncate func()

func (e *Export) truncate(maxBytes int) {
	if testHookTruncate != nil {
		testHookTruncate()
	}
	size := func(v any) int {
		b, _ := json.Marshal(v)
		return len(b)
	}
	total := size(e)
	if total <= maxBytes {
		return
	}
	order := make([]int, len(e.Series))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return cmp.Compare(e.Series[a].Requests, e.Series[b].Requests)
	})
	for _, i := range order {
		if total <= maxBytes {
			break
		}
		if e.Series[i].Buckets == nil {
			continue
		}
		total -= size(e.Series[i].Buckets) - len("null")
		e.Series[i].Buckets = nil
		e.Truncated = true
	}
}

func live(sec, now int64) bool { return sec > now-int64(slots) && sec <= now }

func (se *series) export(dim string, seq, now int64, global bool) SeriesExport {
	out := SeriesExport{Dim: dim, ID: se.id, Name: se.name, Model: se.model, Server: se.server, Buckets: []BucketExport{}}
	if global {
		out.ID, out.Name = "", ""
	}
	var refs [len(refusals)]int64
	// Oldest first: the ring index of now+1 is the oldest slot.
	for k := 1; k <= slots; k++ {
		b := &se.ring[(now+int64(k))%int64(slots)]
		if !live(b.sec, now) {
			continue
		}
		out.Requests += int64(b.ok + b.c4xx + b.c5xx + b.refused)
		for i, n := range b.refusals {
			refs[i] += int64(n)
		}
		if b.sec <= seq || b.sec >= now {
			continue
		}
		be := BucketExport{
			Seq: b.sec, OK: b.ok, Broken: b.broken, C4xx: b.c4xx, C5xx: b.c5xx, Refused: b.refused,
			Retries: b.retries, Fallbacks: b.fallbacks, Rescued: b.rescued,
			BytesIn: b.bytesIn, BytesOut: b.bytesOut, TokensIn: b.tokIn, TokensOut: b.tokOut, TokensEst: b.tokEst,
			TTFBSumMs: b.ttfbSum, TTFBN: b.ttfbN, DurSumMs: b.durSum,
			Gauged: b.gauged, Inflight: b.inflight, AtLimit: b.atLimit,
			Admitted: b.admitted, Queued: b.queued, Metrics: b.metrics,
			Running: b.running, Waiting: b.waiting, KV: b.kv, HasKV: b.hasKV,
			Preempted: b.preempted, HasCache: b.hasCache, CacheHit: b.cacheHit, CacheQry: b.cacheQuery,
			Home: b.home, Spill: b.spill,
			HasTokens: b.hasTok, Prefill: b.prefill, Decode: b.decode, TokSpan: b.tokSpan,
		}
		if b.speed != ([speedBuckets]uint16{}) {
			sp := b.speed
			be.Speed = &sp
		}
		if b.ok+b.c4xx+b.c5xx > 0 {
			h := b.hist
			be.Hist = &h
		}
		if b.ttfbN > 0 {
			h := b.ttfbHist
			be.TTFBHist = &h
		}
		// Keys carry reasons per second too: top names the limit behind
		// a key's refusals in the last minute, not the last five.
		if (global || dim == dimNames[dimKey]) && b.refused > 0 {
			r := b.refusals
			be.Refusals = &r
		}
		out.Buckets = append(out.Buckets, be)
	}
	for i, n := range refs {
		if n > 0 {
			if out.Refusals == nil {
				out.Refusals = make(map[string]int64)
			}
			out.Refusals[string(refusals[i])] = n
		}
	}
	if dim == dimNames[dimServer] {
		nowMin := now / 60
		for k := int64(minuteSlots - 1); k >= 0; k-- {
			if m := se.minutes[(nowMin-k)%minuteSlots]; m.min == nowMin-k {
				out.Minutes = append(out.Minutes, MinuteExport{Minute: m.min, Prefill: m.prefill, Decode: m.decode, Out: m.out, Engine: m.engine})
			}
		}
	}
	for class, r := range se.errors {
		var n int64
		for i, sec := range r.secs {
			if live(sec, now) {
				n += int64(r.n[i])
			}
		}
		if n > 0 {
			if out.Errors == nil {
				out.Errors = make(map[string]int64)
			}
			out.Errors[class] = n
		}
	}
	return out
}
