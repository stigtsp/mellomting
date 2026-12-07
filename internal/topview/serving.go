package topview

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"mellomting/internal/stats"
	"mellomting/internal/topview/term"
)

// Serving is Overview's view of where load sits: each model, and under
// it the servers that serve it. A server has three places pressure
// builds: Mellomting's admission slots, the engine's own queue, and the
// engine's KV cache; a replica row shows all three, beside the state
// that keeps it out of rotation. Slots, engine and cache belong to the
// whole server, so a server serving several models repeats them under
// each (marked ∘); traffic and failures are its share of the model.

// Severities rank a model's server states: the most serious is the one
// its model line names.
const (
	sevOK = iota
	sevWarn
	sevBad
)

// replica is one server's share of one model.
type replica struct {
	s     server
	model string
	sev   int
	state cell
	kind  string // what state says: "cool", "agent", "fail", "load" or "ok"
}

type serving struct {
	model string
	reps  []replica
	rps   float64
}

func (r replica) hist(m *Model) *hist { return m.get("replica", r.model+"\x00"+r.s.name) }

func preempted(b *stats.BucketExport) float64 { return float64(b.Preempted) }
func cacheHit(b *stats.BucketExport) float64  { return float64(b.CacheHit) }
func cacheQry(b *stats.BucketExport) float64  { return float64(b.CacheQry) }
func homes(b *stats.BucketExport) float64     { return float64(b.Home) }
func spills(b *stats.BucketExport) float64    { return float64(b.Spill) }

// servingGroups lists the models being served by name, and each one's
// servers by name. The order never follows load or traffic: rows that
// swapped as rates moved were hard to follow, and colour, the state
// column and Attention already point at what is wrong. A model with no
// server left shows only while it has traffic.
func servingGroups(m *Model) []serving {
	byName := map[string]server{}
	for _, s := range servers(m) {
		byName[s.name] = s
	}
	where := serversOf(m)
	names := map[string]bool{}
	for model := range where {
		names[model] = true
	}
	for _, id := range m.ids("model") {
		names[id] = true
	}
	var out []serving
	for _, name := range slices.Sorted(maps.Keys(names)) {
		g := serving{model: name, rps: m.rate(m.get("model", name), attempted)}
		for _, sn := range slices.Sorted(slices.Values(where[name])) {
			s, ok := byName[sn]
			if !ok {
				continue
			}
			r := replica{s: s, model: name}
			r.state, r.sev, r.kind = replicaState(m, r)
			g.reps = append(g.reps, r)
		}
		if len(g.reps) == 0 && g.rps == 0 {
			continue
		}
		out = append(out, g)
	}
	return out
}

// replicaState is the one thing most worth knowing about a replica, its
// severity, and its kind: what keeps it from serving the model, then its
// failures, then where load builds up, else "ok". Always something, so a
// blank never has to be read as either fine or unknown.
func replicaState(m *Model, r replica) (cell, int, string) {
	now := m.now()
	sev := pressure(m, r.s)
	for _, h := range r.s.health {
		if d := time.UnixMilli(h.CooldownUntilMillis).Sub(now); h.Model == r.model && d > 0 {
			return styled("cool "+dur(d), bad), sevBad, "cool"
		}
	}
	if a := r.s.agent; a != nil && a.State != "" && a.State != "serving" {
		return styled(a.State, warn), max(sev, sevWarn), "agent"
	}
	if n := m.perMin(r.hist(m), failed); n > 0 {
		return styled(num(n)+" fail/m", bad), sevBad, "fail"
	}
	s := r.s
	switch {
	case m.perMin(m.get("server", s.name), preempted) > 0:
		return styled("preempting", bad), sev, "load"
	case s.queued > 0:
		return styled(fmt.Sprintf("%d queued", s.queued), warn), sev, "load"
	case s.metrics != nil && s.metrics.HasQueue && s.metrics.Waiting > 0:
		return styled(fmt.Sprintf("%.0f waiting", s.metrics.Waiting), warn), sev, "load"
	case s.max > 0 && s.admitted >= s.max:
		return styled("full", warn), sev, "load"
	}
	// Only in place of ok: a row never reads green while Attention has a
	// line about its GPUs, and their trouble outranks nothing above.
	if t, st := m.gpuTrouble(s.name); t != "" {
		word := "gpu held"
		if st == bad {
			word = "gpu ecc"
		}
		return styled(word, st), max(sev, sevWarn), "gpu"
	}
	return styled("ok", good), sev, "ok"
}

