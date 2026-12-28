package topview

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"mellomting/internal/inflight"
	"mellomting/internal/stats"
	"mellomting/internal/topview/term"
	"mellomting/internal/usagehist"
)

// The smallest terminal top lays out in; below it, it says so.
const (
	minW = 80
	minH = 24
)

var (
	borderSt = term.Style{FG: term.Ansi256(240)}
	titleSt  = term.Style{FG: term.Ansi256(75), Bold: true}
	headSt   = term.Style{FG: term.Ansi256(245), Bold: true}
	selSt    = term.Style{BG: term.Ansi256(237), Bold: true}
	tabSt    = term.Style{FG: term.Ansi256(252)}
	tabOnSt  = term.Style{FG: term.Ansi256(16), BG: term.Ansi256(75), Bold: true}
	bannerSt = term.Style{FG: term.Ansi256(231), BG: term.Ansi256(160), Bold: true}
)

// activityRate measures observed request progress per second. Glyph density
// carries the level even on terminals with colour disabled.
type activityRate float64

func (a activityRate) lamp(beat bool) (string, term.Style) {
	var glyph string
	var shade uint8
	switch {
	case a >= 20:
		glyph, shade = "•", 248
	case a >= 8:
		glyph, shade = "◦", 246
	default:
		glyph, shade = "·", 244
	}
	if beat {
		shade++
	}
	return glyph, term.Style{FG: term.Ansi256(shade), Dim: a < 8}
}

type frame struct {
	s    *term.Screen
	m    *Model
	ui   *UIState
	w, h int
}

// Frame draws one screen of the model as the UI state asks. It reads
// nothing but its arguments, so the same inputs give the same frame.
func Frame(m *Model, ui UIState, w, h int) *term.Screen {
	s := term.NewScreen(w, h)
	s.NoColor = ui.NoColor
	ui.Height, ui.Width = h, w
	m.redact = ui.Redact
	f := &frame{s: s, m: m, ui: &ui, w: w, h: h}
	if w < minW || h < minH {
		msg := fmt.Sprintf("terminal too small: %d×%d, top needs %d×%d", w, h, minW, minH)
		f.s.Text(max((w-term.Width(msg))/2, 0), h/2, term.Truncate(msg, w), warn)
		return s
	}
	if ui.Help > 0 {
		f.help()
		return s
	}
	top := f.header()
	if !m.have {
		// Nothing has been received: zero gauges and an all-clear
		// would read as a quiet, healthy daemon.
		f.box(0, top, f.w, f.h-top, ui.View.String()+" · no data yet")
		f.put(2, top+1, f.w-4, "waiting for the daemon's first reply", dim, false)
		f.hints()
		f.banner(top)
		return s
	}
	if ui.View == Overview {
		f.overview(top)
	} else {
		f.table(top)
	}
	f.banner(top)
	return s
}

// put draws text at (x, y) padded or cut to exactly w cells. Text from
// outside is sanitized and, when on, redacted on the way.
func (f *frame) put(x, y, w int, s string, st term.Style, right bool) {
	if w <= 0 {
		return
	}
	s = f.m.show(f.ui, s)
	if right {
		s = term.PadLeft(s, w)
	} else {
		s = term.Pad(s, w)
	}
	f.s.Text(x, y, s, st)
}

// box draws a panel with a title set into its top border.
func (f *frame) box(x, y, w, h int, title string) {
	f.s.Box(x, y, w, h, "", borderSt)
	if title != "" && w > 8 {
		f.s.Set(x+1, y, '┤', borderSt)
		t := term.Truncate(f.m.show(f.ui, title), w-6)
		n := f.s.Text(x+2, y, t, titleSt)
		f.s.Set(x+2+n, y, '├', borderSt)
	}
}

// header draws the top box: title, clock and view tabs in its border,
// the throughput graphs inside. It returns the first row below it.
// headerHeight is the header box's height on a terminal h lines tall:
// its graphs take two lines each when there is room.
func headerHeight(h int) int {
	if h >= 34 {
		return 7
	}
	return 5
}

