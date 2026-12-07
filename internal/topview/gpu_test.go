package topview

import (
	"strings"
	"testing"

	"mellomting/internal/backendmetrics"
)

func TestGPUSection(t *testing.T) {
	g, err := backendmetrics.ParseNvidiaSMI("0, NVIDIA GB10, 58, 96, 0, [N/A], [N/A], 22.00, [N/A], [N/A], 2190, 3003, P0, 0x4, [N/A], 580.95.05")
	if err != nil {
		t.Fatal(err)
	}
	sec := gpuSection(&backendmetrics.Reading{GPUs: []backendmetrics.GPU{g}})
	var b strings.Builder
	for _, l := range sec.lines {
		for _, s := range l {
			b.WriteString(s.text)
		}
		b.WriteString("\n")
	}
	out := b.String()
	if sec.title != "GPU · GB10 · driver 580.95.05" {
		t.Errorf("title %q", sec.title)
	}
	for _, want := range []string{"BUSY", "96%", "58°C", "22 W", "2190 of 3003", "P0 held", "GPU 0 clocks held down by power cap"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	// A GB10 shares the CPU's memory and has no fan: no empty columns.
	for _, absent := range []string{"VRAM", "FAN"} {
		if strings.Contains(out, absent) {
			t.Errorf("empty column %s:\n%s", absent, out)
		}
	}
	if s := gpuSection(&backendmetrics.Reading{}); s.lines != nil {
		t.Error("section without GPUs")
	}
}
