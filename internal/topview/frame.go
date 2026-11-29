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
	ui.Height = h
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
	switch ui.View {
	case Overview:
		f.overview(top)
	default:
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
func (f *frame) header() int {
	gh := 1
	if f.h >= 34 {
		gh = 2
	}
	hh := 2 + 2*gh + 1
	f.s.Box(0, 0, f.w, hh, "", borderSt)
	m := f.m

	// Title: name, clock, uptime and flags.
	x := 1
	seg := func(s string, st term.Style) {
		x += f.s.Text(x, 0, s, st)
	}
	seg("┤", borderSt)
	seg(" mellomting ", titleSt)
	if m.have {
		seg(m.now().Format("15:04:05"), tabSt)
		if m.St.StartedMillis > 0 {
			seg(" up "+dur(m.now().Sub(time.UnixMilli(m.St.StartedMillis))), dim)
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
	for v := Overview; v < numViews; v++ {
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
	reason, _ := m.refusalReason(g, 10)
	compRate, offRate := m.rate(g, succeeded), m.rate(g, offered)
	full5 := func(fn func(b *stats.BucketExport) float64) []float64 { return g.values(m.seq, window, fn) }
	// Failures are on the summary line below; the subtitle has room for
	// one figure.
	f.panel(1, 1, pw, gh, "completed/s", num(compRate), "offered "+num(offRate)+"/s", full5(succeeded), 0, num)
	// Tokens are prompt and output together, as in every table; a
	// surge of long prompts loads a server as much as long answers do.
	f.panel(1+pw, 1, f.w-2-pw, gh, "tok/s", num(m.rate(g, tokAll)), "in "+num(m.rate(g, tokIn))+" · out "+num(m.rate(g, tokOut)), full5(tokAll), term.Ansi256(141), num)
	f.panel(1, 1+gh, pw, gh, "net", size(m.rate(g, bytesIn)+m.rate(g, bytesOut))+"/s", "in "+num(m.rate(g, bytesIn))+" · out "+num(m.rate(g, bytesOut)),
		full5(func(b *stats.BucketExport) float64 { return bytesIn(b) + bytesOut(b) }), term.Ansi256(75), size)
	refSub := "nothing refused"
	if reason != "" {
		refSub = "← " + limitName(reason)
	}
	f.panel(1+pw, 1+gh, f.w-2-pw, gh, "refused/s", num(m.rate(g, refused)), refSub, full5(refused), term.Ansi256(203), num)

	// The summary line names what the graphs cannot.
	var b strings.Builder
	if reason != "" {
		fmt.Fprintf(&b, "refused %s/s mostly by %s · ", num(m.rate(g, refused)), limitName(reason))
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

// panel is one header graph: label and current value on the left, the
// last five minutes as braille on the right. color 0 uses the load
// gradient by height.
func (f *frame) panel(x, y, w, gh int, label, value, sub string, vals []float64, color term.Color, peakFmt func(float64) string) {
	lw := 24
	if w < 56 {
		lw = 19
	}
	f.put(x+1, y, lw-2-term.Width(value), label, term.Style{Bold: true}, false)
	f.put(x+lw-1-term.Width(value), y, term.Width(value), value, term.Style{Bold: true, FG: term.Ansi256(231)}, true)
	if gh >= 2 {
		f.put(x+1, y+1, lw-2, sub, dim, false)
	}
	// The label is the scale, the top of the graph; it has its own
	// cells, since drawn over the graph it hid the newest seconds. The
	// scale is taken from the bins drawn, which depend on the width the
	// label leaves, so a label that comes out wider is fitted once more.
	scaleLabel := func(top float64) string {
		if top > 0 {
			return "↑" + peakFmt(top)
		}
		return ""
	}
	width := func(l string) int {
		if l == "" {
			return w - lw - 1
		}
		return w - lw - 2 - term.Width(l)
	}
	p := scaleLabel(niceCeil(maxOf(vals)))
	gw := width(p)
	if gw < 4 {
		return
	}
	binned := bin(vals, f.m.seq, 2*gw)
	top := niceCeil(maxOf(binned))
	if l := scaleLabel(top); term.Width(l) > term.Width(p) {
		gw = width(l)
		if gw < 4 {
			return
		}
		binned = bin(vals, f.m.seq, 2*gw)
		top = niceCeil(maxOf(binned))
	}
	p = scaleLabel(top)
	lines := term.Braille(binned, gw, gh, top)
	for r, line := range lines {
		c := color
		if c == 0 {
			c = term.Gradient(0.15 + 0.6*float64(gh-r-1)/float64(max(gh, 1)))
		}
		f.s.Text(x+lw, y+r, line, term.Style{FG: c})
	}
	if p != "" {
		f.s.Text(x+lw+gw+1, y, p, dim)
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
		items = slices.Insert(items, 4, "w names/days", "d keys/models/servers")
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
		items = append(items[:i], items[i+1:]...)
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
			msg = fmt.Sprintf(" disconnected for %s: %s · showing %s · retrying ", dur(time.Since(f.m.lostAt)), f.m.err, f.m.now().Format("15:04:05"))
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
	top3 := topN(f.h)
	th := top3 + 3
	bw := f.w / 3
	groups := []struct {
		title, kind string
		x, w        int
		cols        []col
	}{
		{"Keys", "key", 0, bw, []col{{title: "KEY", w: 10, flex: true}, {title: "INFLIGHT", w: 10}, {title: "REFUSED/MIN", w: 11, right: true, drop: 2}, {title: "REQ/S", w: 6, right: true, drop: 1}}},
		{"Servers", "server", bw, bw, []col{{title: "SERVER", w: 10, flex: true}, {title: "SLOTS", w: 11}, {title: "ENGINE", w: 9, right: true, drop: 1}}},
		{"Models", "model", 2 * bw, f.w - 2*bw, []col{{title: "MODEL", w: 10, flex: true}, {title: "REQ/S", w: 6, right: true}, {title: "TOK/S", w: 6, right: true, drop: 2}, {title: "LAST 5M", w: 8, drop: 1}}},
	}
	for _, g := range groups {
		f.box(g.x, y, g.w, th, g.title)
		var grows []row
		gsel := -1
		for i, r := range rows {
			if r.kind != g.kind {
				continue
			}
			if i == sel {
				gsel = len(grows)
			}
			r.cells = overviewCells(m, g.kind, r)
			grows = append(grows, r)
		}
		f.grid(g.x+1, y+1, g.w-2, th-2, g.cols, grows, gsel)
	}
	y += th

	if f.ui.Detail && len(rows) > 0 {
		f.detail(f.target(rows[sel]), 0, y, f.w, f.h-y)
	} else {
		f.live(0, y, f.w, f.h-y)
	}
	f.hints()
}

// overviewCells picks a dashboard row's four cells from its view row.
func overviewCells(m *Model, kind string, r row) []cell {
	switch kind {
	case "key":
		ref := styled("0", dim)
		if r.sortv[0] > 0 {
			ref = styled(num(r.sortv[0]), bad)
		}
		return []cell{r.cells[0], r.cells[1], ref, r.cells[2]}
	case "server":
		s := m.server(strings.TrimPrefix(r.id, "server:"))
		eng := styled("–", dim)
		if s != nil && s.metrics != nil {
			if s.metrics.HasQueue {
				st := term.Style{}
				if s.metrics.Waiting > 0 {
					st = warn
				}
				eng = styled(fmt.Sprintf("%.0fr %.0fw", s.metrics.Running, s.metrics.Waiting), st)
			} else {
				eng = txt(fmt.Sprintf("%d loaded", len(s.metrics.Loaded)))
			}
		}
		if s != nil {
			if d, _ := cooldown(*s, m.now()); d > 0 {
				eng = styled("cooldown", bad)
			}
		}
		return []cell{r.cells[0], r.cells[3], eng, txt("")}
	case "model":
		return []cell{r.cells[0], r.cells[1], r.cells[2], r.cells[8]}
	}
	return nil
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
		fmt.Fprintf(&b, " · oldest %s (%s)", dur(ms(reqs[0].AgeMillis)), f.m.nameT(reqs[0].KeyName))
	}
	f.put(x+2, y+1, w-4, b.String(), term.Style{}, false)
	cols := []col{{title: "KEY", w: 18}, {title: "MODEL", w: 24, flex: true}, {title: "SERVER", w: 14}, {title: "PHASE", w: 9},
		{title: "AGE", w: 7, right: true}, {title: "TTFB", w: 6, right: true, drop: 2}, {title: "REMOTE", w: 22, drop: 1}}
	rows := requestRows(f.m)
	for i := range rows {
		c := rows[i].cells
		rows[i].cells = []cell{c[0], c[2], c[3], c[4], c[5], c[7], c[1]}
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
	title := f.tableTitle(len(rows))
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
		f.put(2, f.h-dh+1, f.w-4, fmt.Sprintf("%s %s; esc closes, ↑↓ picks another", id, what), dim, false)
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
func layout(cols []col, w int) ([]col, []int) {
	keep := append([]col(nil), cols...)
	width := func(cs []col) int {
		n := 2 // selection marker
		for _, c := range cs {
			n += c.w + 1
		}
		return n
	}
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
		keep = append(keep[:worst], keep[worst+1:]...)
	}
	ws := make([]int, len(keep))
	extra := w - width(keep)
	for i, c := range keep {
		ws[i] = c.w
		if c.flex && extra > 0 {
			ws[i] += extra
			extra = 0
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
	keep, ws := layout(cols, w)
	cx := x + 2
	for i, c := range keep {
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
		cx := x + 2
		for k, c := range keep {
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
	f.put(x, y, w, c.text, base, right)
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
	Servers:  "no servers configured and no agents attached",
	Requests: "no requests in flight",
	Logs:     "no log records yet",
	Usage:    "no accounting records in the last 7 days",
}