func (f *frame) header() int {
	gh := 1
	if f.h >= 34 {
		gh = 2
	}
	hh := headerHeight(f.h)
	f.s.Box(0, 0, f.w, hh, "", borderSt)
	m := f.m

	// Title: name, clock, uptime and flags.
	x := 1
	seg := func(s string, st term.Style) {
		x += f.s.Text(x, 0, s, st)
	}
	seg("┤", borderSt)
	seg(" mellomting", titleSt)
	if m.pulse > 0 && !f.ui.Paused && m.err == "" {
		seg(m.pulse.lamp(m.lastPulse))
	} else {
		seg(" ", titleSt)
	}
	if m.have {
		seg(m.now().Format("15:04:05"), tabSt)
		if m.St.StartedMillis > 0 {
			seg(" up "+elapsed(m.now().Sub(time.UnixMilli(m.St.StartedMillis))), dim)
		}
	}
	seg(" ", tabSt)
	if f.ui.Simulated {
		seg("SIMULATED", term.Style{FG: term.Ansi256(16), BG: term.Ansi256(141), Bold: true})
		seg(" ", tabSt)
	}
	if f.ui.Redact {
		seg("REDACTED", term.Style{FG: term.Ansi256(16), BG: term.Ansi256(214), Bold: true})
		seg(" ", tabSt)
	}
	if f.ui.Paused {
		seg("PAUSED", term.Style{Reverse: true, Bold: true})
		seg(" ", tabSt)
	}
	if m.St.Stats.Truncated {
		seg("truncated", warn)
		seg(" ", tabSt)
	}
	seg("├", borderSt)

	// Tabs, right-aligned; a narrow terminal shows only the current one.
	var tabs []string
	for v := range numViews {
		tabs = append(tabs, fmt.Sprintf(" %d %s ", v+1, v))
	}
	full := 0
	for _, t := range tabs {
		full += term.Width(t)
	}
	if x+full+3 < f.w {
		tx := f.w - 2 - full
		f.s.Set(tx-1, 0, '┤', borderSt)
		for v, t := range tabs {
			st := tabSt
			if View(v) == f.ui.View {
				st = tabOnSt
			}
			tx += f.s.Text(tx, 0, t, st)
		}
		f.s.Set(tx, 0, '├', borderSt)
	} else {
		t := fmt.Sprintf(" %d %s ", f.ui.View+1, f.ui.View)
		tx := f.w - 2 - term.Width(t) - 6
		f.s.Text(tx, 0, "┤ "+pageKeys, borderSt)
		f.s.Text(tx+5, 0, t, tabOnSt)
		f.s.Set(tx+5+term.Width(t), 0, '├', borderSt)
	}

	g := &m.global
	pw := (f.w - 2) / 2
	// One graph width for all four, from the narrower half, so they share
	// a time axis: the same second sits in the same column of each, and
	// they scroll together.
	gw := graphWidth(min(pw, f.w-2-pw))
	reason, _ := m.refusalReason(g, window)
	compRate, offRate := m.rate(g, succeeded), m.rate(g, offered)
	// Failures are on the summary line below; the subtitle has room for
	// one figure.
	f.panel(1, 1, pw, gw, gh, "completed/s", rateNum(compRate), "offered "+rateNum(offRate)+"/s", m.spark(g, succeeded), 0, num)
	// Decode and prefill are the servers' own, as they happen; a server
	// whose engine counts no tokens adds what the edge counted as its
	// requests ended. Refusals are a count on the line below: as a graph
	// they were mostly an empty box.
	dec, pre := m.totalTokens()
	df, pf := figures(dec), figures(pre)
	// 15m is in a server's detail: the label column fits two figures.
	decSub := "1m " + wholeRate(df.m1) + " · peak " + wholeRate(df.peak)
	decLabel, preLabel := "decode tok/s", "prefill tok/s"
	if panelLabel(f.w-2-pw) < panelLabelW {
		decLabel, preLabel = "decode", "prefill"
	}
	f.panel(1+pw, 1, f.w-2-pw, gw, gh, decLabel, wholeRate(df.now), decSub, dec, term.Ansi256(141), num)
	f.panel(1, 1+gh, pw, gw, gh, "net", size(m.rate(g, bytesIn)+m.rate(g, bytesOut))+"/s", "in "+wholeRate(m.rate(g, bytesIn))+" · out "+wholeRate(m.rate(g, bytesOut)),
		m.spark(g, func(b *stats.BucketExport) float64 { return bytesIn(b) + bytesOut(b) }), term.Ansi256(75), sizeShort)
	preSub := "1m " + wholeRate(pf.m1)
	if hit, q := m.cacheTotals(); q > 0 {
		preSub = fmt.Sprintf("%.0f%% cached · ", 100*hit/q) + preSub
	}
	f.panel(1+pw, 1+gh, f.w-2-pw, gw, gh, preLabel, wholeRate(pf.now), preSub, pre, term.Ansi256(177), num)

	// The summary line names what the graphs cannot.
	var b strings.Builder
	if n := m.sumWindow(g, refused); n > 0 {
		fmt.Fprintf(&b, "refused %s/s · %s in 5m, mostly by %s · ", num(m.rate(g, refused)), num(n), limitName(reason))
	}
	fmt.Fprintf(&b, "in flight %d of %d · offered %s/s · completed %s/s · failed %s/s",
		m.St.Global.Inflight, m.St.Global.MaxInflight, num(offRate), num(compRate), num(m.rate(g, failed)))
	if m.have && !m.St.Global.Accounting.Enabled {
		b.WriteString(" · accounting off")
	}
	if m.have {
		f.put(2, 1+2*gh, f.w-4, b.String(), dim, false)
	}
	return hh
}

