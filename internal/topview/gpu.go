package topview

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"mellomting/internal/backendmetrics"
	"mellomting/internal/topview/term"
)

// gpuHot is the core temperature drawn as a warning, °C: most data
// centre GPUs start slowing down between 85 and 90. gpuCool is where it
// stops, so a GPU at the threshold does not flicker.
const (
	gpuHot  = 83
	gpuCool = 80
)

// gpuHeldFor is how long a throttled GPU stays marked after it was last
// seen held: the driver's reasons flap from read to read.
const gpuHeldFor = 30 * time.Second

// gpuLatch is a server's GPUs as the Overview shows them, kept across
// polls for the hysteresis and the hold.
type gpuLatch struct {
	hot       bool
	heldUntil time.Time
	held      string // "GPU 5 clocks held down by power cap, 84°C"
	ecc       string // "GPU 2 has 3 uncorrected ECC errors since the driver loaded"
}

// serverGPUs are the GPUs of a server's host, and whether the host runs
// other servers too.
func (m *Model) serverGPUs(s *server) ([]backendmetrics.GPU, bool) {
	if h := m.hostOf(s); h != nil {
		return h.gpus, len(h.servers) > 1
	}
	if s.metrics != nil {
		return s.metrics.GPUs, false
	}
	return nil, false
}

// anyGPUs reports whether some server reports GPUs: the Serving panel
// has GPU columns only then.
func (m *Model) anyGPUs() bool {
	for i := range m.St.Connectors {
		if r := m.St.Connectors[i].Metrics; r != nil && len(r.GPUs) > 0 {
			return true
		}
	}
	return false
}

// noteGPUs updates each server's latch from the latest reply.
func (m *Model) noteGPUs() {
	now := m.now()
	seen := map[string]bool{}
	for _, s := range servers(m) {
		gs, _ := m.serverGPUs(&s)
		if len(gs) == 0 {
			continue
		}
		if m.gpu == nil {
			m.gpu = map[string]*gpuLatch{}
		}
		l := m.gpu[s.name]
		if l == nil {
			l = &gpuLatch{}
			m.gpu[s.name] = l
		}
		seen[s.name] = true
		hottest, ecc := 0.0, ""
		for _, g := range gs {
			if g.TempC != nil {
				hottest = max(hottest, *g.TempC)
			}
			if why := throttleWhy(g.Throttle); why != "" {
				l.heldUntil = now.Add(gpuHeldFor)
				l.held = fmt.Sprintf("GPU %d clocks held down by %s", g.Index, why)
				if g.TempC != nil {
					l.held += fmt.Sprintf(", %.0f°C", *g.TempC)
				}
			}
			if ecc == "" && g.ECCErrors != nil && *g.ECCErrors > 0 {
				ecc = fmt.Sprintf("GPU %d has %s uncorrected ECC errors since the driver loaded", g.Index, num(*g.ECCErrors))
			}
		}
		l.ecc = ecc
		switch {
		case hottest >= gpuHot:
			l.hot = true
		case hottest < gpuCool:
			l.hot = false
		}
	}
	for k := range m.gpu {
		if !seen[k] {
			delete(m.gpu, k)
		}
	}
}

// gpuTrouble is what a server's GPUs need said in STATE and Attention:
// uncorrected ECC errors, else clocks held down in the last
// gpuHeldFor; "" when neither.
func (m *Model) gpuTrouble(name string) (text string, st term.Style) {
	l := m.gpu[name]
	switch {
	case l == nil:
		return "", term.Style{}
	case l.ecc != "":
		return l.ecc, bad
	case m.now().Before(l.heldUntil):
		return l.held, warn
	}
	return "", term.Style{}
}

// gpuCell is a server's GPUs in Serving, 10 cells below 100°C: mean busy,
// the hottest's temperature, and ! for trouble or ∘ when the host's
// other servers share them.
func (m *Model) gpuCell(s *server) cell {
	gs, shared := m.serverGPUs(s)
	if len(gs) == 0 {
		return styled("–", dim)
	}
	var busy, hottest float64
	nBusy, nTemp := 0, 0
	for _, g := range gs {
		if g.Util != nil {
			busy += *g.Util
			nBusy++
		}
		if g.TempC != nil {
			hottest = max(hottest, *g.TempC)
			nTemp++
		}
	}
	b, t := "   –", "   –"
	if nBusy > 0 {
		b = fmt.Sprintf("%3.0f%%", busy/float64(nBusy))
	}
	if nTemp > 0 {
		t = fmt.Sprintf("%2.0f°C", hottest)
	}
	mark, st := " ", term.Style{}
	if shared {
		mark = "∘"
	}
	if l := m.gpu[s.name]; l != nil && l.hot {
		st = warn
	}
	if trouble, tst := m.gpuTrouble(s.name); trouble != "" {
		mark, st = "!", tst
	}
	return styled(b+" "+t+mark, st)
}

// powerCell is the power a server's host's GPUs draw together.
func (m *Model) powerCell(s *server) cell {
	gs, _ := m.serverGPUs(s)
	var w float64
	n := 0
	for _, g := range gs {
		if g.PowerW != nil {
			w += *g.PowerW
			n++
		}
	}
	switch {
	case n == 0:
		return styled("–", dim)
	case w < 1000:
		return txt(fmt.Sprintf("%.0fW", w))
	}
	return txt(fmt.Sprintf("%.1fkW", w/1000))
}

