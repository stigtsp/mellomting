package stats

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }
func newTestStore() (*Store, *clock) {
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	return New(c.now), c
}

func ok(key, model, server string) Sample {
	return Sample{KeyID: key, KeyName: key + "-name", Model: model, Server: server, Status: 200,
		BytesIn: 10, BytesOut: 20, TokensIn: 3, TokensOut: 4, TTFB: 50 * time.Millisecond, Duration: time.Second}
}

func find(e Export, dim, id string) *SeriesExport {
	for i := range e.Series {
		if e.Series[i].Dim == dim && e.Series[i].ID == id {
			return &e.Series[i]
		}
	}
	return nil
}

func TestRecordAndSince(t *testing.T) {
	s, c := newTestStore()
	s.Record(ok("k1", "m", "srv"))
	s.Record(ok("k1", "m", "srv"))
	c.add(time.Second)
	s.Record(ok("k1", "m", "srv"))
	c.add(time.Second)

	e := s.Since(0, 1<<20)
	if len(e.Global.Buckets) != 2 || e.Global.Buckets[0].OK != 2 || e.Global.Buckets[1].OK != 1 {
		t.Fatalf("global buckets %+v", e.Global.Buckets)
	}
	k := find(e, "key", "k1")
	if k == nil || k.Name != "k1-name" || len(k.Buckets) != 2 {
		t.Fatalf("key series %+v", k)
	}
	if b := e.Global.Buckets[0]; b.BytesIn != 20 || b.TokensOut != 8 || b.TTFBSumMs != 100 || b.TTFBN != 2 {
		t.Fatalf("sums %+v", b)
	}
	if find(e, "model", "m") == nil || find(e, "server", "srv") == nil {
		t.Fatal("model or server series missing")
	}
	later := s.Since(e.Global.Buckets[0].Seq, 1<<20)
	if len(later.Global.Buckets) != 1 || later.Global.Buckets[0].OK != 1 {
		t.Fatalf("since returned %+v", later.Global.Buckets)
	}
	if e.Seq != e.Global.Buckets[1].Seq {
		t.Fatalf("seq %d, newest bucket %d", e.Seq, e.Global.Buckets[1].Seq)
	}
}

func TestRefusalNotCompleted(t *testing.T) {
	s, c := newTestStore()
	s.Refuse(KeyConcurrency, "k1", "alice", "", "")
	c.add(time.Second)
	e := s.Since(0, 1<<20)
	k := find(e, "key", "k1")
	if k == nil || len(k.Buckets) != 1 {
		t.Fatalf("key series %+v", k)
	}
	b := k.Buckets[0]
	if b.Refused != 1 || b.OK != 0 || b.C4xx != 0 || b.C5xx != 0 {
		t.Fatalf("bucket %+v", b)
	}
	if k.Refusals["key_concurrency"] != 1 || e.Global.Refusals["key_concurrency"] != 1 {
		t.Fatalf("refusal totals key=%v global=%v", k.Refusals, e.Global.Refusals)
	}
	if e.Global.Buckets[0].Refused != 1 {
		t.Fatal("global bucket did not count the refusal")
	}
}

func TestTerminalClassification(t *testing.T) {
	for _, tc := range []struct {
		class   string
		status  int
		refusal Refusal
	}{
		{"queue_full", 503, BackendQueue},
		{"queue_timeout", 503, BackendQueue},
		{"token_quota", 429, Quota},
		{"overload", 503, Draining},
		{"body_budget", 503, BodyBudget},
	} {
		s, c := newTestStore()
		smp := ok("k", "m", "srv")
		smp.Status, smp.ErrorClass = tc.status, tc.class
		s.Record(smp)
		c.add(time.Second)
		e := s.Since(0, 1<<20)
		b := e.Global.Buckets[0]
		if b.Refused != 1 || b.C5xx != 0 || b.C4xx != 0 || e.Global.Refusals[string(tc.refusal)] != 1 {
			t.Errorf("%s: bucket %+v refusals %v", tc.class, b, e.Global.Refusals)
		}
		if len(e.Global.Errors) != 0 {
			t.Errorf("%s counted as an error: %v", tc.class, e.Global.Errors)
		}
	}

	s, c := newTestStore()
	smp := ok("k", "m", "srv")
	smp.Status, smp.ErrorClass = 502, "backend_connect"
	s.Record(smp)
	c.add(time.Second)
	e := s.Since(0, 1<<20)
	if b := e.Global.Buckets[0]; b.C5xx != 1 || b.Refused != 0 || e.Global.Errors["backend_connect"] != 1 {
		t.Fatalf("error: bucket %+v errors %v", b, e.Global.Errors)
	}
	if k := find(e, "key", "k"); k.Errors["backend_connect"] != 1 {
		t.Fatalf("key errors %v", k.Errors)
	}
}