// Header panels: the label column, and the scale's field to the right
// of the graph. The field is fixed, so the graph's width, and with it
// the seconds a column covers, never moves with the data; a scale that
// grew a digit used to re-bin the whole graph.
const (
	panelLabelW = 24
	panelScaleW = 6 // "↑200k", "↑1.5MB"
)

func panelLabel(w int) int {
	if w < 56 {
		return 19
	}
	return panelLabelW
}

// graphWidth is the cells a header graph gets in a panel w wide.
func graphWidth(w int) int { return w - panelLabel(w) - 2 - panelScaleW }

// panel is one header graph: label and current value on the left, the
// last five minutes as braille gw cells wide, and its scale. color 0
// uses the load gradient by height.
func (f *frame) panel(x, y, w, gw, gh int, label, value, sub string, vals []float64, color term.Color, peakFmt func(float64) string) {
	lw := panelLabel(w)
	f.put(x+1, y, lw-2-term.Width(value), label, term.Style{Bold: true}, false)
	f.put(x+lw-1-term.Width(value), y, term.Width(value), value, term.Style{Bold: true, FG: term.Ansi256(231)}, true)
	if gh >= 2 {
		f.put(x+1, y+1, lw-2, sub, dim, false)
	}
	if gw < 4 {
		return
	}
	binned := bin(vals, f.m.seq, 2*gw)
	top := scaleTop(binned)
	lines := term.Braille(binned, gw, gh, top)
	for r, line := range lines {
		c := color
		if c == 0 {
			c = term.Gradient(0.15 + 0.6*float64(gh-r-1)/float64(max(gh, 1)))
		}
		// Right-aligned: a window that bins short of the width leaves
		// the left, the oldest end, empty.
		f.s.Text(x+lw, y+r, line, term.Style{FG: c})
	}
	if top > 0 {
		f.put(x+lw+gw+1, y, panelScaleW, "↑"+peakFmt(top), dim, false)
	}
}

// hints writes the keys into the bottom border, dropping the least
// needed ones on a narrow terminal; quitting is always shown.
func (f *frame) hints() {
	items := []string{"↑↓ select", "⏎ detail", "esc close", "←→ " + pageKeys + " view", "s sort", "/ filter", "r redact", "p pause", "? help", "q quit"}
	switch f.ui.View {
	case Overview:
		items = []string{"↑↓ select", "⏎ detail", "esc close", "←→ " + pageKeys + " view", "a attention", "r redact", "p pause", "? help", "q quit"}
	case Requests:
		items = slices.Insert(items, 4, "f in flight/finished")
	case Logs:
		items = slices.Insert(items, 4, "F follow", "v level", "= request")
		items = slices.DeleteFunc(items, func(s string) bool { return s == "s sort" })
	case Usage:
		items = slices.Insert(items, 4, "w names/days", "d keys/models/backends")
	}
	if f.ui.Filtering {
		items = []string{"filter: " + f.ui.Filter + "▏", "↑↓ select", "⏎ done", "esc clear", "^C quit"}
	}
	// Quitting and help are never dropped: help lists what was.
	keep := 1
	if len(items) >= 2 && items[len(items)-2] == "? help" {
		keep = 2
	}
	for len(items) > keep {
		s := strings.Join(items, "  ")
		if term.Width(s)+6 <= f.w {
			break
		}
		i := len(items) - keep - 1
		items = slices.Delete(items, i, i+1)
	}
	s := strings.Join(items, "  ")
	f.s.Set(1, f.h-1, '┤', borderSt)
	n := f.s.Text(2, f.h-1, " "+term.Truncate(f.m.show(f.ui, s), f.w-6)+" ", tabSt)
	f.s.Set(2+n, f.h-1, '├', borderSt)
}

