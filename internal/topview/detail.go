package topview

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"mellomting/internal/backendmetrics"
	"mellomting/internal/stats"
	"mellomting/internal/topview/term"
	"mellomting/internal/usagehist"
)

// line is one line of a detail box: segments with their own styles.
type line []seg

type seg struct {
	text string
	st   term.Style
}

func plain(format string, args ...any) line {
	return line{{fmt.Sprintf(format, args...), term.Style{}}}
}

// graph is one detail graph.
type graph struct {
	label string
	vals  []float64
	color term.Color
	end   int64     // the newest value's index on its clock (seconds or hours), to align bins
	span  string    // what the graph covers, named in its label unless the label does
	axis  [2]string // when set, a line under the graph naming its oldest and newest ends
	fill  bool      // widen each value to fill the width, for a few values each worth reading
	gauge bool      // a once-a-second sample: columns show their peak, not their mean
}

// graph5m is the stats window of one series as a detail graph.
func (m *Model) graph5m(label string, h *hist, f func(*stats.BucketExport) float64, color uint8) graph {
	return graph{label: label, vals: m.spark(h, f), color: term.Ansi256(color), end: m.seq, span: "last 5m"}
}

// gauge5m is graph5m for a gauge, such as admitted or waiting.
func (m *Model) gauge5m(label string, h *hist, f func(*stats.BucketExport) float64, color uint8) graph {
	return graph{label: label, vals: m.gaugeSpark(h, f), color: term.Ansi256(color), end: m.seq, span: "last 5m, peaks", gauge: true}
}

// detail draws the selected item's box: what limits it, what it is
// doing, what it relates to; and its own graphs on the right.
func (f *frame) detail(r row, x, y, w, h int) {
	kind, id := r.kind, strings.TrimPrefix(r.id, r.kind+":")
	title := fmt.Sprintf("%s %s", kind, f.m.display(r))
	switch kind {
	case "attn":
		title = "attention"
	case "request":
		title = "request " + id // its key is the first line
	case "done":
		title = "request " + id + " · finished"
	case "log":
		title = "log record"
	case "day":
		title = id
	case "replica":
		model, srv, _ := strings.Cut(id, "\x00")
		title = fmt.Sprintf("server %s · serving %s", f.m.serverT(srv), f.m.modelT(model))
	}
	f.box(x, y, w, h, title)
	var lines []line
	var graphs []graph
	switch kind {
	case "key":
		lines, graphs = f.keyDetail(id)
	case "server":
		lines, graphs = f.serverDetail(id)
	case "replica":
		model, srv, _ := strings.Cut(id, "\x00")
		lines, graphs = f.replicaDetail(model, srv)
	case "model":
		lines, graphs = f.modelDetail(id)
	case "request":
		lines = f.requestDetail(id)
	case "done":
		lines = f.finishedDetail(id)
	case "log":
		lines = f.logDetail(r, w-4)
	case "usage":
		lines, graphs = f.usageDetail(id)
	case "day":
		lines, graphs = f.dayDetail(id)
	case "attn":
		lines = attnDetail(r)
	}
	inner := h - 2
	tw := w - 4
	gw := 0
	if len(graphs) > 0 && w >= 100 {
		gw = w * 2 / 5
		tw = w - 4 - gw - 2
	} else if len(graphs) > 0 && kind == "usage" && len(lines) <= 1 {
		gw, tw = w-4, 0 // narrow: the hourly chart is the detail
	}
	if tw > 0 {
		for i, l := range lines {
			if i >= inner {
				break
			}
			lx := x + 2
			for _, s := range l {
				left := x + 2 + tw - lx
				if left <= 0 {
					break
				}
				t := term.Truncate(f.m.show(f.ui, s.text), left)
				lx += f.s.Text(lx, y+1+i, t, s.st)
			}
		}
	}
	if gw > 0 {
		gx := x + w - 2 - gw
		if tw == 0 {
			gx = x + 2
		}
		f.graphs(gx, y+1, gw, inner, graphs)
	}
}

