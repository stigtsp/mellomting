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

// A decaying mean holds a steady rate and moves in steps no larger than
// a second's share, where a sliding one drops by a burst's whole size
// when the burst leaves the window.
func TestDecaying(t *testing.T) {
	steady := make([]float64, window)
	for i := range steady {
		steady[i] = 1000
	}
	if d := decaying(steady, 60); d < 999 || d > 1001 {
		t.Fatalf("steady %v", d)
	}
	// Reads every 5 s, each delta held 5 s: the 10 s figure barely moves.
	reads := make([]float64, window)
	for i := range reads {
		if (i/5)%2 == 0 {
			reads[i] = 1500
		} else {
			reads[i] = 500
		}
	}
	prev := decaying(reads[:window-20], peakSpan)
	for n := window - 19; n <= window; n++ {
		d := decaying(reads[:n], peakSpan)
		if step := d - prev; step > 100 || step < -100 {
			t.Fatalf("10s figure moved %v in a second", step)
		}
		prev = d
	}
}
