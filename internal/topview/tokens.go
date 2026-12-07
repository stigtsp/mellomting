package topview

import (
	"fmt"
	"math"
	"slices"

	"mellomting/internal/stats"
	"mellomting/internal/topview/term"
)

// Token throughput. An engine that counts its tokens (vLLM, SGLang,
// llama.cpp) gives prefill and decode as they happen: the deltas of its
// prompt and generated totals, each covering the seconds since it was
// last read. One that does not (Ollama, or a server without metrics)
// has only what the edge counts as each request ends, so a long stream
// lands at once; that stands in for its decode, marked ≈, and it has no
// prefill. Which of the two a server's figures are is decided for the
// server, never a second at a time: mixing them across a failed read
// would count its tokens twice.

// tokSeries is a server's decode or prefill each second of the window.
// An engine's delta is spread over the seconds it covers, and its last
// rate held until the next read is due, so a 10-second mean is not
// three reads one time and one the next.
func (m *Model) tokSeries(h *hist, decode bool) []float64 {
	v := make([]float64, window)
	if h == nil {
		return v
	}
	if !m.engineTokens(h) {
		if decode {
			return m.spark(h, tokOut)
		}
		return v
	}
	last, lastSpan, lastRate := -1, 0, 0.0
	for i := range window {
		b := h.at(m.seq - int64(window-1-i))
		if b == nil || !b.HasTokens || b.TokSpan == 0 {
			continue
		}
		d := float64(b.Prefill)
		if decode {
			d = float64(b.Decode)
		}
		span := int(b.TokSpan)
		r := d / float64(span)
		for j := max(0, i-span+1); j <= i; j++ {
			v[j] = r
		}
		last, lastSpan, lastRate = i, span, r
	}
	if last >= 0 {
		for j := last + 1; j < window && j <= last+lastSpan; j++ {
			v[j] = lastRate
		}
	}
	return v
}

// tokFigures are one throughput over several spans, tokens a second:
// the last 10 s, 1, 5 and 15 minutes, and the highest 10 s in the window.
type tokFigures struct {
	now, m1, m5, m15, peak float64
	// series is the per-second values the figures came from.
	series []float64
	// estimated is decode from the edge's counts, not the engine's.
	estimated bool
}

// figures summarises per-second values ending now; m15 comes separately.
func figures(v []float64) tokFigures {
	mean := func(n int) float64 {
		n = min(n, len(v))
		if n == 0 {
			return 0
		}
		var s float64
		for _, x := range v[len(v)-n:] {
			s += x
		}
		return s / float64(n)
	}
	// The 10 s and 1 m figures decay rather than slide, as load averages
	// do: a sliding mean jumps when a burst enters and again when it
	// leaves; this one takes each second in and lets it fade.
	f := tokFigures{now: decaying(v, peakSpan), m1: decaying(v, 60), m5: mean(len(v)), series: v}
	// Engines are read every few seconds, so a second's delta holds
	// several seconds' tokens: the peak is of 10 s means, not seconds.
	var run float64
	for i, x := range v {
		run += x
		if i >= peakSpan {
			run -= v[i-peakSpan]
		}
		if i >= peakSpan-1 {
			f.peak = max(f.peak, run/peakSpan)
		}
	}
	return f
}

// decaying is an exponentially weighted mean of per-second values
// ending now, each second's weight falling by e over tau seconds. The
// window is five minutes, so it starts from the first value without a
// bias that lasts.
func decaying(v []float64, tau float64) float64 {
	if len(v) == 0 {
		return 0
	}
	alpha := 1 - math.Exp(-1/tau)
	s := v[0]
	for _, x := range v[1:] {
		s += alpha * (x - s)
	}
	return s
}

// peakSpan is the seconds the "now" and peak figures average over.
const peakSpan = 10

// engineTokens reports whether a server's engine counted its tokens in
// the window.
func (m *Model) engineTokens(h *hist) bool {
	if h == nil {
		return false
	}
	for k := range window {
		if b := h.at(m.seq - int64(k)); b != nil && b.HasTokens {
			return true
		}
	}
	return false
}

