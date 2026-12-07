package topview

import "testing"

// A rate keeps its width as it moves between whole and fractional
// values; a count stays whole.
func TestRateNum(t *testing.T) {
	for v, want := range map[float64]string{0: "0", 0.01: "<0.1", 0.1: "0.1", 1: "1.0", 9.96: "10", 42: "42", 1000: "1.0k", 1500: "1.5k", 2e6: "2.0M", 999.6: "1.0k", 999949: "999.9k"} {
		if got := rateNum(v); got != want {
			t.Errorf("rateNum(%v) = %q, want %q", v, got, want)
		}
	}
	if num(5) != "5" {
		t.Errorf("num(5) = %q", num(5))
	}
}

func TestWholeRate(t *testing.T) {
	for v, want := range map[float64]string{0: "0", 0.3: "<1", 4.6: "5", 42.4: "42", 999.6: "1.0k", 1500: "1.5k"} {
		if got := wholeRate(v); got != want {
			t.Errorf("wholeRate(%v) = %q, want %q", v, got, want)
		}
	}
}