func TestWindowRollsOff(t *testing.T) {
	s, c := newTestStore()
	s.Record(ok("k1", "m", "srv"))
	c.add(Window + time.Second)
	s.Record(ok("k2", "m", "srv"))
	c.add(time.Second)
	e := s.Since(0, 1<<20)
	if len(e.Global.Buckets) != 1 {
		t.Fatalf("old bucket kept: %+v", e.Global.Buckets)
	}
	if find(e, "key", "k1") != nil {
		t.Fatal("idle series kept past the window")
	}
}

func TestSeriesCapFoldsToOther(t *testing.T) {
	s, c := newTestStore()
	for i := range 70 {
		s.Record(ok(fmt.Sprintf("k%02d", i), "m", "srv"))
	}
	c.add(time.Second)
	e := s.Since(0, 1<<22)
	keys := 0
	var other *SeriesExport
	for i := range e.Series {
		if e.Series[i].Dim == "key" {
			keys++
			if e.Series[i].ID == OtherID {
				other = &e.Series[i]
			}
		}
	}
	if keys != MaxSeries+1 || other == nil || other.Buckets[0].OK != 70-MaxSeries {
		t.Fatalf("keys=%d other=%+v", keys, other)
	}
}

func TestGaugesSampled(t *testing.T) {
	s, c := newTestStore()
	s.Sample(Gauges{
		GlobalInflight: 5,
		Keys:           map[string]KeyGauge{"k1": {Name: "alice", Inflight: 8, AtLimit: true}},
		Servers:        map[string]ServerGauge{"gpu": {Admitted: 24, Queued: 2, HasMetrics: true, Running: 6, Waiting: 18, KVPercent: 94}},
	})
	c.add(time.Second)
	e := s.Since(0, 1<<20)
	if g := e.Global.Buckets[0]; g.Inflight != 5 {
		t.Fatalf("global gauge %+v", g)
	}
	if b := find(e, "key", "k1").Buckets[0]; b.Inflight != 8 || !b.AtLimit {
		t.Fatalf("key gauge %+v", b)
	}
	b := find(e, "server", "gpu").Buckets[0]
	if b.Admitted != 24 || b.Queued != 2 || b.Running != 6 || b.Waiting != 18 || b.KV != 94 || !b.Metrics {
		t.Fatalf("server gauge %+v", b)
	}
}

func TestSinceTruncates(t *testing.T) {
	s, c := newTestStore()
	for sec := range 60 {
		for i := range 3 * MaxSeries {
			smp := ok(fmt.Sprintf("k%03d", i%MaxSeries), fmt.Sprintf("m%03d", i%MaxSeries), fmt.Sprintf("s%03d", i%MaxSeries))
			if i%MaxSeries == 0 {
				s.Record(smp) // k000 is the busiest
			}
			s.Record(smp)
		}
		_ = sec
		c.add(time.Second)
	}
	e := s.Since(0, 96<<10)
	if !e.Truncated {
		t.Fatal("not truncated")
	}
	busy, quiet := find(e, "key", "k000"), find(e, "key", "k063")
	if busy == nil || len(busy.Buckets) == 0 {
		t.Fatal("busiest series lost its buckets")
	}
	if quiet == nil || quiet.Buckets != nil || quiet.Requests == 0 {
		t.Fatalf("quiet series %+v", quiet)
	}
	if len(e.Global.Buckets) != 60 {
		t.Fatal("global series truncated")
	}
}

func TestNilStore(t *testing.T) {
	var s *Store
	s.Record(ok("k", "m", "s"))
	s.Refuse(Auth, "", "", "", "")
	s.Sample(Gauges{})
	if e := s.Since(0, 1); e.Seq != 0 || len(e.Series) != 0 {
		t.Fatalf("nil store export %+v", e)
	}
}

func BenchmarkRecord(b *testing.B) {
	s, _ := newTestStore()
	smp := ok("k1", "m", "srv")
	s.Record(smp)
	b.ReportAllocs()
	for b.Loop() {
		s.Record(smp)
	}
}

// The second still being filled is not exported: a client that polls
// with since=seq would otherwise keep the partial count for good.
func TestSinceOmitsCurrentSecond(t *testing.T) {
	s, c := newTestStore()
	s.Record(ok("k1", "m", "srv"))
	first := s.Since(0, 1<<20)
	if len(first.Global.Buckets) != 0 || first.Seq != c.t.Unix()-1 {
		t.Fatalf("partial second exported: seq %d buckets %+v", first.Seq, first.Global.Buckets)
	}
	s.Record(ok("k1", "m", "srv"))
	c.add(time.Second)
	next := s.Since(first.Seq, 1<<20)
	if len(next.Global.Buckets) != 1 || next.Global.Buckets[0].OK != 2 {
		t.Fatalf("completed second %+v", next.Global.Buckets)
	}
}

