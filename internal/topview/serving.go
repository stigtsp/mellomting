package topview

import (
	"cmp"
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

// Severities order the panel: a model takes its worst replica's.
const (
	sevOK = iota
	sevWarn
	sevBad
)

// holdSeconds is how long a model keeps a severity after recovering,
// so rows do not swap places with every second's load.
const holdSeconds = 10

// replica is one server's share of one model.
type replica struct {
	s     server
	model string
	sev   int
	state cell
}

type serving struct {
	model string
	reps  []replica
	sev   int
	rps   float64
}

func (r replica) hist(m *Model) *hist { return m.get("replica", r.model+"\x00"+r.s.name) }

func preempted(b *stats.BucketExport) float64 { return float64(b.Preempted) }
func cacheHit(b *stats.BucketExport) float64  { return float64(b.CacheHit) }
func cacheQry(b *stats.BucketExport) float64  { return float64(b.CacheQry) }
func homes(b *stats.BucketExport) float64     { return float64(b.Home) }
func spills(b *stats.BucketExport) float64    { return float64(b.Spill) }

// servingGroups lists the models being served, worst first, then
// busiest. A model with no server left shows only while it has traffic.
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
			r.state, r.sev = replicaState(m, r)
			g.reps = append(g.reps, r)
			g.sev = max(g.sev, r.sev)
		}
		if len(g.reps) == 0 {
			if g.rps == 0 {
				continue
			}
			g.sev = sevBad
		}
		g.sev = m.holdSeverity(name, g.sev)
		out = append(out, g)
	}
	slices.SortStableFunc(out, func(a, b serving) int {
		return cmp.Or(cmp.Compare(b.sev, a.sev), cmp.Compare(b.rps, a.rps), cmp.Compare(a.model, b.model))
	})
	return out
}

type held struct {
	sev int
	seq int64
}

// holdSeverity is sev, or a higher one the model had in the last
// holdSeconds.
func (m *Model) holdSeverity(model string, sev int) int {
	if m.held == nil {
		m.held = map[string]held{}
	}
	h, ok := m.held[model]
	if !ok || sev >= h.sev || m.seq-h.seq >= holdSeconds {
		m.held[model] = held{sev, m.seq}
		return sev
	}
	return h.sev
}

// replicaState is what keeps a replica from serving the model, or its
// failures, and the severity of that and of its load.
func replicaState(m *Model, r replica) (cell, int) {
	now := m.now()
	sev := pressure(m, r.s)
	for _, h := range r.s.health {
		if d := time.UnixMilli(h.CooldownUntilMillis).Sub(now); h.Model == r.model && d > 0 {
			return styled("cool "+dur(d), bad), sevBad
		}
	}
	if a := r.s.agent; a != nil && a.State != "" && a.State != "serving" {
		return styled(a.State, warn), max(sev, sevWarn)
	}
	if n := m.perMin(r.hist(m), failed); n > 0 {
		return styled(num(n)+" fail/m", bad), sevBad
	}
	return txt(""), sev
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
	c := cell{text: fmt.Sprintf("%d/%d", s.admitted, s.max), meter: float64(s.admitted) / float64(s.max)}
	if s.queued > 0 {
		c.text += fmt.Sprintf(" +%dq", s.queued)
		c.st = warn
	}
	return c
}

