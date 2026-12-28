package topview

import "testing"

// Equal counts keep one order, or the line changes with every frame.
func TestProblemLinesHoldStill(t *testing.T) {
	h := &hist{errors: map[string]int64{"backend_timeout": 3, "backend_connect": 3, "backend_status": 3, "backend_stream_error": 4}}
	for range 50 {
		if got := problemLines(h)[0][1].text; got != "backend_stream_error 4, backend_connect 3, backend_status 3, backend_timeout 3" {
			t.Fatal(got)
		}
	}
}