// IDs and names are capped, so a caller that forgets to bound them
// cannot pin memory through the store.
func TestLookupCapsIDLength(t *testing.T) {
	s, _ := newTestStore()
	long := strings.Repeat("m", 100000)
	s.Record(Sample{Model: long, Status: 200})
	for _, se := range s.dims[dimModel] {
		if len(se.id) > MaxID || len(se.name) > MaxID {
			t.Fatalf("id %d bytes, name %d bytes", len(se.id), len(se.name))
		}
	}
}

// Sizing the reply marshals it, which is slow for a full export; it
// must not hold the lock that every request's Record takes.
func TestSinceSizesOutsideLock(t *testing.T) {
	s, c := newTestStore()
	s.Record(ok("k1", "m", "srv"))
	c.add(time.Second)
	held := false
	testHookTruncate = func() {
		if s.mu.TryLock() {
			s.mu.Unlock()
		} else {
			held = true
		}
	}
	t.Cleanup(func() { testHookTruncate = nil })
	s.Since(0, 1<<20)
	if held {
		t.Fatal("Since holds the store lock while sizing the reply")
	}
}

// TTFB lands on the duration histogram's edges; a request that never
// sent a byte is not in it.
func TestTTFBHistogram(t *testing.T) {
	s, c := newTestStore()
	for _, ms := range []int{50, 300, 300, 7000} {
		smp := ok("k1", "m", "srv")
		smp.TTFB = time.Duration(ms) * time.Millisecond
		s.Record(smp)
	}
	none := ok("k1", "m", "srv")
	none.TTFB = 0
	s.Record(none)
	c.add(time.Second)
	b := s.Since(0, 1<<20).Global.Buckets[0]
	if b.TTFBHist == nil || b.TTFBN != 4 {
		t.Fatalf("bucket %+v", b)
	}
	want := [histBuckets]uint32{0: 1, 2: 2, 6: 1}
	if *b.TTFBHist != want {
		t.Fatalf("ttfb hist %v, want %v", *b.TTFBHist, want)
	}
	c.add(time.Second)
	s.Record(none)
	c.add(time.Second)
	if b := s.Since(0, 1<<20).Global.Buckets[1]; b.TTFBHist != nil {
		t.Fatalf("a second without first bytes exported %v", *b.TTFBHist)
	}
}

// Retries count whatever the outcome, a refusal included.
func TestRetryCounters(t *testing.T) {
	s, c := newTestStore()
	r := ok("k1", "m", "srv")
	r.Retries, r.Fallbacks, r.Rescued = 2, 1, true
	s.Record(r)
	q := Sample{KeyID: "k1", Model: "m", Server: "srv", Status: 503, ErrorClass: "queue_timeout", Retries: 1}
	s.Record(q)
	s.Record(ok("k1", "m", "srv"))
	c.add(time.Second)
	e := s.Since(0, 1<<20)
	for _, se := range []*SeriesExport{&e.Global, find(e, "key", "k1"), find(e, "model", "m"), find(e, "server", "srv")} {
		b := se.Buckets[0]
		if b.Retries != 3 || b.Fallbacks != 1 || b.Rescued != 1 || b.Refused != 1 || b.OK != 2 {
			t.Fatalf("%s %s: %+v", se.Dim, se.ID, b)
		}
	}
}

// A stream that broke after its headers keeps the 200 the client got
// but is told apart from a success, and its class is counted.
func TestBrokenStreamCountsAsFailure(t *testing.T) {
	s, c := newTestStore()
	s.Record(ok("k1", "m", "srv"))
	good := ok("k1", "m", "srv")
	good.ErrorClass = "ok"
	s.Record(good)
	br := ok("k1", "m", "srv")
	br.ErrorClass = "backend_stream_error"
	s.Record(br)
	stop := ok("k1", "m", "srv")
	stop.ErrorClass = "client_canceled" // the user pressed stop
	s.Record(stop)
	c.add(time.Second)
	e := s.Since(0, 1<<20)
	if b := e.Global.Buckets[0]; b.OK != 4 || b.Broken != 1 || b.C5xx != 0 || b.Hist == nil {
		t.Fatalf("bucket %+v", b)
	}
	for _, se := range []*SeriesExport{&e.Global, find(e, "key", "k1"), find(e, "server", "srv")} {
		if se.Errors["backend_stream_error"] != 1 || len(se.Errors) != 1 || se.Requests != 4 {
			t.Fatalf("%s %s: requests %d errors %v", se.Dim, se.ID, se.Requests, se.Errors)
		}
	}
}