// graphs stacks labelled braille graphs in a region.
func (f *frame) graphs(x, y, w, h int, gs []graph) {
	n := len(gs)
	if n == 0 || h < 2 {
		return
	}
	each := h / n
	if each < 2 {
		n, each = h/2, 2
	}
	for i := range n {
		g := gs[i]
		gy := y + i*each
		binned := bin(g.vals, g.end, 2*w)
		if g.gauge {
			binned = binPeak(g.vals, g.end, 2*w)
		}
		if g.fill && len(binned) > 0 {
			binned = widen(binned, 2*w/len(binned))
		}
		top := scaleTop(binned)
		head := g.label
		if g.span != "" {
			head += " · " + g.span
		}
		if top > 0 {
			head += " · ↑" + num(top)
		}
		f.put(x, gy, w, head, dim, false)
		rows := each - 1
		if g.axis != [2]string{} && rows >= 3 {
			rows--
			ay := gy + 1 + rows
			// The oldest end is where the data starts: a window that
			// bins short of the width leaves the graph's left empty.
			gx := x + w - (len(binned)+1)/2
			f.put(gx, ay, x+w-gx, g.axis[0], dim, false)
			f.put(x+w-term.Width(g.axis[1]), ay, term.Width(g.axis[1]), g.axis[1], dim, false)
		}
		for r, l := range term.Braille(binned, w, rows, top) {
			f.s.Text(x, gy+1+r, l, term.Style{FG: g.color})
		}
	}
}

