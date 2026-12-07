package term

import "testing"

// A meter shows any use and fills only when full: 1 of 16 is not idle,
// 15 of 16 is not out of room.
func TestMeterEnds(t *testing.T) {
	for _, c := range []struct {
		frac float64
		want string
	}{{0, "·····"}, {1.0 / 16, "■····"}, {0.5, "■■■··"}, {15.0 / 16, "■■■■·"}, {1, "■■■■■"}} {
		if got, _ := Meter(c.frac, 5); got != c.want {
			t.Errorf("Meter(%v) = %q, want %q", c.frac, got, c.want)
		}
	}
}