// banner says the daemon is unreachable, over the header's bottom
// border, while the last data stays on screen.
func (f *frame) banner(top int) {
	var msg string
	switch {
	case f.m.err != "":
		// The data beneath stays as last received, so say how old it is.
		msg = " disconnected: " + f.m.err + " · retrying "
		if !f.m.lostAt.IsZero() && f.m.have {
			msg = fmt.Sprintf(" disconnected for %s: %s · showing %s · retrying ", elapsed(time.Since(f.m.lostAt)), f.m.err, f.m.now().Format("15:04:05"))
		}
	case !f.m.have:
		msg = " connecting… "
	default:
		return
	}
	msg = term.Truncate(msg, f.w-4)
	f.s.Text((f.w-term.Width(msg))/2, top-1, msg, bannerSt)
}

// overview is the dashboard: attention, the busiest items, and either
// the live requests or the selected item's detail.
func (f *frame) overview(top int) {
	m := f.m
	y := top
	rows := overviewRows(m, f.ui)
	sel := selIndex(rows, f.ui.Sel[Overview])
	id := f.ui.Sel[Overview]
	gone := f.ui.Detail && id != "" && !slices.ContainsFunc(rows, func(r row) bool { return r.id == id })
	if gone {
		sel = -1
	}
	total := len(attention(m))
	n := attnLimit(f.ui, total)
	title := "Attention"
	switch {
	case total > n:
		title = fmt.Sprintf("Attention · %d more · a shows more", total-n)
	case f.ui.AttnAll && total > attnLimit(&UIState{Height: f.ui.Height}, total):
		title = "Attention · a shows fewer"
	}
	f.box(0, y, f.w, n+2, title)
	for i := 0; i < n && i < len(rows) && rows[i].kind == "attn"; i++ {
		r := rows[i]
		st := term.Style{FG: r.st.FG, Bold: i == 0}
		if i == sel {
			f.s.Fill(1, y+1+i, f.w-2, 1, ' ', selSt)
			f.s.Text(1, y+1+i, "▶", term.Style{FG: term.Ansi256(75), BG: selSt.BG, Bold: true})
			st.BG = selSt.BG
		}
		f.s.Text(2, y+1+i, "●", term.Style{FG: r.st.FG, BG: st.BG})
		f.put(4, y+1+i, f.w-6, f.m.display(r), st, false)
	}
	y += n + 2
	lay := overviewPanels(m, f.ui)
	th := lay.budget + 3
	f.box(0, y, f.w, th, servingTitle(m, lay.groups, lay.more))
	var srows []row
	ssel := -1
	for i, r := range rows {
		if r.kind == "model" || r.kind == "replica" {
			if i == sel {
				ssel = len(srows)
			}
			srows = append(srows, r)
		}
	}
	f.grid(1, y+1, f.w-2, th-2, servingColumns(m.anyGPUs()), srows, ssel)
	y += th

	if gone {
		f.goneDetail(id, y)
	} else if f.ui.Detail && len(rows) > 0 {
		f.detail(f.target(rows[sel]), 0, y, f.w, f.h-y)
	} else {
		f.live(0, y, f.w, f.h-y)
	}
	f.hints()
}

// goneDetail keeps an open detail on its item once Overview has no row
// for it: a trouble that passed, or a backend folded into its model's
// line. What the row was about is still there to show, unless it was an
// Attention line that names no key or backend.
func (f *frame) goneDetail(id string, y int) {
	kind, rest, _ := strings.Cut(id, ":")
	r := row{id: id, kind: kind, name: rest}
	if kind == "attn" {
		if i := strings.LastIndexByte(rest, '#'); i >= 0 {
			rest = rest[:i]
		}
		r.ref = rest
		if r = f.target(r); r.kind == "attn" {
			f.box(0, y, f.w, f.h-y, "attention")
			f.put(2, y+1, f.w-4, "no longer listed; esc closes, ↑↓ picks another", dim, false)
			return
		}
	}
	if kind == "model" {
		r.shown = f.m.modelT(rest)
	}
	f.detail(r, 0, y, f.w, f.h-y)
}

