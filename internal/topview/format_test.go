package topview

import (
	"slices"
	"strings"
	"testing"
)

func TestEngineName(t *testing.T) {
	for e, want := range map[string]string{
		"vllm": "vLLM", "sglang": "SGLang", "llamacpp": "llama.cpp",
		"ollama": "Ollama", "tensorfold": "TensorFold", "other": "other",
	} {
		if got := engineName(e); got != want {
			t.Errorf("engineName(%q) = %q, want %q", e, got, want)
		}
	}
}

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

func TestRequestBytes(t *testing.T) {
	for n, want := range map[int64]string{
		0: "0 B", 999: "999 B", 1000: "1 KB", 96800: "97 KB",
		999499: "999 KB", 999500: "1 MB", 1499999: "1 MB", 1500000: "2 MB",
	} {
		if got := requestBytes(n); got != want {
			t.Errorf("requestBytes(%d) = %q, want %q", n, got, want)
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

// layoutFor spends width where it shows most: whole names before the
// columns that yield to them, dropped columns back where they fit, and
// the least widths kept on a narrow terminal.
func TestLayoutFor(t *testing.T) {
	cols := []col{{title: "NAME", w: 6, grow: true}, {title: "A", w: 10}, {title: "B", w: 10, drop: 5},
		{title: "MINOR", w: 10, drop: 1}, {title: "STATE", w: 6, grow: true, drop: 6}}
	titles := func(ks []col) string {
		var s []string
		for _, c := range ks {
			s = append(s, c.title)
		}
		return strings.Join(s, " ")
	}
	want := []int{20, 0, 0, 0, 12}
	// Room for all at their least widths and the name whole: MINOR
	// yields to the name, then the rest goes to STATE.
	ks, ws := layoutFor(cols, 2+21+11+11+7+5, want)
	if titles(ks) != "NAME A B STATE" || ws[0] != 20 {
		t.Fatalf("%s %v", titles(ks), ws)
	}
	// Wide: everything, the name whole, the rest to the last column.
	ks, ws = layoutFor(cols, 120, want)
	if titles(ks) != "NAME A B MINOR STATE" || ws[0] != 20 || colsWidth(withWidths(ks, ws)) != 120 {
		t.Fatalf("%s %v", titles(ks), ws)
	}
	// Narrow: least needed dropped first, the rest at least widths.
	ks, ws = layoutFor(cols, 2+7+11+7, want)
	if titles(ks) != "NAME A STATE" || ws[0] != 6 {
		t.Fatalf("%s %v", titles(ks), ws)
	}
}

func withWidths(ks []col, ws []int) []col {
	out := slices.Clone(ks)
	for i := range out {
		out[i].w = ws[i]
	}
	return out
}