// minutes15 is a server's mean over its last 15 minutes, or as many as
// the daemon has: decode when decode, else prefill.
func (m *Model) minutes15(h *hist, decode bool) float64 {
	if h == nil || len(h.minutes) == 0 {
		return 0
	}
	nowMin := m.seq / 60
	var sum float64
	oldest := int64(math.MaxInt64)
	engine := false
	for _, mn := range h.minutes {
		if mn.Minute >= nowMin-14 && mn.Minute <= nowMin {
			engine = engine || mn.Engine
		}
	}
	for _, mn := range h.minutes {
		if mn.Minute < nowMin-14 || mn.Minute > nowMin {
			continue
		}
		oldest = min(oldest, mn.Minute)
		switch {
		case !decode:
			sum += float64(mn.Prefill)
		case engine:
			sum += float64(mn.Decode)
		default:
			sum += float64(mn.Out)
		}
	}
	if oldest == math.MaxInt64 {
		return 0
	}
	secs := min(m.seq-oldest*60+1, 15*60)
	return sum / float64(max(secs, 1))
}

// serverDecode and serverPrefill are a server's throughput.
func (m *Model) serverDecode(name string) tokFigures {
	h := m.get("server", name)
	f := figures(m.tokSeries(h, true))
	f.m15 = m.minutes15(h, true)
	f.estimated = !m.engineTokens(h)
	return f
}

func (m *Model) serverPrefill(name string) (tokFigures, bool) {
	h := m.get("server", name)
	if !m.engineTokens(h) {
		return tokFigures{}, false
	}
	f := figures(m.tokSeries(h, false))
	f.m15 = m.minutes15(h, false)
	return f, true
}

// totalTokens is every server's decode and prefill together, each
// second.
func (m *Model) totalTokens() (decode, pre []float64) {
	decode, pre = make([]float64, window), make([]float64, window)
	for _, id := range m.ids("server") {
		h := m.get("server", id)
		for i, x := range m.tokSeries(h, true) {
			decode[i] += x
		}
		for i, x := range m.tokSeries(h, false) {
			pre[i] += x
		}
	}
	return decode, pre
}

// modelTokens is a model's share of its servers' throughput: each
// server's, times the model's share of the output (for decode) or input
// (for prefill) tokens the edge counted there over the window. A server
// serving only this model counts whole; nothing is counted under two
// models. ok is false when none of its servers has the figure: prefill
// on servers whose engines count no tokens.
func (m *Model) modelTokens(model string, decode bool) (tokFigures, bool) {
	sum := make([]float64, window)
	var f15 float64
	estimated := false
	any := false
	for _, srv := range serversOf(m)[model] {
		sh := m.get("server", srv)
		share := m.tokenShare(model, srv, decode)
		if share == 0 {
			continue
		}
		if !decode && !m.engineTokens(sh) {
			continue
		}
		any = true
		if decode && !m.engineTokens(sh) {
			estimated = true
		}
		for i, x := range m.tokSeries(sh, decode) {
			sum[i] += share * x
		}
		f15 += share * m.minutes15(sh, decode)
	}
	if !any {
		return tokFigures{estimated: decode, series: sum}, false
	}
	out := figures(sum)
	out.m15, out.estimated = f15, estimated
	return out, true
}

// tokenShare is the part of server srv's tokens that are model's.
func (m *Model) tokenShare(model, srv string, decode bool) float64 {
	s := m.server(srv)
	if s != nil && len(s.models) == 1 && s.models[0] == model {
		return 1
	}
	f := tokOut
	if !decode {
		f = tokIn
	}
	sh, rh := m.get("server", srv), m.get("replica", model+"\x00"+srv)
	// Before any request has finished there (a long stream, or just
	// after start), the requests sent there divide it instead.
	for _, f := range []func(*stats.BucketExport) float64{f, attempted} {
		if all := m.sumWindow(sh, f); all > 0 {
			return min(m.sumWindow(rh, f)/all, 1)
		}
	}
	if s != nil && len(s.models) > 0 {
		return 1 / float64(len(s.models))
	}
	return 0
}

