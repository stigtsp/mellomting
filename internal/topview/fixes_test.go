package topview

import (
	"slices"
	"testing"
	"time"

	"mellomting/internal/adminapi"
	"mellomting/internal/stats"
)

// Equal counts keep one order, or the line changes with every frame.
func TestProblemLinesHoldStill(t *testing.T) {
	h := &hist{errors: map[string]int64{"backend_timeout": 3, "backend_connect": 3, "backend_status": 3, "backend_stream_error": 4}}
	for range 50 {
		if got := problemLines(h)[0][1].text; got != "backend_stream_error 4, backend_connect 3, backend_status 3, backend_timeout 3" {
			t.Fatal(got)
		}
	}
}

func TestHelpPagesShowEveryLine(t *testing.T) {
	for h := 3; h < len(helpText)+4; h++ {
		var shown []int
		for _, p := range helpPages(h) {
			if len(p) > h-2 {
				t.Fatalf("height %d: a page of %d lines", h, len(p))
			}
			shown = append(shown, p...)
		}
		for i, l := range helpText {
			if (l.key != "" || l.text != "") && !slices.Contains(shown, i) {
				t.Fatalf("height %d: %q is on no page", h, l.key)
			}
		}
	}
}

func TestAttentionNamesTheQuotaRunningOut(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for want, k := range map[string]adminapi.KeyInfo{
		"n at 95% of tokens_per_hour, resets 13:00": {TokensPerHour: 1000, HourUsed: 950, TokensPerDay: 9000, DayUsed: 950, HourResetsMillis: now.Add(time.Hour).UnixMilli()},
		"n at 100% of tokens_per_day, resets 00:00": {TokensPerHour: 1000, TokensPerDay: 9000, DayUsed: 9000, DayResetsMillis: now.Add(12 * time.Hour).UnixMilli()},
	} {
		k.ID, k.Name = "k", "n"
		m := NewModel(time.UTC)
		m.Apply(adminapi.Stats{NowMillis: now.UnixMilli(), Keys: []adminapi.KeyInfo{k}, Stats: stats.Export{Seq: now.Unix()}})
		if a := attention(m); len(a) != 1 || a[0].text != want {
			t.Errorf("attention %+v, want %q", a, want)
		}
	}
}
