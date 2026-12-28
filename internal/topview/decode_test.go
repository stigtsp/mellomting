package topview

import (
	"testing"
	"time"

	"mellomting/internal/adminapi"
	"mellomting/internal/stats"
)

// The reservation charged for a cancelled stream is not decode speed on a
// server whose own token counters cannot be read.
func TestEstimatedTokensAreNotDecode(t *testing.T) {
	now := time.Unix(1e9, 0)
	st := stats.New(func() time.Time { return now })
	smp := stats.Sample{KeyID: "k", Model: "m", Server: "s", Status: 200, TokensOut: 1000}
	st.Record(smp)
	smp.TokensOut, smp.Estimated = 32768, true
	st.Record(smp)
	now = now.Add(time.Second)
	m := NewModel(time.UTC)
	m.Apply(adminapi.Stats{NowMillis: now.UnixMilli(), Stats: st.Since(0, 1<<20)})
	var got float64
	for _, v := range m.tokSeries(m.get("server", "s"), true) {
		got += v
	}
	if got != 1000 {
		t.Fatalf("%v tokens decoded, want 1000", got)
	}
}