// streamSpeeds are the decode speeds of a series' streamed requests over
// the window: median, 95th percentile and the slowest's bucket bound.
func (m *Model) streamSpeeds(h *hist) (p50, p95, slowest float64, n int) {
	edges := m.speedEdges
	if h == nil || len(edges) == 0 {
		return 0, 0, 0, 0
	}
	counts := make([]float64, len(edges)+1)
	for k := range window {
		b := h.at(m.seq - int64(k))
		if b == nil || b.Speed == nil {
			continue
		}
		for i, c := range b.Speed {
			if i < len(counts) {
				counts[i] += float64(c)
				n += int(c)
			}
		}
	}
	if n == 0 {
		return 0, 0, 0, 0
	}
	at := func(q float64) float64 {
		rank, seen := q*float64(n), 0.0
		for i, c := range counts {
			if seen+c >= rank && c > 0 {
				lo := 0.0
				if i > 0 {
					lo = edges[i-1]
				}
				if i == len(edges) {
					return lo // the open bucket: at least its bound
				}
				return lo + (edges[i]-lo)*(rank-seen)/c
			}
			seen += c
		}
		return edges[len(edges)-1]
	}
	i := slices.IndexFunc(counts, func(c float64) bool { return c > 0 })
	slowest = math.Inf(1) // every stream in the open bucket
	if i < len(edges) {
		slowest = edges[i]
	}
	return at(0.5), at(0.95), slowest, n
}

// tokNum is a throughput for a table cell: ≈ when it is the edge's
// estimate.
func tokNum(v float64, estimated bool) string {
	if estimated {
		return "≈" + wholeRate(v)
	}
	return wholeRate(v)
}

// speedLine is a series' per-stream decode speed, or nil without
// streamed requests in the window.
func (m *Model) speedLine(h *hist) line {
	p50, p95, slowest, n := m.streamSpeeds(h)
	if n == 0 {
		return nil
	}
	slow := "slowest <" + num(slowest)
	if math.IsInf(slowest, 1) {
		slow = "all ≥" + num(m.speedEdges[len(m.speedEdges)-1])
	}
	return line{{"per stream ", dim}, {fmt.Sprintf("p50 %s · p95 %s tok/s", num(p50), num(p95)), term.Style{}},
		{fmt.Sprintf(" · %s · %s in 5m", slow, num(float64(n))), dim}}
}

// cacheTotals are the prompt tokens every server looked up in its prefix
// cache in the last minute, and how many it found.
func (m *Model) cacheTotals() (hit, query float64) {
	for _, id := range m.ids("server") {
		h := m.get("server", id)
		hit += m.perMin(h, cacheHit)
		query += m.perMin(h, cacheQry)
	}
	return hit, query
}

// serverTokCells are a server's DECODE and PREFILL in Serving: the last
// minute's mean, the whole server's as SLOTS is. A model row shows its
// share instead (modelTokCells).
func (m *Model) serverTokCells(name string) (cell, cell) {
	d := m.serverDecode(name)
	dec := tokCell(d.m1, d.estimated)
	p, ok := m.serverPrefill(name)
	if !ok {
		return dec, styled("–", dim)
	}
	return dec, tokCell(p.m1, false)
}

// modelTokCells are a model's share of its servers' throughput.
func (m *Model) modelTokCells(model string) (cell, cell) {
	d, _ := m.modelTokens(model, true)
	p, ok := m.modelTokens(model, false)
	if !ok {
		return tokCell(d.m1, d.estimated), styled("–", dim)
	}
	return tokCell(d.m1, d.estimated), tokCell(p.m1, false)
}

func tokCell(v float64, estimated bool) cell {
	if v <= 0 {
		return styled("0", dim)
	}
	c := txt(tokNum(v, estimated))
	if estimated {
		c.st = dim
	}
	return c
}

func cellPair(a, b cell) []cell { return []cell{a, b} }

// tokenTable is decode, and prefill when the engine counts it, over
// each span, with a note when decode is the edge's estimate.
func tokenTable(d, p tokFigures, hasPre bool) []line {
	row := func(label string, f tokFigures) []seg {
		cell := func(v float64) seg { return seg{tokNum(v, f.estimated), term.Style{}} }
		return []seg{{label, dim}, cell(f.now), cell(f.m1), cell(f.m5), cell(f.m15), cell(f.peak)}
	}
	rows := [][]seg{{{"tok/s", dim}, {"10s", dim}, {"1m", dim}, {"5m", dim}, {"15m", dim}, {"peak", dim}}, row("decode", d)}
	if hasPre {
		rows = append(rows, row("prefill", p))
	}
	out := tableLines(rows)
	if d.estimated {
		out = append(out, line{{"≈ no token counts from the engine: output counted at each request's end", dim}})
	}
	return out
}