// pressure is a server's load as a severity: preempting is bad; a full
// admission, a queue at the edge or in the engine, or a nearly full KV
// cache is a warning.
func pressure(m *Model, s server) int {
	if m.perMin(m.get("server", s.name), preempted) > 0 {
		return sevBad
	}
	if s.queued > 0 || (s.max > 0 && s.admitted >= s.max) {
		return sevWarn
	}
	if r := s.metrics; r != nil && r.HasQueue && (r.Waiting > 0 || r.KVPercent >= kvWarn) {
		return sevWarn
	}
	return sevOK
}

// kvWarn is the KV cache use, in percent, that reads as nearly full.
const kvWarn = 90

func slotsCell(s server) cell {
	if s.max <= 0 {
		return txt(fmt.Sprint(s.admitted))
	}
	// A queue is STATE's to name.
	return cell{text: fmt.Sprintf("%d/%d", s.admitted, s.max), meter: float64(s.admitted) / float64(s.max)}
}

// engineCell names the server's engine. Its running and waiting counts
// were here; running repeats SLOTS, and waiting is STATE's to name.
func engineCell(s server) cell {
	if s.metrics == nil || s.metrics.Engine == "" {
		return styled("–", dim)
	}
	return txt(engineName(s.metrics.Engine))
}

// kvCell is the KV cache's use with its trend over the last minute, and
// ! when the engine preempted requests in it: the marks carry what the
// colour does, for a terminal without colour.
func kvCell(m *Model, s server) cell {
	r := s.metrics
	if r == nil || !r.HasQueue || (!r.HasKV && r.KVPercent == 0) {
		return styled("–", dim)
	}
	text := fmt.Sprintf("%.0f%%", r.KVPercent)
	h := m.get("server", s.name)
	kv := func(b *stats.BucketExport) float64 { return float64(b.KV) }
	if h != nil {
		now := h.mean(m.seq, 10, kv)
		before := h.mean(m.seq-50, 10, kv)
		switch {
		case before > 0 && now-before >= 5:
			text += "↑"
		case before > 0 && before-now >= 5:
			text += "↓"
		}
	}
	st := term.Style{}
	if r.KVPercent >= kvWarn {
		st = warn
	}
	if m.perMin(h, preempted) > 0 {
		text += "!"
		st = bad
	}
	return styled(text, st)
}

// hitCell is the part of prompt tokens the engine found in its prefix
// cache over the last minute.
func hitCell(m *Model, s server) cell {
	h := m.get("server", s.name)
	q := m.perMin(h, cacheQry)
	if q == 0 {
		return styled("–", dim)
	}
	return txt(fmt.Sprintf("%.0f%%", 100*m.perMin(h, cacheHit)/q))
}

// replicaName is a server as a replica row names it: ⇄ for an agent, ∘
// when its figures are shared with other models.
func (m *Model) replicaName(s server) string {
	name := m.serverT(s.name)
	if s.kind == "agent" {
		name += " ⇄"
	}
	if len(s.models) > 1 {
		name += " ∘"
	}
	return name
}

// servingColumns are the panel's columns: a model's line, then a line
// for each of its servers.
//
// GPU and PWR are there only when some server reports GPUs. Narrow, the
// engine's name goes before TTFB and the GPUs: it never changes and is
// in the detail.
//
// Rules section it: traffic, the server, its host's GPUs.
func servingColumns(gpu bool) []col {
	const tr, sv, hw = "traffic", "server", "gpu"
	cols := []col{{title: "MODEL / SERVER", w: 14, flex: true}, {title: "REQ/S", w: 5, right: true, group: tr},
		{title: "TTFB", w: 5, right: true, drop: 6, group: tr},
		{title: "DECODE", w: 6, right: true, drop: 9, group: tr}, {title: "PREFILL", w: 7, right: true, drop: 3, group: tr},
		{title: "SLOTS", w: 12, group: sv}, {title: "ENGINE", w: 9, drop: 5, group: sv}, {title: "KV", w: 5, group: sv},
		{title: "HIT", w: 4, right: true, drop: 4, group: sv}}
	if gpu {
		cols = append(cols, col{title: "GPU", w: 12, drop: 2, group: hw}, col{title: "BUSY TEMP", w: 10, drop: 7, group: hw},
			col{title: "PWR", w: 5, right: true, drop: 1, group: hw})
	}
	// STATE is the row's verdict, not a section: no rule before it.
	return append(cols, col{title: "STATE", w: 11, drop: 8})
}

