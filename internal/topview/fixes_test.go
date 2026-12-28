package topview

import (
	"slices"
	"testing"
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