// live is the dashboard's bottom box: requests by phase, then the
// oldest live requests.
func (f *frame) live(x, y, w, h int) {
	reqs := f.m.St.Requests
	f.box(x, y, w, h, fmt.Sprintf("Live · %d in flight", len(reqs)))
	counts := map[inflight.Phase]int{}
	for _, r := range reqs {
		counts[r.Phase]++
	}
	var b strings.Builder
	for i, p := range []inflight.Phase{inflight.PhaseReading, inflight.PhaseRouting, inflight.PhaseQueued, inflight.PhaseWaiting, inflight.PhaseStreaming, inflight.PhaseSending} {
		if i > 0 {
			b.WriteString(" · ")
		}
		fmt.Fprintf(&b, "%s %d", p, counts[p])
	}
	if len(reqs) > 0 {
		fmt.Fprintf(&b, " · oldest %s (%s)", elapsed(ms(reqs[0].AgeMillis)), f.m.nameT(reqs[0].KeyName))
	}
	f.put(x+2, y+1, w-4, b.String(), term.Style{}, false)
	// Keep the Requests page's column order, but let the live byte
	// counter outlast the timing and client details on a narrow screen.
	cols := []col{
		{title: "KEY", w: 16}, {title: "REMOTE", w: 18, drop: 2},
		{title: "MODEL", w: 15, flex: true}, {title: "BACKEND", w: 12, flex: true},
		{title: "PHASE", w: 11}, {title: "AGE", w: 7, right: true},
		{title: "TTFB", w: 6, right: true, drop: 4},
		{title: "BYTES OUT", w: 9, right: true, drop: 5}, {title: "USER AGENT", w: 13, flex: true, drop: 3},
	}
	rows := requestRows(f.m)
	for i := range rows {
		rows[i].cells = slices.Delete(rows[i].cells, 6, 7) // IN PHASE belongs on Requests.
	}
	f.grid(x+1, y+2, w-2, h-3, cols, rows, -1)
}

// table is a list view: the table, and the detail box when open.
func (f *frame) table(top int) {
	rows := viewRows(f.m, f.ui)
	sel := f.ui.selected(rows)
	// A detail stays on its item: when the item goes (a request
	// finishes), the box says so rather than showing another.
	id := f.ui.Sel[f.ui.View]
	gone := f.ui.Detail && id != "" && !(f.ui.View == Logs && f.ui.LogFollow) &&
		!slices.ContainsFunc(rows, func(r row) bool { return r.id == id })
	avail := f.h - top
	dh := 0
	if f.ui.Detail && (len(rows) > 0 || gone) {
		dh = min(max(avail/2, 8), 14)
		dh = min(dh, avail-6)
	}
	// A host row groups servers counted already.
	title := f.tableTitle(len(rows) - countKind(rows, "host"))
	if f.ui.View == Logs {
		title = f.logsTitle(rows, sel)
	}
	f.box(0, top, f.w, avail-dh, title)
	if f.ui.View == Logs && f.m.have && !f.m.logs.on {
		f.put(2, top+2, f.w-4, "this daemon sends no log records: it is older than this top", warn, false)
	} else if f.ui.View == Usage && f.m.usage == nil {
		why := f.m.usageErr
		if why == "" {
			why = "accounting history is not available"
		}
		f.put(2, top+2, f.w-4, why, warn, false)
	} else {
		cols := columns(f.ui.View)
		switch {
		case f.ui.View == Usage && f.ui.UsageDays:
			cols = dayColumns()
		case f.ui.View == Requests && f.ui.Finished:
			cols = finishedColumns()
		case f.ui.View == Logs:
			cols = logColumns()
		case f.ui.View == Usage:
			cols[0].title = usageHeads[f.ui.UsageDim]
		}
		shown := sel
		if gone {
			shown = -1
		}
		f.grid(1, top+1, f.w-2, avail-dh-2, cols, rows, shown)
	}
	// A request that finished while its detail was open: show how it
	// ended, from the daemon's list of the last to finish.
	if gone && f.ui.View == Requests && !f.ui.Finished && f.m.finished(id) != nil {
		f.detail(row{id: id, kind: "done"}, 0, f.h-dh, f.w, dh)
		f.hints()
		return
	}
	switch {
	case dh > 0 && gone:
		f.box(0, f.h-dh, f.w, dh, "")
		what := "no longer listed"
		if f.ui.View == Requests {
			what = "finished"
		}
		f.put(2, f.h-dh+1, f.w-4, fmt.Sprintf("%s %s; esc closes, ↑↓ picks another", f.m.scanT(id), what), dim, false)
	case dh > 0:
		f.detail(rows[sel], 0, f.h-dh, f.w, dh)
	}
	f.hints()
}