// gpuSection is a connector's host's GPUs as a table across the pane,
// the model and driver in its heading when every GPU shares them, then
// a line for each GPU held down or losing data to ECC.
func gpuSection(r *backendmetrics.Reading) section {
	if r == nil || len(r.GPUs) == 0 {
		return section{}
	}
	names, drivers := map[string]bool{}, map[string]bool{}
	for _, g := range r.GPUs {
		names[strings.TrimPrefix(g.Name, "NVIDIA ")] = true
		if g.Driver != "" {
			drivers[g.Driver] = true
		}
	}
	title := "GPU"
	if len(r.GPUs) > 1 {
		title = fmt.Sprintf("GPUS · %d", len(r.GPUs))
	}
	if len(names) == 1 {
		for n := range names {
			title += " · " + n
		}
	}
	if len(drivers) > 0 {
		title += " · driver " + strings.Join(slices.Sorted(maps.Keys(drivers)), ", ")
	}
	head := []seg{{"GPU", dim}}
	if len(names) > 1 {
		head = append(head, seg{"MODEL", dim})
	}
	head = append(head, seg{"BUSY", dim}, seg{"MEM BUSY", dim}, seg{"VRAM", dim}, seg{"TEMP", dim}, seg{"POWER", dim},
		seg{"CLOCK MHZ", dim}, seg{"FAN", dim}, seg{"STATE", dim})
	rows := [][]seg{head}
	var notes []line
	for _, g := range r.GPUs {
		row := []seg{{fmt.Sprint(g.Index), term.Style{}}}
		if len(names) > 1 {
			row = append(row, seg{strings.TrimPrefix(g.Name, "NVIDIA "), term.Style{}})
		}
		row = append(row, pctSeg(g.Util), pctSeg(g.MemUtil))
		vram := seg{"–", dim}
		if g.MemUsed != nil && g.MemTotal != nil && *g.MemTotal > 0 {
			vram = seg{fmt.Sprintf("%s of %s", size(*g.MemUsed), size(*g.MemTotal)), term.Style{}}
		}
		temp := seg{"–", dim}
		if g.TempC != nil {
			temp.text, temp.st = fmt.Sprintf("%.0f°C", *g.TempC), term.Style{}
			if *g.TempC >= gpuHot {
				temp.st = warn
			}
		}
		row = append(row, vram, temp, ofSeg(g.PowerW, g.PowerLimitW, " W"), ofSeg(g.ClockMHz, g.MaxClockMHz, ""), pctSeg(g.FanPercent))
		state := seg{g.PState, dim}
		if why := throttleWhy(g.Throttle); why != "" {
			state = seg{strings.TrimSpace(g.PState + " held"), warn}
			notes = append(notes, line{{fmt.Sprintf("GPU %d clocks held down by %s", g.Index, why), warn}})
		}
		row = append(row, state)
		rows = append(rows, row)
		if g.ECCErrors != nil && *g.ECCErrors > 0 {
			notes = append(notes, line{{fmt.Sprintf("GPU %d: %s uncorrected ECC errors since the driver loaded", g.Index, num(*g.ECCErrors)), bad}})
		}
	}
	return section{title: title, lines: append(tableLines(dropEmptyColumns(rows)), notes...), wide: true}
}

// dropEmptyColumns leaves out a column no row below the heading has a
// figure in: a GB10 has no VRAM of its own, many GPUs no fan.
func dropEmptyColumns(rows [][]seg) [][]seg {
	keep := make([]bool, len(rows[0]))
	for _, r := range rows[1:] {
		for i, c := range r {
			keep[i] = keep[i] || c.text != "–"
		}
	}
	out := make([][]seg, len(rows))
	for j, r := range rows {
		for i, c := range r {
			if keep[i] {
				out[j] = append(out[j], c)
			}
		}
	}
	return out
}

func pctSeg(v *float64) seg {
	if v == nil {
		return seg{"–", dim}
	}
	return seg{fmt.Sprintf("%.0f%%", *v), term.Style{}}
}

// ofSeg is "v of limit unit", or v alone without a limit.
func ofSeg(v, limit *float64, unit string) seg {
	switch {
	case v == nil:
		return seg{"–", dim}
	case limit == nil || *limit <= 0:
		return seg{fmt.Sprintf("%.0f%s", *v, unit), term.Style{}}
	}
	return seg{fmt.Sprintf("%.0f of %.0f%s", *v, *limit, unit), term.Style{}}
}

// throttleWhy names the reasons in a throttle bitmask worth attention.
func throttleWhy(t uint64) string {
	var why []string
	for _, r := range []struct {
		bit  uint64
		name string
	}{{backendmetrics.ThrottlePowerCap, "power cap"}, {backendmetrics.ThrottleSWThermal | backendmetrics.ThrottleHWThermal, "heat"},
		{backendmetrics.ThrottleHWSlowdown, "hardware slowdown"}, {backendmetrics.ThrottlePowerBrake, "power brake"}} {
		if t&r.bit != 0 {
			why = append(why, r.name)
		}
	}
	return strings.Join(why, ", ")
}

// gpuNameCell is a server's host's GPUs by count and model: "8× H100
// 80GB HBM3", "GB10", "2× RTX 4090+" when the host mixes models.
func (m *Model) gpuNameCell(s *server) cell {
	gs, _ := m.serverGPUs(s)
	if len(gs) == 0 {
		return styled("–", dim)
	}
	// Not shortened past the vendor: model names follow no rule worth
	// parsing. The column cuts it; the detail has it whole.
	name := strings.TrimPrefix(gs[0].Name, "NVIDIA ")
	for _, g := range gs[1:] {
		if g.Name != gs[0].Name {
			name += "+"
			break
		}
	}
	if len(gs) > 1 {
		name = fmt.Sprintf("%d× %s", len(gs), name)
	}
	c := styled(name, dim)
	c.words = true
	return c
}
