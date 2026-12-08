package topview

import (
	"strings"
	"testing"

	"mellomting/internal/backendmetrics"
	"mellomting/internal/topview/term"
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

// The Overview's GPU figures: a fixed-width cell, held clocks marked for
// gpuHeldFor after the last sighting, hot with hysteresis, and trouble
// in STATE only where it would say ok.
func TestGPUOverview(t *testing.T) {
	m, _ := simModel(t)
	f := func(v float64) *float64 { return &v }
	set := func(temp float64, throttle uint64, at int64) {
		m.St.NowMillis = at
		m.St.Connectors[0].Metrics.GPUs = []backendmetrics.GPU{{Index: 0, Util: f(9), TempC: f(temp), PowerW: f(250), Throttle: throttle}}
		m.noteGPUs()
	}
	s := m.server("connector-lab-6")
	t0 := m.St.NowMillis
	m.gpu = nil // the simulation's own throttled GPU

	set(70, 0, t0)
	if c := m.gpuCell(s); c.text != "  9% 70°C " || c.st != (term.Style{}) {
		t.Fatalf("cell %q %+v", c.text, c.st)
	}
	if c := m.powerCell(s); c.text != "250W" {
		t.Fatalf("power %q", c.text)
	}
	set(83, 0, t0+1000)
	if c := m.gpuCell(s); c.st != warn {
		t.Fatal("83°C not amber")
	}
	set(81, 0, t0+2000)
	if c := m.gpuCell(s); c.st != warn {
		t.Fatal("hot dropped above gpuCool")
	}
	set(79, 0, t0+3000)
	if c := m.gpuCell(s); c.st != (term.Style{}) {
		t.Fatal("still hot below gpuCool")
	}

	set(79, backendmetrics.ThrottlePowerCap, t0+4000)
	if c := m.gpuCell(s); !strings.HasSuffix(c.text, "!") {
		t.Fatalf("held cell %q", c.text)
	}
	set(79, 0, t0+4000+gpuHeldFor.Milliseconds()-1000)
	if tr, _ := m.gpuTrouble(s.name); !strings.Contains(tr, "power cap") {
		t.Fatalf("hold dropped early: %q", tr)
	}
	// STATE says it only where it would otherwise say ok.
	rep := replica{s: *s, model: "chat-large"}
	if st, _, kind := replicaState(m, rep); kind == "ok" || (kind == "gpu" && st.text != "gpu held") {
		t.Fatalf("state %q %s", st.text, kind)
	}
	set(79, 0, t0+4000+gpuHeldFor.Milliseconds()+1000)
	if tr, _ := m.gpuTrouble(s.name); tr != "" {
		t.Fatalf("hold outlived gpuHeldFor: %q", tr)
	}
	m.St.Connectors[0].Metrics.GPUs[0].ECCErrors = f(3)
	m.noteGPUs()
	if tr, st := m.gpuTrouble(s.name); st != bad || !strings.Contains(tr, "3 uncorrected ECC") {
		t.Fatalf("ecc %q", tr)
	}
}

// Optional columns given up for whole names leave every other cell
// under its own heading.
func TestServingColumnsAlign(t *testing.T) {
	m, _ := simModel(t)
	for _, w := range []int{100, 120, 140} {
		var head, lab string
		for _, l := range strings.Split(Frame(m, NewUI(Options{}), w, 40).String(), "\n") {
			if strings.Contains(l, "BUSY TEMP") {
				head = l
			}
			if strings.Contains(l, "connector-lab-6 ⇄") {
				lab = l
			}
		}
		i := strings.Index(head, "BUSY TEMP")
		if i < 0 || lab == "" {
			continue // dropped at this width
		}
		col := len([]rune(head[:i]))
		cell := string([]rune(lab)[col : col+9])
		if !strings.Contains(cell, "87%") {
			t.Errorf("width %d: %q under BUSY TEMP\n%s\n%s", w, cell, head, lab)
		}
	}
}