// A client's own errors are not the reason anything failed.
func TestClientErrorsAreNotFailureClasses(t *testing.T) {
	s, c := newTestStore()
	for _, x := range []struct {
		status int
		class  string
	}{{499, "client_canceled"}, {400, "backend_4xx"}, {404, "authz"}, {502, "backend_connect"}} {
		smp := ok("k1", "m", "srv")
		smp.Status, smp.ErrorClass = x.status, x.class
		s.Record(smp)
	}
	c.add(time.Second)
	e := s.Since(0, 1<<20)
	if got := e.Global.Errors; len(got) != 1 || got["backend_connect"] != 1 {
		t.Fatalf("failure classes %v, want backend_connect alone", got)
	}
	if b := e.Global.Buckets[0]; b.C4xx != 3 || b.C5xx != 1 {
		t.Fatalf("bucket %+v", b)
	}
}

func TestFoldedServerGauges(t *testing.T) {
	s, c := newTestStore()
	for i := range MaxSeries {
		s.Record(ok("k", "m", fmt.Sprint(i)))
	}
	g := Gauges{Servers: map[string]ServerGauge{
		"a": {Admitted: 2, Queued: 1, Running: 3, Waiting: 4, HasMetrics: true, KVPercent: 99},
		"b": {Admitted: 1, Queued: 5, Running: 2, Waiting: 1, HasMetrics: true},
	}}
	s.Sample(g)
	s.Sample(g)
	c.add(time.Second)
	other := find(s.Since(0, 1<<20), "server", OtherID)
	if other == nil || len(other.Buckets) != 1 {
		t.Fatalf("missing folded gauge: %+v", other)
	}
	b := other.Buckets[0]
	if b.Admitted != 3 || b.Queued != 6 || b.Running != 5 || b.Waiting != 5 || b.KV != 0 {
		t.Fatal(b)
	}
}

// A request lands on its replica, the model on the server, as well as on
// the model and the server; affinity's placements are counted on all
// three.
func TestReplicaSeriesAndAffinity(t *testing.T) {
	s, c := newTestStore()
	home := ok("k", "m", "gpu1")
	home.Affinity = "home"
	spill := ok("k", "m", "gpu2")
	spill.Affinity = "spill"
	s.Record(home)
	s.Record(home)
	s.Record(spill)
	s.Record(ok("k", "other", "gpu1"))
	c.add(time.Second)
	e := s.Since(0, 1<<20)
	r := find(e, "replica", "m\x00gpu1")
	if r == nil || r.Model != "m" || r.Server != "gpu1" || r.Requests != 2 || r.Buckets[0].Home != 2 {
		t.Fatalf("replica %+v", r)
	}
	if b := find(e, "replica", "m\x00gpu2").Buckets[0]; b.Spill != 1 || b.Home != 0 {
		t.Fatalf("spill replica %+v", b)
	}
	if b := find(e, "model", "m").Buckets[0]; b.Home != 2 || b.Spill != 1 {
		t.Fatalf("model %+v", b)
	}
	if b := find(e, "server", "gpu1").Buckets[0]; b.Home != 2 || b.OK != 3 {
		t.Fatalf("server %+v", b)
	}
	if find(e, "replica", "other\x00gpu1") == nil {
		t.Fatal("unplaced request has no replica series")
	}
}

// The engine's counters become per-second deltas: the first sample sets
// the baseline, a restart adds nothing, and a ratio-only engine's hit
// rate is weighted by the second's prompt tokens.
func TestEngineCounterDeltas(t *testing.T) {
	s, c := newTestStore()
	sample := func(sg ServerGauge) BucketExport {
		t.Helper()
		sg.HasMetrics = true
		s.Sample(Gauges{Servers: map[string]ServerGauge{"gpu": sg}})
		c.add(time.Second)
		e := s.Since(c.t.Unix()-2, 1<<20)
		return find(e, "server", "gpu").Buckets[0]
	}
	cache := func(pre, hits, queries float64) ServerGauge {
		return ServerGauge{HasKV: true, Preemptions: pre, HasCache: true, CacheHits: hits, CacheQueries: queries}
	}
	if b := sample(cache(5, 100, 200)); b.Preempted != 0 || b.CacheQry != 0 || !b.HasCache || !b.HasKV {
		t.Fatalf("baseline %+v", b)
	}
	if b := sample(cache(7, 160, 300)); b.Preempted != 2 || b.CacheHit != 60 || b.CacheQry != 100 {
		t.Fatalf("delta %+v", b)
	}
	if b := sample(cache(0, 10, 20)); b.Preempted != 0 || b.CacheHit != 0 || b.CacheQry != 0 {
		t.Fatalf("restart %+v", b)
	}
	if b := sample(cache(0, 20, 40)); b.CacheHit != 10 || b.CacheQry != 20 {
		t.Fatalf("after restart %+v", b)
	}

	s, c = newTestStore()
	rate := func(prompt float64) ServerGauge {
		return ServerGauge{PromptTokens: prompt, HasCache: true, CacheHitRate: 0.25}
	}
	sample(rate(1000))
	if b := sample(rate(1400)); b.CacheQry != 400 || b.CacheHit != 100 || b.HasKV {
		t.Fatalf("ratio engine %+v", b)
	}
}