func engineCell(s server) cell {
	r := s.metrics
	switch {
	case r == nil:
		return styled("–", dim)
	case !r.HasQueue:
		return txt(fmt.Sprintf("%d loaded", len(r.Loaded)))
	case r.Waiting > 0:
		return styled(fmt.Sprintf("%.0fr %.0fw", r.Running, r.Waiting), warn)
	}
	return txt(fmt.Sprintf("%.0fr %.0fw", r.Running, r.Waiting))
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

// worst is the replica that sets a collapsed model's line: the most
// severe, then the most loaded.
func (g serving) worst() replica {
	return slices.MaxFunc(g.reps, func(a, b replica) int {
		load := func(r replica) float64 {
			if r.s.max <= 0 {
				return 0
			}
			return float64(r.s.admitted+r.s.queued) / float64(r.s.max)
		}
		return cmp.Or(cmp.Compare(a.sev, b.sev), cmp.Compare(load(a), load(b)), cmp.Compare(b.s.name, a.s.name))
	})
}

// servingColumns are the panel's columns: a tree with a row per replica
// when wide, a line per model with its worst replica when narrow.
func servingColumns(tree bool) []col {
	if tree {
		return []col{{title: "MODEL / SERVER", w: 14, flex: true}, {title: "REQ/S", w: 5, right: true}, {title: "TTFB", w: 5, right: true, drop: 3},
			{title: "SLOTS", w: 12}, {title: "ENGINE", w: 8, drop: 4}, {title: "KV", w: 5}, {title: "HIT", w: 4, right: true, drop: 2},
			{title: "STATE", w: 11, drop: 1}}
	}
	return []col{{title: "MODEL", w: 11, flex: true}, {title: "WORST REPLICA", w: 14, flex: true}, {title: "SLOTS", w: 12}, {title: "ENGINE", w: 8, drop: 3},
		{title: "KV", w: 5}, {title: "HIT", w: 4, right: true, drop: 2}, {title: "STATE", w: 11, drop: 1}}
}

func (m *Model) ttfbCell(h *hist) cell {
	if p, ok := m.ttfbPercentile(h, 0.5); ok {
		return txt(dur(ms(p)))
	}
	return styled("–", dim)
}

// servingRows are the panel's rows within budget lines, and how many
// models did not fit. In a tree a model with several replicas that does
// not fit whole is collapsed to its worst replica's line.
func servingRows(m *Model, groups []serving, budget int, tree bool) (rows []row, more int) {
	for _, g := range groups {
		need := 1
		if tree && len(g.reps) > 1 {
			need = 1 + len(g.reps)
		}
		switch {
		case len(rows)+need <= budget && need > 1:
			rows = append(rows, m.treeRows(g)...)
		case len(rows) < budget:
			rows = append(rows, m.modelLine(g, tree))
		default:
			more++
		}
	}
	return rows, more
}

// modelLine is a model on one line: "model → server" for its only
// replica, its worst replica otherwise.
func (m *Model) modelLine(g serving, tree bool) row {
	h := m.get("model", g.model)
	r := row{id: "model:" + g.model, name: g.model, shown: m.modelT(g.model), kind: "model"}
	if len(g.reps) == 0 {
		gone := styled("no server", bad)
		if tree {
			r.cells = []cell{txt(m.modelT(g.model)), txt(num(g.rps)), m.ttfbCell(h), {}, {}, {}, {}, gone}
		} else {
			r.cells = []cell{txt(m.modelT(g.model)), styled("–", dim), {}, {}, {}, {}, gone}
		}
		return r
	}
	w := g.worst()
	name := m.replicaName(w.s)
	if len(g.reps) > 1 {
		name += fmt.Sprintf(" of %d", len(g.reps))
	}
	figures := []cell{slotsCell(w.s), engineCell(w.s), kvCell(m, w.s), hitCell(m, w.s), w.state}
	if tree {
		line := cell{segs: []seg{{m.modelT(g.model), bold}, {" → ", dim}, {name, term.Style{}}}, meter: -1}
		r.cells = append([]cell{line, txt(num(g.rps)), m.ttfbCell(h)}, figures...)
	} else {
		r.cells = append([]cell{txt(m.modelT(g.model)), txt(name)}, figures...)
	}
	return r
}

// treeRows are a model's line and a line for each of its replicas.
func (m *Model) treeRows(g serving) []row {
	h := m.get("model", g.model)
	out := []row{{id: "model:" + g.model, name: g.model, shown: m.modelT(g.model), kind: "model",
		cells: []cell{styled(m.modelT(g.model), bold), txt(num(g.rps)), m.ttfbCell(h)}}}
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
			cells: []cell{name, txt(num(m.rate(rh, attempted))), m.ttfbCell(rh),
				slotsCell(rep.s), engineCell(rep.s), kvCell(m, rep.s), hitCell(m, rep.s), rep.state}})
	}
	return out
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
func servingNeed(groups []serving, tree bool) int {
	n := 0
	for _, g := range groups {
		n++
		if tree && len(g.reps) > 1 {
			n += len(g.reps)
		}
	}
	return n
}

// treeWidth is the narrowest terminal that draws Serving as a tree, with
// the Keys box beside it.
const treeWidth = 100