// gpuCells puts a server's GPU cells (name, busy and temperature,
// power) before STATE, the last of cells, when the panel has them.
func (m *Model) gpuCells(cells []cell, name, gpu, pwr cell) []cell {
	if !m.anyGPUs() {
		return cells
	}
	last := len(cells) - 1
	return append(cells[:last:last], name, gpu, pwr, cells[last])
}

// fitNames sizes a tree's name column to its longest name and gives the
// rest of the width to STATE at the right edge, so the figures sit next
// to the names instead of across a gap. When the names do not fit, the
// name column stays flexible and takes what there is.
func fitNames(cols []col, rows []row, w int) []col {
	need := cols[0].w
	for _, r := range rows {
		n := term.Width(r.cells[0].text)
		for _, s := range r.cells[0].segs {
			n += term.Width(s.text)
		}
		need = max(need, n)
	}
	// Names come before the optional columns (drop 1 and 2: PWR and the
	// GPU model, both in the detail). The names' width is claimed when
	// it fits without those; layout then drops them, lowest first. The
	// columns stay in the list: the grid finds cells by their place.
	essential := slices.DeleteFunc(slices.Clone(cols), func(c col) bool { return c.drop > 0 && c.drop <= 2 })
	if colsWidth(essential)-cols[0].w+need > w {
		return cols
	}
	cols = slices.Clone(cols)
	cols[0].w, cols[0].flex = need, false
	cols[len(cols)-1].flex = true
	return cols
}

func (m *Model) ttfbCell(h *hist) cell {
	if p, ok := m.ttfbPercentile(h, 0.5); ok {
		return txt(dur(ms(p)))
	}
	return styled("–", dim)
}

// servingRows are the panel's rows within budget lines, and how many
// models did not fit. Every model that fits gets its line first; the
// lines left over open models into their servers, in order, so a short
// panel folds the first models rather than hiding the last.
func servingRows(m *Model, groups []serving, budget int) (rows []row, more int) {
	shown := min(len(groups), budget)
	spare := budget - shown
	for _, g := range groups[:shown] {
		if len(g.reps) > 1 && len(g.reps) <= spare {
			spare -= len(g.reps)
			rows = append(rows, m.treeRows(g)...)
		} else {
			rows = append(rows, m.modelLine(g))
		}
	}
	return rows, len(groups) - shown
}

// modelLine is a model on one line. With one server it is that server's
// line, "model → server". With several, folded for want of room, it is
// the servers' slots together and what is wrong and where; engine, KV
// and hit rate belong to one server, so they are left out rather than
// shown for one picked by load.
func (m *Model) modelLine(g serving) row {
	h := m.get("model", g.model)
	r := row{id: "model:" + g.model, name: g.model, shown: m.modelT(g.model), kind: "model"}
	name := styled(m.modelT(g.model), bold)
	switch len(g.reps) {
	case 0:
		r.cells = m.gpuCells([]cell{name, txt(rateNum(g.rps)), m.ttfbCell(h), txt(""), txt(""), txt(""), txt(""), txt(""), txt(""), styled("no server", bad)}, txt(""), txt(""), txt(""))
	case 1:
		rep := g.reps[0]
		line := cell{segs: []seg{{m.modelT(g.model), bold}, {" → ", dim}, {m.replicaName(rep.s), term.Style{}}}, meter: -1}
		dec, pre := m.modelTokCells(g.model)
		r.cells = m.gpuCells([]cell{line, txt(rateNum(g.rps)), m.ttfbCell(h), dec, pre, slotsCell(rep.s), engineCell(rep.s), kvCell(m, rep.s), hitCell(m, rep.s), rep.state},
			m.gpuNameCell(&rep.s), m.gpuCell(&rep.s), m.powerCell(&rep.s))
	default:
		line := cell{segs: []seg{{m.modelT(g.model), bold}, {fmt.Sprintf(" ×%d", len(g.reps)), dim}}, meter: -1}
		dec, pre := m.modelTokCells(g.model)
		r.cells = m.gpuCells([]cell{line, txt(rateNum(g.rps)), m.ttfbCell(h), dec, pre, g.slots(), txt(""), txt(""), txt(""), g.state(m)}, txt(""), txt(""), txt(""))
	}
	return r
}

