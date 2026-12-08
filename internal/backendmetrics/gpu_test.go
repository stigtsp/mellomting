package backendmetrics

import (
	"math"
	"testing"
)

func TestParseNvidiaSMI(t *testing.T) {
	// A GB10, whose memory is the CPU's: no VRAM, fan or power limit.
	g, err := ParseNvidiaSMI("0, NVIDIA GB10, 58, 96, 0, [N/A], [N/A], 22.00, [N/A], [N/A], 2190, 3003, P0, 0x0000000000000000, [N/A], 580.95.05")
	if err != nil {
		t.Fatal(err)
	}
	if g.Index != 0 || g.Name != "NVIDIA GB10" || *g.TempC != 58 || *g.Util != 96 || *g.PowerW != 22 ||
		*g.ClockMHz != 2190 || *g.MaxClockMHz != 3003 || g.PState != "P0" || g.Throttle != 0 || g.Driver != "580.95.05" {
		t.Fatalf("%+v", g)
	}
	if g.MemUsed != nil || g.MemTotal != nil || g.PowerLimitW != nil || g.FanPercent != nil || g.ECCErrors != nil {
		t.Fatalf("N/A figures read as values: %+v", g)
	}
	g, err = ParseNvidiaSMI("3, NVIDIA H100 80GB HBM3, 71, 100, 64, 61440, 81559, 650.5, 700.00, [Not Supported], 1980, 1980, P0, 0x0000000000000004, 0, [N/A]")
	if err != nil {
		t.Fatal(err)
	}
	if g.Index != 3 || *g.MemUsed != 61440<<20 || *g.MemTotal != 81559<<20 || *g.PowerLimitW != 700 || g.Throttle != ThrottlePowerCap || *g.ECCErrors != 0 || g.Driver != "" {
		t.Fatalf("%+v", g)
	}
	for _, bad := range []string{"", "0, a, 1", "x, NVIDIA, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, P0, 0x0, 0, 1", "-1, a, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, P0, 0x0, 0, 1"} {
		if _, err := ParseNvidiaSMI(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if g, _ := ParseNvidiaSMI("0, a, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, Pwned, 0x0, 0, 1"); g.PState != "" {
		t.Errorf("pstate %q", g.PState)
	}
}

// A connector's GPU figures are bounded like the rest of its report.
func TestSanitizeGPUs(t *testing.T) {
	big, nan := 1e300, math.NaN()
	util := 400.0
	gs := make([]GPU, MaxGPUs+3)
	gs[0] = GPU{Index: -5, Name: "a\x1b[31mb", TempC: &nan, PowerW: &big, Util: &util, PState: "P99"}
	r := Reading{Engine: "vllm", GPUs: gs}
	if err := Sanitize(&r); err != nil {
		t.Fatal(err)
	}
	g := r.GPUs[0]
	if len(r.GPUs) != MaxGPUs || g.Index != 0 || *g.TempC != 0 || *g.PowerW != MaxValue || *g.Util != 100 || g.PState != "" || g.Name != clean("a\x1b[31mb") {
		t.Fatalf("%d %+v", len(r.GPUs), g)
	}
}