// breakdown is the 7-day split of a Usage row (its ids, one or more
// under one shown name) by another dimension: the largest three and
// the share of the rest.
func (f *frame) breakdown(ids []string, by usagehist.Dim, total int64) line {
	now := f.m.now()
	sums := map[string]int64{}
	for _, id := range ids {
		for _, r := range f.m.usage.Breakdown(usagehist.Dim(f.ui.UsageDim), id, by, usagehist.Span, now) {
			sums[f.m.usageName(int(by), r.ID)] += r.Charged
		}
	}
	names := slices.SortedFunc(maps.Keys(sums), func(a, b string) int {
		if c := cmp.Compare(sums[b], sums[a]); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	l := line{{fmt.Sprintf("%-14s", usageDims[by]+" 7d"), dim}}
	if len(names) == 0 || total <= 0 {
		return append(l, seg{"none", dim})
	}
	var rest int64
	for i, n := range names {
		if i >= 3 {
			rest += sums[n]
			continue
		}
		if i > 0 {
			l = append(l, seg{" · ", dim})
		}
		l = append(l, seg{f.m.usageShown(int(by), n), term.Style{}}, seg{fmt.Sprintf(" %.0f%%", 100*float64(sums[n])/float64(total)), dim})
	}
	if rest > 0 {
		l = append(l, seg{fmt.Sprintf(" · %d more %.0f%%", len(names)-3, 100*float64(rest)/float64(total)), dim})
	}
	return l
}

// widen repeats each value k times.
func widen(v []float64, k int) []float64 {
	if k <= 1 {
		return v
	}
	out := make([]float64, 0, len(v)*k)
	for _, x := range v {
		for range k {
			out = append(out, x)
		}
	}
	return out
}

// tokenKinds splits a total into its kinds of tokens: input with the
// part from the prefix cache, output with the part spent reasoning.
func tokenKinds(label string, r usagehist.Row) []line {
	share := func(part, of int64) string {
		if part == 0 || of == 0 {
			return ""
		}
		return fmt.Sprintf(" (%.0f%%)", 100*float64(part)/float64(of))
	}
	return []line{
		{{fmt.Sprintf("%-14s", label), dim}, {"input " + num(float64(r.In)), term.Style{}},
			{" · cached " + num(float64(r.Cached)) + share(r.Cached, r.In), term.Style{}}},
		{{fmt.Sprintf("%-14s", ""), dim}, {"output " + num(float64(r.Out)), term.Style{}},
			{" · reasoning " + num(float64(r.Reasoning)) + share(r.Reasoning, r.Out), term.Style{}}},
	}
}

// dayIndex numbers the local day of t, for a graph's bins.
func dayIndex(t time.Time) int64 {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / 86400
}

// dayDetail is one day's totals, its kinds of tokens and the names that
// used it in the dimension d selects.
func (f *frame) dayDetail(date string) ([]line, []graph) {
	if f.m.usage == nil {
		return []line{plain("no history")}, nil
	}
	var day usagehist.Row
	for _, d := range f.m.usage.Daily(0, "", f.m.now()) {
		if d.ID == date {
			day = d
		}
	}
	lines := []line{{{fmt.Sprintf("%-14s", "charged"), dim}, {num(float64(day.Charged)) + " tokens", term.Style{Bold: true}},
		{fmt.Sprintf(" · %s requests", num(float64(day.Requests))), term.Style{}}}}
	lines = append(lines, tokenKinds("", day)...)
	if day.Unknown > 0 {
		lines = append(lines, line{{fmt.Sprintf("no usage reported for %s requests; each was charged the reservation", num(float64(day.Unknown))), warn}})
	}
	if date <= partialBefore(f.m) {
		from, _ := f.m.usage.Covers()
		lines = append(lines, line{{fmt.Sprintf("incomplete: the log is larger than top reads, and nothing before %s was read",
			from.In(f.m.Loc).Format("Jan 2 15:04")), warn}})
	}
	by := usagehist.Dim(f.ui.UsageDim)
	on := f.m.usage.OnDay(by, date)
	if len(on) == 0 {
		return lines, nil
	}
	lines = append(lines, line{{fmt.Sprintf("by %s (d)", strings.TrimSuffix(usageDims[by], "s")), dim}})
	for _, r := range on {
		share := ""
		if day.Charged > 0 {
			share = fmt.Sprintf("%3.0f%%", 100*float64(r.Charged)/float64(day.Charged))
		}
		name := term.Truncate(f.m.show(f.ui, f.m.usageShown(int(by), f.m.usageName(int(by), r.ID))), 16)
		lines = append(lines, line{{fmt.Sprintf("  %-16s", name), term.Style{}},
			{fmt.Sprintf("%7s %s", num(float64(r.Charged)), share), term.Style{Bold: true}},
			{fmt.Sprintf(" · in %s · cached %s · out %s · reasoning %s", num(float64(r.In)), num(float64(r.Cached)),
				num(float64(r.Out)), num(float64(r.Reasoning))), dim}})
	}
	return lines, nil
}

// latencyLines are the 5m duration and first-byte percentiles, and the
// retries behind them when there were any.
func latencyLines(m *Model, h *hist) []line {
	var out []line
	pct := func(label string, f func(*hist, float64) (int64, bool)) {
		p50, ok := f(h, 0.5)
		if !ok {
			return
		}
		p95, _ := f(h, 0.95)
		p99, _ := f(h, 0.99)
		out = append(out, line{{fmt.Sprintf("%-11s", label), dim},
			{fmt.Sprintf("p50 %s · p95 %s · p99 %s", dur(ms(p50)), dur(ms(p95)), dur(ms(p99))), term.Style{}}})
	}
	pct("duration", m.percentile)
	pct("first byte", m.ttfbPercentile)
	if _, ok := m.ttfbPercentile(h, 0.5); !ok {
		if t, ok := m.ttfb(h); ok { // a daemon without the histogram
			out = append(out, line{{fmt.Sprintf("%-11s", "first byte"), dim}, {"mean " + dur(t), term.Style{}}})
		}
	}
	sum := func(f func(*stats.BucketExport) float64) (n float64) {
		for _, v := range m.spark(h, f) {
			n += v
		}
		return n
	}
	if r := sum(retries); r > 0 {
		out = append(out, line{{fmt.Sprintf("%-11s", "retries 5m"), dim},
			{fmt.Sprintf("%s · %s on another server · %s rescued",
				num(r), num(sum(fallbacks)), num(sum(rescued))), term.Style{}}})
	}
	return out
}

func refusalsLine(label string, m map[string]int64, name func(string) string) line {
	if len(m) == 0 {
		return line{{label + " none", dim}}
	}
	keys := slices.SortedFunc(maps.Keys(m), func(a, b string) int { return cmp.Compare(m[b], m[a]) })
	var parts []string
	for _, k := range keys {
		n := k
		if name != nil {
			n = name(k)
		}
		parts = append(parts, fmt.Sprintf("%s %d", n, m[k]))
	}
	return line{{label + " ", dim}, {strings.Join(parts, ", "), bad}}
}

func (f *frame) keyDetail(id string) ([]line, []graph) {
	m := f.m
	h := m.get("key", id)
	var out []line
	if k := m.keyInfo(id); k != nil {
		l := line{}
		if k.ConcurrentRequests > 0 {
			st := term.Style{}
			if k.Inflight >= k.ConcurrentRequests {
				st = bad
			}
			l = append(l, seg{"concurrent_requests ", dim}, seg{fmt.Sprintf("%d/%d in flight", k.Inflight, k.ConcurrentRequests), st})
			if frac, ok := m.atLimit(h); ok {
				l = append(l, seg{fmt.Sprintf(" (at limit %.0f%% of 5m)", 100*frac), dim})
			}
		} else {
			l = append(l, seg{fmt.Sprintf("%d in flight, no concurrent_requests limit", k.Inflight), dim})
		}
		out = append(out, l)
		if k.RequestsPerSecond > 0 {
			out = append(out, line{{"requests_per_second ", dim}, {fmt.Sprintf("%s burst %d", num(k.RequestsPerSecond), k.Burst), term.Style{}}})
		}
		if k.TokensPerHour > 0 || k.TokensPerDay > 0 {
			q := line{{"quota ", dim}}
			if k.TokensPerHour > 0 {
				q = append(q, seg{fmt.Sprintf("hour %s/%s resets %s", num(float64(k.HourUsed)), num(float64(k.TokensPerHour)),
					time.UnixMilli(k.HourResetsMillis).In(m.Loc).Format("15:04")), term.Style{}})
			}
			if k.TokensPerDay > 0 {
				q = append(q, seg{fmt.Sprintf(" · day %s/%s", num(float64(k.DayUsed)), num(float64(k.TokensPerDay))), term.Style{}})
			}
			out = append(out, q)
		}
	}
	out = append(out, plain("req/s %s · tok/s %s · refused %s/min", num(m.rate(h, attempted)), num(m.rate(h, tokAll)), num(m.perMin(h, refused))))
	out = append(out, latencyLines(m, h)...)
	if h != nil {
		out = append(out, refusalsLine("refused 5m:", h.refusals, limitName), refusalsLine("failed 5m:", h.errors, nil))
	}
	models, servers := map[string]int{}, map[string]int{}
	for _, r := range m.St.Requests {
		if r.KeyID == id {
			models[m.modelT(r.Model)]++
			servers[m.serverT(r.Backend)]++
		}
	}
	out = append(out, line{{"live models ", dim}, {counted(models), term.Style{}}}, line{{"live servers ", dim}, {counted(servers), term.Style{}}})
	return out, []graph{m.graph5m("offered/s", h, offered, 75), m.graph5m("refused/s", h, refused, 203)}
}

func counted(m map[string]int) string {
	if len(m) == 0 {
		return "none in flight"
	}
	keys := slices.SortedFunc(maps.Keys(m), func(a, b string) int {
		if c := cmp.Compare(m[b], m[a]); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s (%d)", k, m[k]))
	}
	return strings.Join(parts, ", ")
}

func (f *frame) serverDetail(name string) ([]line, []graph) {
	m := f.m
	s := m.server(name)
	if s == nil {
		return []line{plain("gone")}, nil
	}
	h := m.get("server", name)
	var out []line
	slots := line{{"slots ", dim}, {fmt.Sprintf("%d/%d admitted", s.admitted, s.max), term.Style{}}}
	if s.queueMax > 0 || s.queued > 0 {
		slots = append(slots, seg{" · queue ", dim}, seg{fmt.Sprintf("%d/%d", s.queued, s.queueMax), term.Style{}})
	}
	slots = append(slots, seg{fmt.Sprintf(" · req/s %s · failed %s/min", num(m.rate(h, attempted)), num(m.perMin(h, failed))), dim})
	out = append(out, slots)
	eng, est := engine(s.metrics)
	out = append(out, line{{"engine ", dim}, {eng, est}})
	if q := m.perMin(h, cacheQry); q > 0 {
		out = append(out, plain("prefix cache: %.0f%% of %s prompt tokens found in the last minute", 100*m.perMin(h, cacheHit)/q, num(q)))
	}
	if n := m.perMin(h, preempted); n > 0 {
		out = append(out, line{{"preempted ", dim}, {fmt.Sprintf("%s in the last minute: the KV cache is full", num(n)), bad}})
	}
	if r := s.metrics; r != nil {
		out = append(out, engineDetail(r)...)
		for _, l := range r.Loaded {
			desc := strings.TrimSpace(l.ParameterSize + " " + l.Quantization)
			if desc != "" {
				desc += " "
			}
			out = append(out, plain("  %s %s%s, unloads %s", l.Name, desc, size(float64(l.VRAMBytes)), l.ExpiresAt.In(m.Loc).Format("15:04:05")))
		}
		if r.Preemptions > 0 {
			out = append(out, plain("preemptions %s since start", num(r.Preemptions)))
		}
	}
	for _, hi := range s.health {
		if d := time.UnixMilli(hi.CooldownUntilMillis).Sub(m.now()); d > 0 {
			out = append(out, line{{"cooldown ", dim}, {fmt.Sprintf("%s for %s more", m.modelT(hi.Model), dur(d)), bad}})
		}
	}
	if a := s.agent; a != nil {
		out = append(out,
			plain("agent key %s · namespace %s · from %s", m.nameT(a.KeyName), m.nameT(a.Namespace), a.Remote),
			plain("%s · attached %s · %d requests, %d got no response · %d streams open",
				a.State, dur(ms(a.AgeMillis)), a.Requests, a.Failures, a.Streams))
	}
	var shown []string
	for _, n := range s.models {
		shown = append(shown, m.modelT(n))
	}
	models := strings.Join(shown, ", ")
	if models == "" {
		models = "none yet" // an agent still discovering its server's models
	}
	out = append(out, line{{"models ", dim}, {models, term.Style{}}})
	out = append(out, latencyLines(m, h)...)
	if h != nil {
		out = append(out, refusalsLine("failed 5m:", h.errors, nil))
	}
	keys := map[string]int{}
	for _, r := range m.St.Requests {
		if r.Backend == name {
			keys[m.nameT(r.KeyName)]++
		}
	}
	out = append(out, line{{"live keys ", dim}, {counted(keys), term.Style{}}})
	gs := []graph{m.gauge5m("admitted", h, gAdmitted, 114)}
	if s.metrics != nil && s.metrics.HasQueue {
		gs = append(gs, m.gauge5m(engineName(s.metrics.Engine)+" waiting", h, gWaiting, 214))
	} else {
		gs = append(gs, m.graph5m("req/s", h, attempted, 75))
	}
	return out, gs
}

func (f *frame) modelDetail(name string) ([]line, []graph) {
	m := f.m
	h := m.get("model", name)
	srv := slices.Clone(serversOf(m)[name])
	slices.Sort(srv)
	for i := range srv {
		srv[i] = m.serverT(srv[i])
	}
	out := []line{
		{{"served by ", dim}, {strings.Join(srv, ", "), term.Style{}}},
		plain("req/s %s · tok/s %s · failed %s/min · refused %s/min", num(m.rate(h, attempted)), num(m.rate(h, tokAll)),
			num(m.perMin(h, failed)), num(m.perMin(h, refused))),
	}
	if l := m.routingLine(name, h); l != nil {
		out = append(out, l)
	}
	out = append(out, latencyLines(m, h)...)
	if h != nil {
		out = append(out, refusalsLine("refused 5m:", h.refusals, limitName), refusalsLine("failed 5m:", h.errors, nil))
	}
	return out, []graph{m.graph5m("req/s", h, attempted, 141), m.graph5m("tok/s", h, tokAll, 177)}
}

// routingLine is how a model picks among its servers and, with session
// affinity, how often a session found its server free over the window.
func (m *Model) routingLine(name string, h *hist) line {
	strategy, affinity := "least-inflight", len(serversOf(m)[name]) > 1
	for _, mi := range m.St.Models {
		if mi.Name == name {
			strategy, affinity = mi.Strategy, mi.Affinity
		}
	}
	l := line{{"routing ", dim}, {strategy, term.Style{}}}
	home, spill := m.sumWindow(h, homes), m.sumWindow(h, spills)
	if affinity && home+spill > 0 {
		l = append(l, seg{fmt.Sprintf(" · sessions at home %.0f%% · spilled %s in 5m", 100*home/(home+spill), num(spill)), dim})
	}
	return l
}

// sumWindow is f summed over the whole window.
func (m *Model) sumWindow(h *hist, f func(*stats.BucketExport) float64) float64 {
	if h == nil {
		return 0
	}
	return h.sum(m.seq, window, f)
}

// replicaDetail is a server as one model sees it: the model's traffic
// there, then the server's own detail.
func (f *frame) replicaDetail(model, name string) ([]line, []graph) {
	m := f.m
	rh := m.get("replica", model+"\x00"+name)
	share := plain("for %s: req/s %s · tok/s %s · failed %s/min", m.modelT(model), num(m.rate(rh, attempted)), num(m.rate(rh, tokAll)),
		num(m.perMin(rh, failed)))
	if p, ok := m.ttfbPercentile(rh, 0.5); ok {
		share = append(share, seg{" · ttfb p50 " + dur(ms(p)), dim})
	}
	lines, graphs := f.serverDetail(name)
	return append([]line{share}, lines...), graphs
}

// finishedDetail is how a request ended.
func (f *frame) finishedDetail(id string) []line {
	r := f.m.finished(id)
	if r == nil {
		return []line{plain("no longer among the last to finish")}
	}
	st, res := resultStyle(r.Status, r.ErrorClass)
	ttfb := "none"
	if r.TTFBMillis > 0 {
		ttfb = dur(ms(r.TTFBMillis))
	}
	m := f.m
	model := m.modelT(r.Model)
	if model == "" {
		model = "(no such model)"
	}
	server := m.serverT(r.Server)
	if server == "" {
		server = "no server"
	}
	return []line{
		{{"key ", dim}, {m.nameT(r.KeyName), term.Style{Bold: true}}},
		{{"user agent ", dim}, {m.scanT(r.UserAgent), term.Style{}}},
		plain("%s %s → %s", r.Endpoint, model, server),
		{{"ended ", dim}, {fmt.Sprintf("%d %s", r.Status, res), st},
			{fmt.Sprintf(" · took %s · first byte %s · at %s", dur(ms(r.DurationMillis)), ttfb,
				time.UnixMilli(r.FinishedMillis).In(f.m.Loc).Format("15:04:05")), term.Style{}}},
		plain("out %s · tokens in %s, out %s", size(float64(r.BytesOut)), num(float64(r.TokensIn)), num(float64(r.TokensOut))),
		{{"id ", dim}, {r.RequestID, dim}},
	}
}

func (f *frame) requestDetail(id string) []line {
	for _, r := range f.m.St.Requests {
		if r.RequestID != id {
			continue
		}
		ttfb := "not yet"
		if r.TTFBMillis > 0 {
			ttfb = dur(ms(r.TTFBMillis))
		}
		return []line{
			{{"key ", dim}, {f.m.nameT(r.KeyName), term.Style{Bold: true}}, {" from ", dim}, {r.Remote, term.Style{}}},
			{{"user agent ", dim}, {f.m.scanT(r.UserAgent), term.Style{}}},
			plain("%s %s → %s", r.Endpoint, f.m.modelT(r.Model), f.m.serverT(r.Backend)),
			{{"now ", dim}, {fmt.Sprintf("%s for %s", r.Phase, dur(ms(r.PhaseMillis))), phaseStyle(r.Phase)},
				{fmt.Sprintf(" · age %s · first byte %s", dur(ms(r.AgeMillis)), ttfb), term.Style{}}},
			plain("in %s · out %s · tokens %s", size(float64(r.BytesIn)), size(float64(r.BytesOut)), tokensSoFar(r.Tokens)),
			{{"id ", dim}, {r.RequestID, dim}},
		}
	}
	return []line{plain("finished")}
}

func (f *frame) usageDetail(name string) ([]line, []graph) {
	for _, u := range usageTable(f.m, f.ui.UsageDim) {
		if u.name != name {
			continue
		}
		vals := make([]float64, usagehist.Hours)
		for i, h := range u.hourly {
			vals[i] = float64(h.Charged)
		}
		window := func(label string, r usagehist.Row) line {
			return line{{fmt.Sprintf("%-14s", label), dim}, {fmt.Sprintf("%s tokens", num(float64(r.Charged))), term.Style{Bold: true}},
				{fmt.Sprintf(" · %s requests", num(float64(r.Requests))), term.Style{}}}
		}
		lines := []line{window("last hour", u.h1), window("last 24h", u.h24), window("last 7 days", u.d7),
			window(fmt.Sprintf("last %d days", usagehist.Days), u.d31)}
		lines = append(lines, tokenKinds("7 days", u.d7)...)
		if u.d7.Unknown > 0 {
			lines = append(lines, line{{fmt.Sprintf("no usage reported for %s requests in 7 days; each was charged the reservation", num(float64(u.d7.Unknown))), warn}})
		}
		if f.ui.UsageDim == int(usagehist.ByServer) && strings.HasPrefix(name, "agent-") {
			lines = append(lines, plain("every attachment of this agent key, reconnects included"))
		}
		for by := range usagehist.Dim(len(usageDims)) {
			if by != usagehist.Dim(f.ui.UsageDim) {
				lines = append(lines, f.breakdown(u.ids, by, u.d7.Charged))
			}
		}
		days := make([]float64, usagehist.Days)
		for i, d := range u.daily {
			days[i] = float64(d.Charged)
		}
		return lines, []graph{
			{"tokens charged per hour", vals, term.Ansi256(141), f.m.now().Unix() / 3600, "", [2]string{"7 days ago", "now"}, false, false},
			{"tokens charged per day", days, term.Ansi256(141), dayIndex(f.m.now()), "", [2]string{fmt.Sprintf("%d days ago", usagehist.Days-1), "today"}, true, false},
		}
	}
	return []line{plain("no history")}, nil
}

// tokensSoFar is a live request's token count, which the server reports
// only at the end.
func tokensSoFar(n int64) string {
	if n <= 0 {
		return "not reported yet"
	}
	return num(float64(n))
}

// engineDetail is what a server reports of itself beyond load: its
// version and KV cache, and its own recent time to first token, which
// unlike the edge's latency excludes the network and the edge's queue.
func engineDetail(r *backendmetrics.Reading) []line {
	d := r.Detail
	if d == nil {
		return nil
	}
	var parts []string
	if d.Version != "" {
		parts = append(parts, engineName(r.Engine)+" "+d.Version)
	}
	if d.KVTokens > 0 {
		kv := "KV " + num(d.KVTokens) + " tokens"
		if d.KVDtype != "" {
			kv += " " + d.KVDtype
		}
		parts = append(parts, kv)
	}
	if d.Quantization != "" {
		parts = append(parts, d.Quantization)
	}
	if d.MaxRunning > 0 {
		parts = append(parts, fmt.Sprintf("runs %.0f at once", d.MaxRunning))
	}
	var out []line
	if len(parts) > 0 {
		out = append(out, plain("  %s", strings.Join(parts, " · ")))
	}
	if d.TTFTP50 > 0 || d.TTFTP95 > 0 {
		out = append(out, line{{"  first token ", dim}, {fmt.Sprintf("p50 %s · p95 %s", secs(d.TTFTP50), secs(d.TTFTP95)), term.Style{}},
			{fmt.Sprintf(" engine's own, last %.0fm", backendmetrics.TTFTWindow.Minutes()), dim}})
	}
	return out
}

// secs is a duration in seconds as top writes latencies.
func secs(s float64) string {
	return dur(time.Duration(s * float64(time.Second)))
}