func (f *frame) tableTitle(n int) string {
	v := f.ui.View
	t := fmt.Sprintf("%s · %d", v, n)
	if v == Usage {
		t = fmt.Sprintf("Usage · %s", usageDims[f.ui.UsageDim])
		if f.ui.UsageDays {
			t = fmt.Sprintf("Usage · by day · last %d days · detail by %s", usagehist.Days, strings.TrimSuffix(usageDims[f.ui.UsageDim], "s"))
		}
		if f.m.usage != nil {
			from, to := f.m.usage.Covers()
			if !from.IsZero() {
				t += fmt.Sprintf(" · %s – %s", from.In(f.m.Loc).Format("Jan 2 15:04"), to.In(f.m.Loc).Format("Jan 2 15:04"))
			}
			if f.m.usage.Truncated() {
				t += " · older records not read"
			}
			if f.m.usageErr != "" {
				t += " · " + f.m.usageErr
			}
		}
	}
	if v == Requests && f.ui.Finished {
		t = fmt.Sprintf("Requests · last %d to finish, newest first", n)
	}
	if modes := sortModes[v]; len(modes) > 0 && !unsorted(f.ui) {
		t += " · sort " + modes[f.ui.Sort[v]%len(modes)]
	}
	if f.ui.Filter != "" || f.ui.Filtering {
		t += " · filter " + f.ui.Filter
	}
	return t
}

// layout fits columns into w cells: it drops columns in their drop
// order until the rest fit, and gives the flexible column what is left.
// ruleBefore reports whether column i of cs starts a new section,
// drawn as a rule in a gap two cells wider than the others.
func ruleBefore(cs []col, i int) bool {
	return i > 0 && cs[i-1].group != "" && cs[i].group != "" && cs[i-1].group != cs[i].group
}

// colsWidth is the width cs take: the selection marker, each column and
// its gap, and the rules' padding.
func colsWidth(cs []col) int {
	n := 2
	for i, c := range cs {
		n += c.w + 1
		if ruleBefore(cs, i) {
			n += 2
		}
	}
	return n
}

func layout(cols []col, w int) ([]col, []int) {
	keep := slices.Clone(cols)
	width := colsWidth
	for width(keep) > w {
		worst := -1
		for i, c := range keep {
			if c.drop > 0 && (worst < 0 || c.drop < keep[worst].drop) {
				worst = i
			}
		}
		if worst < 0 {
			break
		}
		keep = slices.Delete(keep, worst, worst+1)
	}
	ws := make([]int, len(keep))
	extra := w - width(keep)
	flex := 0
	for _, c := range keep {
		if c.flex {
			flex++
		}
	}
	// Spare width is shared by the flexible columns, so one long column
	// does not leave a neighbour's names cut short.
	for i, c := range keep {
		ws[i] = c.w
		if c.flex && extra > 0 {
			share := extra / flex
			ws[i] += share
			extra -= share
			flex--
		}
	}
	// Still too wide (no droppable columns left): shrink from the right.
	for over := -extra; over > 0; {
		for i := len(ws) - 1; i >= 0 && over > 0; i-- {
			if ws[i] > 4 {
				ws[i]--
				over--
			}
		}
	}
	return keep, ws
}

// grid draws a header and as many rows as fit, scrolled so the
// selected row (sel; -1 for none) is visible.
func (f *frame) grid(x, y, w, h int, cols []col, rows []row, sel int) {
	if h < 2 {
		return
	}
	idx := make(map[string]int, len(cols))
	for i, c := range cols {
		idx[c.title] = i
	}
	keep, ws := layoutFor(cols, w, contentWidths(f.m, f.ui, cols, rows))
	shareScale(f.m, keep, ws, idx, rows)
	// rules are the gaps that start a new group: " │ " for " ".
	rules := make([]bool, len(keep))
	for i := range keep {
		rules[i] = ruleBefore(keep, i)
	}
	cx := x + 2
	for i, c := range keep {
		if rules[i] {
			f.s.Set(cx, y, '│', ruleSt)
			cx += 2
		}
		f.put(cx, y, ws[i], c.title, headSt, c.right)
		cx += ws[i] + 1
	}
	vis := h - 1
	off := 0
	if sel >= vis {
		off = sel - vis + 1
	}
	for line := 0; line < vis && off+line < len(rows); line++ {
		i := off + line
		r := rows[i]
		ry := y + 1 + line
		st := term.Style{}
		if i == sel {
			f.s.Fill(x, ry, w, 1, ' ', selSt)
			f.s.Text(x, ry, "▶", term.Style{FG: term.Ansi256(75), BG: selSt.BG, Bold: true})
			st = selSt
		}
		// The spare cell beside the selection arrow keeps activity out of
		// the column layout, even on a narrow terminal.
		var rate activityRate
		switch r.kind {
		case "request":
			rate = f.m.activeRows[r.id]
		case "model":
			rate = f.m.activeModels[r.name]
		}
		if rate > 0 && !f.ui.Paused && f.m.err == "" {
			glyph, lamp := rate.lamp(f.m.lastPulse)
			lamp.BG = st.BG
			f.s.Text(x+1, ry, glyph, lamp)
		}
		cx := x + 2
		for k, c := range keep {
			if rules[k] {
				rs := ruleSt
				if i == sel {
					rs.BG = selSt.BG
				}
				f.s.Set(cx, ry, '│', rs)
				cx += 2
			}
			if j := idx[c.title]; j < len(r.cells) {
				f.cell(cx, ry, ws[k], r.cells[j], st, c.right)
			}
			cx += ws[k] + 1
		}
	}
	if len(rows) == 0 {
		msg := emptyText[f.ui.View]
		if msg == "" {
			msg = "nothing to show"
		}
		if f.ui.Filter != "" {
			msg = "nothing matches the filter"
		}
		f.put(x+2, y+1, w-4, msg, dim, false)
	}
}