// state sums what a folded model's servers report: failures a minute
// across them, then how many are cooling down, in another agent state,
// or under load; "ok" when none is. Which server it is shows when the
// model is opened.
func (g serving) state(m *Model) cell {
	var fails float64
	cooling, busy := 0, 0
	agents := map[string]int{}
	for _, r := range g.reps {
		fails += m.perMin(r.hist(m), failed)
		switch r.kind {
		case "cool":
			cooling++
		case "agent", "gpu":
			agents[r.state.text]++
		case "load":
			busy++
		}
	}
	var parts []string
	st := good
	worse := func(s term.Style) {
		if st != bad {
			st = s
		}
	}
	if fails > 0 {
		parts = append(parts, num(fails)+" fail/m")
		worse(bad)
	}
	if cooling > 0 {
		parts = append(parts, fmt.Sprintf("%d cooling", cooling))
		worse(bad)
	}
	for _, k := range slices.Sorted(maps.Keys(agents)) {
		parts = append(parts, fmt.Sprintf("%d %s", agents[k], k))
		worse(warn)
	}
	if busy > 0 {
		parts = append(parts, fmt.Sprintf("%d busy", busy))
		worse(warn)
	}
	if parts == nil {
		return styled("ok", good)
	}
	return styled(strings.Join(parts, " · "), st)
}

// treeRows are a model's line and a line for each of its replicas.
func (m *Model) treeRows(g serving) []row {
	h := m.get("model", g.model)
	out := []row{{id: "model:" + g.model, name: g.model, shown: m.modelT(g.model), kind: "model",
		cells: append([]cell{styled(m.modelT(g.model), bold), txt(rateNum(g.rps)), m.ttfbCell(h)}, append(cellPair(m.modelTokCells(g.model)), g.slots())...)}}
	for i, rep := range g.reps {
		// Indented one cell, so the branches hang under the model's name
		// rather than beside it.
		branch := " ├ "
		if i == len(g.reps)-1 {
			branch = " └ "
		}
		rh := rep.hist(m)
		name := cell{segs: []seg{{branch, dim}, {m.replicaName(rep.s), term.Style{}}}, meter: -1}
		out = append(out, row{id: "replica:" + g.model + "\x00" + rep.s.name, name: rep.s.name, shown: m.serverT(rep.s.name), kind: "replica",
			cells: m.gpuCells(append([]cell{name, txt(rateNum(m.rate(rh, attempted))), m.ttfbCell(rh)}, append(cellPair(m.serverTokCells(rep.s.name)),
				slotsCell(rep.s), engineCell(rep.s), kvCell(m, rep.s), hitCell(m, rep.s), rep.state)...), m.gpuNameCell(&rep.s), m.gpuCell(&rep.s), m.powerCell(&rep.s))})
	}
	return out
}

// slots are the model's replicas' slots together: the capacity it can
// be placed on. Engine, KV and hit rate are a server's, not a model's,
// so they stay on the replica lines.
func (g serving) slots() cell {
	var sum server
	for _, r := range g.reps {
		if r.s.max <= 0 {
			return cell{meter: -1}
		}
		sum.admitted += r.s.admitted
		sum.queued += r.s.queued
		sum.max += r.s.max
	}
	return slotsCell(sum)
}

// servingTitle counts what the panel covers, and what did not fit.
func servingTitle(m *Model, groups []serving, more int) string {
	srv := map[string]bool{}
	cooling := 0
	for _, g := range groups {
		for _, r := range g.reps {
			srv[r.s.name] = true
			if strings.HasPrefix(r.state.text, "cool ") {
				cooling++
			}
		}
	}
	t := fmt.Sprintf("Serving · %s · %s", plural(len(groups), "model"), plural(len(srv), "server"))
	if cooling > 0 {
		t += fmt.Sprintf(" · %d cooling", cooling)
	}
	if more > 0 {
		t += fmt.Sprintf(" · %d more in 3 Models", more)
	}
	return t
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// overviewBudget is how many lines Overview gives the Serving panel:
// what its models need, at least topN and at most 10, leaving the live
// requests below at least 8.
func overviewBudget(ui *UIState, attnLines, need int) int {
	used := headerHeight(ui.Height) + attnLines + 2 + 3
	room := ui.Height - used - 8
	return max(topN(ui.Height), min(need, 10, room))
}

// servingNeed is the lines every model's tree would take.
func servingNeed(groups []serving) int {
	n := 0
	for _, g := range groups {
		n++
		if len(g.reps) > 1 {
			n += len(g.reps)
		}
	}
	return n
}