// An engine's token counters become its prefill and decode each second,
// summed by minute with the edge's own count of output tokens; a
// streamed request is counted by its decode speed.
func TestTokensAndStreamSpeed(t *testing.T) {
	s, c := newTestStore()
	tok := func(prompt, gen float64) {
		s.Sample(Gauges{Servers: map[string]ServerGauge{"gpu": {HasMetrics: true, HasTokens: true, PromptTokens: prompt, GenerationTokens: gen}}})
		c.add(time.Second)
	}
	tok(1000, 500)
	tok(1600, 700)
	s.Record(Sample{Model: "m", Server: "gpu", Status: 200, TokensOut: 101, Stream: true, TTFB: time.Second, Duration: 3 * time.Second})
	s.Record(Sample{Model: "m", Server: "gpu", Status: 200, TokensOut: 101, TTFB: time.Second, Duration: 3 * time.Second})
	c.add(time.Second)
	e := s.Since(0, 1<<20)
	gpu := find(e, "server", "gpu")
	var prefill, decode uint32
	var streams int
	for _, b := range gpu.Buckets {
		prefill += b.Prefill
		decode += b.Decode
		if b.Speed != nil {
			for i, n := range b.Speed {
				streams += int(n)
				if n > 0 && speedEdges[i] != 50 {
					t.Fatalf("100 tokens in 2s counted at %v tok/s", speedEdges[i])
				}
			}
		}
		if b.Decode > 0 && !b.HasTokens {
			t.Fatal("tokens without HasTokens")
		}
	}
	if prefill != 600 || decode != 200 || streams != 1 {
		t.Fatalf("prefill %d decode %d streams %d", prefill, decode, streams)
	}
	if len(gpu.Minutes) == 0 {
		t.Fatal("no minutes")
	}
	var mp, md, mo int64
	for _, m := range gpu.Minutes {
		mp, md, mo = mp+m.Prefill, md+m.Decode, mo+m.Out
	}
	if mp != 600 || md != 200 || mo != 202 || !gpu.Minutes[len(gpu.Minutes)-1].Engine {
		t.Fatalf("minutes %+v", gpu.Minutes)
	}
	if find(e, "model", "m").Minutes != nil {
		t.Fatal("minutes on a model series")
	}
}

// A reading sampled again adds nothing; a new one covers the seconds
// since the last, however late it comes, and two in one second add up.
func TestTokenSpan(t *testing.T) {
	s, c := newTestStore()
	at := c.t.UnixMilli()
	read := func(ms int64, gen float64) {
		s.Sample(Gauges{Servers: map[string]ServerGauge{"gpu": {HasMetrics: true, HasTokens: true, GenerationTokens: gen, ReadAt: at + ms}}})
	}
	// The second just sampled, once complete.
	bucket := func() BucketExport {
		sec := c.t.Unix()
		c.add(time.Second)
		for _, b := range find(s.Since(0, 1<<20), "server", "gpu").Buckets {
			if b.Seq == sec {
				return b
			}
		}
		t.Fatal("no bucket")
		return BucketExport{}
	}
	read(0, 100)
	c.add(time.Second)
	read(0, 100)
	if b := bucket(); !b.HasTokens || b.Decode != 0 || b.TokSpan != 0 {
		t.Fatalf("repeated reading %+v", b)
	}
	read(5000, 600)
	read(10000, 700)
	if b := bucket(); b.Decode != 600 || b.TokSpan != 10 {
		t.Fatalf("two readings in a second %+v", b)
	}
	read(40000, 3700)
	if b := bucket(); b.Decode != 3000 || b.TokSpan != 30 {
		t.Fatalf("after a gap %+v", b)
	}
}