// shareScale gives a graph column one scale for every row, so a row's
// sparkline reads against the others: scaled each to its own peak, a
// quiet row looked as busy as the busiest.
func shareScale(m *Model, keep []col, ws []int, idx map[string]int, rows []row) {
	for k, c := range keep {
		j := idx[c.title]
		var all []float64
		for _, r := range rows {
			if j < len(r.cells) && r.cells[j].graph != nil && r.cells[j].gtop == 0 {
				all = append(all, maxOf(bin(r.cells[j].graph, m.seq, ws[k])))
			}
		}
		if all == nil {
			continue
		}
		top := scaleTop(all)
		for _, r := range rows {
			if j < len(r.cells) && r.cells[j].graph != nil && r.cells[j].gtop == 0 {
				r.cells[j].gtop = top
			}
		}
	}
}

// cell draws one table cell: a graph, a meter with its text, or text.
func (f *frame) cell(x, y, w int, c cell, row term.Style, right bool) {
	if w <= 0 {
		return
	}
	base := c.st
	if row.BG != 0 {
		base.BG, base.Bold = row.BG, base.Bold || row.Bold
	}
	if c.graph != nil {
		line := term.Spark(bin(c.graph, f.m.seq, w), w, c.gtop)
		f.s.Text(x, y, line, term.Style{FG: c.color, BG: row.BG})
		return
	}
	if c.segs != nil {
		used := 0
		for _, s := range c.segs {
			if used >= w {
				break
			}
			st := s.st
			if row.BG != 0 {
				st.BG, st.Bold = row.BG, st.Bold || row.Bold
			}
			t := term.Truncate(f.m.show(f.ui, s.text), w-used)
			used += f.s.Text(x+used, y, t, st)
		}
		return
	}
	if c.hbar > 0 {
		f.s.Text(x, y, hbar(c.hbar, w), term.Style{FG: c.color, BG: row.BG})
		return
	}
	if c.meter >= 0 && w >= 8 {
		mw := min(5, w-term.Width(c.text)-1)
		if mw >= 2 {
			bar, color := term.Meter(c.meter, mw)
			filled := strings.Count(bar, "■")
			f.s.Text(x, y, strings.Repeat("■", filled), term.Style{FG: color, BG: row.BG})
			f.s.Text(x+filled, y, strings.Repeat("·", mw-filled), term.Style{FG: term.Ansi256(238), BG: row.BG})
			x, w = x+mw+1, w-mw-1
		}
	}
	text := c.text
	if c.words && term.Width(text) > w {
		text = cutWords(text, w)
	}
	f.put(x, y, w, text, base, right)
}

// cutWords cuts s to the words that fit w cells with an ellipsis, or
// leaves it to put's cut when even the first word does not fit.
func cutWords(s string, w int) string {
	fs := strings.Fields(s)
	for n := len(fs) - 1; n > 0; n-- {
		if t := strings.Join(fs[:n], " ") + "…"; term.Width(t) <= w {
			return t
		}
	}
	return s
}

// hbar is frac of w cells as a bar in eighths of a cell, at least one
// eighth for any part above zero.
func hbar(frac float64, w int) string {
	n := max(1, int(math.Round(min(frac, 1)*float64(8*w))))
	s := strings.Repeat("█", n/8)
	if r := n % 8; r > 0 {
		s += string([]rune(" ▏▎▍▌▋▊▉")[r])
	}
	return s
}

