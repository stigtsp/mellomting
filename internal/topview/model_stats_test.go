package topview

import (
	"testing"
	"time"

	"mellomting/internal/adminapi"
	"mellomting/internal/stats"
)

// A broken stream is an attempt that failed, not a success; an old
// daemon's bucket, without Broken, reads as before.
func TestBucketFigures(t *testing.T) {
	b := &stats.BucketExport{OK: 5, Broken: 2, C4xx: 1, C5xx: 3, Refused: 4}
	if a, s, f, o := attempted(b), succeeded(b), failed(b), offered(b); a != 9 || s != 3 || f != 5 || o != 13 {
		t.Fatalf("attempted %v succeeded %v failed %v offered %v", a, s, f, o)
	}
	old := &stats.BucketExport{OK: 5, C5xx: 3}
	if s, f := succeeded(old), failed(old); s != 5 || f != 3 {
		t.Fatalf("old daemon: succeeded %v failed %v", s, f)
	}
	// Broken past OK cannot come from the daemon; it must not wrap.
	if s := succeeded(&stats.BucketExport{OK: 1, Broken: 3}); s != 0 {
		t.Fatalf("succeeded %v", s)
	}
}

func TestRetryFigures(t *testing.T) {
	b := &stats.BucketExport{Retries: 3, Fallbacks: 2, Rescued: 1}
	if retries(b) != 3 || fallbacks(b) != 2 || rescued(b) != 1 {
		t.Fatalf("%v %v %v", retries(b), fallbacks(b), rescued(b))
	}
}

// storeModel is a model fed by a real store whose clock the caller
// moves.
func storeModel(t *testing.T, record func(st *stats.Store)) *Model {
	t.Helper()
	now := time.Unix(1_800_000_000, 0)
	st := stats.New(func() time.Time { return now })
	record(st)
	now = now.Add(time.Second)
	m := NewModel(time.UTC)
	m.Apply(adminapi.Stats{NowMillis: now.UnixMilli(), StartedMillis: 1, Stats: st.Since(0, 1<<20)})
	return m
}

func TestTTFBPercentile(t *testing.T) {
	m := storeModel(t, func(st *stats.Store) {
		for i := range 100 {
			ttfb := 200 * time.Millisecond // (100, 250]
			if i >= 90 {
				ttfb = 4 * time.Second // (2500, 5000]
			}
			st.Record(stats.Sample{KeyID: "k", Model: "m", Server: "s", Status: 200, TTFB: ttfb, Duration: 20 * time.Second})
		}
	})
	if v, ok := m.ttfbPercentile(&m.global, 0.5); !ok || v <= 100 || v > 250 {
		t.Fatalf("p50 %d %v", v, ok)
	}
	if v, ok := m.ttfbPercentile(&m.global, 0.95); !ok || v <= 2500 || v > 5000 {
		t.Fatalf("p95 %d %v", v, ok)
	}
	// Durations are another histogram.
	if v, _ := m.percentile(&m.global, 0.5); v <= 10000 || v > 30000 {
		t.Fatalf("duration p50 %d", v)
	}
	none := storeModel(t, func(st *stats.Store) {
		st.Record(stats.Sample{KeyID: "k", Status: 502, ErrorClass: "backend_connect", Duration: time.Second})
	})
	if _, ok := none.ttfbPercentile(&none.global, 0.5); ok {
		t.Fatal("ttfb percentile without first bytes")
	}
}