// emptyText says why a page has no rows.
var emptyText = [numViews]string{
	Keys:     "no client keys in the users file",
	Models:   "no models configured and none attached",
	Servers:  "no backends configured and no connectors attached",
	Requests: "no requests in flight",
	Logs:     "no log records yet",
	Usage:    "no accounting records in the last 7 days",
}

func countKind(rows []row, kind string) int {
	n := 0
	for _, r := range rows {
		if r.kind == kind {
			n++
		}
	}
	return n
}

// ruleSt draws the rules between a table's sections.
var ruleSt = term.Style{FG: term.Ansi256(238)}

// contentWidths is each column's longest cell and title, as drawn, for
// the columns that grow; 0 for the rest.
func contentWidths(m *Model, ui *UIState, cols []col, rows []row) []int {
	want := make([]int, len(cols))
	for j, c := range cols {
		if !c.grow {
			continue
		}
		want[j] = term.Width(c.title)
		for _, r := range rows {
			if j >= len(r.cells) {
				continue
			}
			n := term.Width(m.show(ui, r.cells[j].text))
			for _, s := range r.cells[j].segs {
				n += term.Width(m.show(ui, s.text))
			}
			want[j] = max(want[j], n)
		}
	}
	return want
}

// yieldToNames is the drop priority at or below which a column gives
// way to whole names in layoutFor: in Serving, PWR, the GPU model,
// PREFILL and HIT, each in a detail.
const yieldToNames = 4

// layoutFor is layout, or for a table with content-sized columns, a
// fit that spends the width where it shows most:
//  1. drop columns, least needed first, until the rest fit at their
//     least widths;
//  2. widen the first column toward its longest name, dropping columns
//     at or below yieldToNames for it: a name cut short is worse than
//     a figure left out;
//  3. take back dropped columns, most needed first, that now fit;
//  4. widen the other growing columns toward their longest cells;
//  5. give what is left to the last column.
//
// A narrow terminal gets the same steps, so it keeps the columns that
// matter at their least widths rather than every column cut.
func layoutFor(cols []col, w int, want []int) ([]col, []int) {
	if !slices.ContainsFunc(cols, func(c col) bool { return c.grow }) {
		return layout(cols, w)
	}
	in := make([]bool, len(cols))
	for i := range in {
		in[i] = true
	}
	wd := make([]int, len(cols))
	for i, c := range cols {
		wd[i] = c.w
	}
	kept := func() ([]col, []int) {
		var ks []col
		var ws []int
		for i, c := range cols {
			if in[i] {
				c.w = wd[i]
				ks = append(ks, c)
				ws = append(ws, wd[i])
			}
		}
		return ks, ws
	}
	used := func() int { ks, _ := kept(); return colsWidth(ks) }
	var dropped []int
	for used() > w {
		worst := -1
		for i, c := range cols {
			if in[i] && c.drop > 0 && (worst < 0 || c.drop < cols[worst].drop) {
				worst = i
			}
		}
		if worst < 0 {
			break
		}
		in[worst] = false
		dropped = append(dropped, worst)
	}
	widen := func(i int) {
		if spare := w - used(); spare > 0 && want[i] > wd[i] {
			wd[i] += min(spare, want[i]-wd[i])
		}
	}
	if cols[0].grow {
		// The least needed columns also yield to whole names.
		for used()+want[0]-wd[0] > w {
			worst := -1
			for i, c := range cols {
				if in[i] && c.drop > 0 && c.drop <= yieldToNames && (worst < 0 || c.drop < cols[worst].drop) {
					worst = i
				}
			}
			if worst < 0 {
				break
			}
			in[worst] = false
			dropped = append(dropped, worst)
		}
		widen(0)
	}
	for k := len(dropped) - 1; k >= 0; k-- {
		i := dropped[k]
		in[i] = true
		if used() > w {
			in[i] = false
		}
	}
	for i, c := range cols[1:] {
		if c.grow && in[i+1] {
			widen(i + 1)
		}
	}
	if spare := w - used(); spare > 0 {
		for i := len(cols) - 1; i >= 0; i-- {
			if in[i] {
				wd[i] += spare
				break
			}
		}
	}
	ks, ws := kept()
	// Still too wide (no droppable columns left): shrink from the right.
	for over := colsWidth(ks) - w; over > 0; {
		shrunk := false
		for i := len(ws) - 1; i >= 0 && over > 0; i-- {
			if ws[i] > 4 {
				ws[i]--
				over--
				shrunk = true
			}
		}
		if !shrunk {
			break
		}
	}
	return ks, ws
}
