// Package topview is `mellomting top`: an interactive viewer of the
// daemon's admin data (PLAN §43.2). It only reads: nothing here changes
// the daemon. Overview, the dashboard it opens on, answers "why is this
// slow or held back, and where?"; the other views list keys, models,
// servers, live requests and accounting history, each with a detail box.
package topview

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"mellomting/internal/adminapi"
	"mellomting/internal/inflight"
	"mellomting/internal/stats"
	"mellomting/internal/usagehist"
)

const window = int(stats.Window / time.Second)

// hist is one series as received: a ring of per-second buckets and the
// daemon's totals over its window.
type hist struct {
	name     string
	ring     [window]stats.BucketExport
	requests int64
	errors   map[string]int64
	refusals map[string]int64
	// minutes are a server's token totals a minute, from the daemon.
	minutes []stats.MinuteExport
}

func (h *hist) merge(se stats.SeriesExport) {
	if se.Name != "" {
		h.name = se.Name
	}
	h.requests, h.errors, h.refusals, h.minutes = se.Requests, se.Errors, se.Refusals, se.Minutes
	// Null buckets mean the reply was truncated: keep what is here.
	for _, b := range se.Buckets {
		if b.Seq > 0 {
			h.ring[b.Seq%int64(window)] = b
		}
	}
}

func (h *hist) at(seq int64) *stats.BucketExport {
	if h == nil || seq <= 0 {
		return nil
	}
	if b := &h.ring[seq%int64(window)]; b.Seq == seq {
		return b
	}
	return nil
}

// values is n seconds of f ending at end, oldest first; seconds without
// a bucket are zero.
func (h *hist) values(end int64, n int, f func(*stats.BucketExport) float64) []float64 {
	out := make([]float64, n)
	for i := range n {
		if b := h.at(end - int64(n-1-i)); b != nil {
			out[i] = f(b)
		}
	}
	return out
}

// mean is f averaged over the n seconds ending at end.
func (h *hist) mean(end int64, n int, f func(*stats.BucketExport) float64) float64 {
	var sum float64
	for _, v := range h.values(end, n, f) {
		sum += v
	}
	return sum / float64(n)
}

func (h *hist) sum(end int64, n int, f func(*stats.BucketExport) float64) float64 {
	return h.mean(end, n, f) * float64(n)
}

type sid struct{ dim, id string }

// Model is everything received from the daemon, merged across polls.
type Model struct {
	activityEnabled bool
	pulse           activityRate
	activeRows      map[string]activityRate
	activeModels    map[string]activityRate
	lastPulse       bool
	Loc             *time.Location
	// gpu is each server's GPU state held between polls (gpu.go).
	gpu map[string]*gpuLatch
	// St is the latest reply; its series have been merged into the
	// history below.
	St   adminapi.Stats
	have bool
	// lostAt is when polls began failing; zero while they succeed.
	lostAt  time.Time
	seq     int64
	started int64
	global  hist
	series  map[sid]*hist
	edges   []int64
	// speedEdges bound the daemon's stream speed histogram, tok/s.
	speedEdges []float64

	err string // why the last poll failed; the banner

	red *Redactor
	// redact is the UI's redaction setting, for the frame being built.
	redact bool

	usage    *usagehist.History
	usageErr string

	logs logState
}

// NewModel is an empty model; loc is the time zone of displayed clocks.
func NewModel(loc *time.Location) *Model {
	if loc == nil {
		loc = time.Local
	}
	return &Model{Loc: loc, series: map[sid]*hist{}, red: NewRedactor()}
}

// SetUsage gives the model the accounting history, or why there is
// none.
func (m *Model) SetUsage(h *usagehist.History, why string) {
	m.usage, m.usageErr = h, why
	m.learnUsage()
}

// learnUsage learns the namespaces of the models connectors served in the
// accounting history, which can name keys the daemon no longer has.
// Called again after each refresh.
func (m *Model) learnUsage() {
	if m.usage == nil {
		return
	}
	for _, model := range m.usage.ConnectorModels() {
		m.red.Served(model, "connector-")
	}
}

// Since is the seq to ask for next: 0 for the whole window.
func (m *Model) Since() int64 {
	if !m.have {
		return 0
	}
	return m.seq
}

// noteActivity ignores advancing ages: a waiting request keeps its light off.
func (m *Model) noteActivity(st adminapi.Stats) {
	m.pulse = 0
	if !m.activityEnabled || !m.have {
		return
	}
	old := make(map[string]inflight.Record, len(m.St.Requests))
	for _, r := range m.St.Requests {
		old[r.RequestID] = r
	}
	clear(m.activeRows)
	clear(m.activeModels)
	if m.activeRows == nil {
		m.activeRows = map[string]activityRate{}
		m.activeModels = map[string]activityRate{}
	}
	// One observed progress event and each 256 transferred bytes contribute
	// one unit. Floor the interval at the live frame cadence so adjacent
	// snapshots cannot turn a single small change into a bright flash.
	seconds := float64(max(st.NowMillis-m.St.NowMillis, 200)) / 1000
	rate := func(bytesIn, bytesOut int64) activityRate {
		return activityRate((1 + (float64(max(bytesIn, 0))+float64(max(bytesOut, 0)))/256) / seconds)
	}
	for _, r := range st.Requests {
		p, ok := old[r.RequestID]
		if !ok || r.BytesIn != p.BytesIn || r.BytesOut != p.BytesOut || r.Phase != p.Phase || r.Tokens != p.Tokens {
			weight := rate(r.BytesIn-p.BytesIn, r.BytesOut-p.BytesOut)
			m.activeRows[r.RequestID] = weight
			m.activeModels[r.Model] += weight
			m.pulse += weight
		}
	}
	var previous string
	if len(m.St.Recent) > 0 {
		previous = m.St.Recent[0].RequestID
	}
	for _, r := range st.Recent {
		if r.RequestID == previous {
			break
		}
		weight := rate(0, r.BytesOut-old[r.RequestID].BytesOut)
		m.activeModels[r.Model] += weight
		m.pulse += weight
	}
	if m.pulse > 0 {
		m.lastPulse = !m.lastPulse
	}
}

// Apply merges a reply. It returns true, and keeps nothing, when the
// daemon restarted or its clock went back: the reply is a delta against
// history that no longer exists, so the caller asks again with since=0.
func (m *Model) Apply(st adminapi.Stats) (reset bool) {
	m.err, m.lostAt = "", time.Time{}
	if st.LiveOnly {
		if !m.have {
			return true
		}
		m.noteActivity(st)
		m.St.Global.Inflight = st.Global.Inflight
		m.St.Stats.Truncated = m.St.Stats.Truncated || st.Stats.Truncated
		m.learnRequests(st)
		m.St.Requests, m.St.Recent, m.St.NowMillis = st.Requests, st.Recent, st.NowMillis
		return false
	}
	if m.have && (st.StartedMillis != m.started || st.Stats.Seq < m.seq) {
		m.reset()
		return true
	}
	m.noteActivity(st)
	m.St, m.have, m.started, m.seq = st, true, st.StartedMillis, st.Stats.Seq
	m.logs.apply(st)
	// Keys reach the view from the store, the stats window and live
	// requests; a key deleted from the store still has history.
	m.red.Learn(st.Keys, st.Connectors)
	for _, se := range st.Stats.Series {
		if se.Dim == "key" {
			m.red.Key(se.ID, se.Name)
		}
	}
	m.learnRequests(st)
	for i := range st.Logs {
		e := &st.Logs[i]
		m.red.Key(attr(e, "key_id"), attr(e, "key_name"), attr(e, "key"))
		m.red.Namespace(attr(e, "namespace"))
		m.red.Served(attr(e, "public_model"), attr(e, "backend"))
	}
	m.global.merge(st.Stats.Global)
	seen := make(map[sid]bool, len(st.Stats.Series))
	for _, se := range st.Stats.Series {
		k := sid{se.Dim, se.ID}
		h := m.series[k]
		if h == nil {
			h = &hist{}
			m.series[k] = h
		}
		h.merge(se)
		seen[k] = true
	}
	// A series the daemon no longer sends was idle for its whole window.
	for k := range m.series {
		if !seen[k] {
			delete(m.series, k)
		}
	}
	if len(st.Stats.SpeedEdges) > 0 {
		m.speedEdges = st.Stats.SpeedEdges
	}
	if len(st.Stats.HistEdgesMs) > 0 {
		m.edges = st.Stats.HistEdgesMs
	}
	m.noteGPUs()
	return false
}

func (m *Model) learnRequests(st adminapi.Stats) {
	for _, r := range st.Requests {
		m.red.Key(r.KeyID, r.KeyName)
		m.red.Served(r.Model, r.Backend)
	}
	for _, r := range st.Recent {
		m.red.Key(r.KeyID, r.KeyName)
		m.red.Served(r.Model, r.Server)
	}
}

func (m *Model) reset() {
	m.St, m.have, m.seq, m.started = adminapi.Stats{}, false, 0, 0
	m.global = hist{}
	m.series = map[sid]*hist{}
	m.logs = logState{}
}

// Fail records a failed poll. The data already shown stays.
func (m *Model) Fail(err error) {
	if m.err == "" {
		m.lostAt = time.Now()
	}
	m.err = describe(err)
}

// Banner is an error a Source can return to say what the banner should
// read, such as a daemon too old for this view.
type Banner interface{ Banner() string }

// describe says why the daemon could not be read, without the socket
// path or other detail from the error text.
func describe(err error) string {
	var b Banner
	switch msg := err.Error(); {
	case errors.As(err, &b):
		return b.Banner()
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(msg, "timeout"):
		return "the daemon did not answer in time"
	case strings.Contains(msg, "connection refused"):
		return "connection refused: is the daemon running?"
	case strings.Contains(msg, "no such file"):
		return "the admin socket is missing: is the daemon running?"
	case strings.Contains(msg, "permission denied"):
		return "permission denied on the admin socket"
	}
	return "cannot read the daemon"
}

// now is the daemon's clock at the latest reply.
func (m *Model) now() time.Time {
	if m.St.NowMillis == 0 {
		return time.Now().In(m.Loc)
	}
	return time.UnixMilli(m.St.NowMillis).In(m.Loc)
}

func (m *Model) get(dim, id string) *hist { return m.series[sid{dim, id}] }

// ids lists one dimension's series IDs, sorted.
func (m *Model) ids(dim string) []string {
	var out []string
	for k := range m.series {
		if k.dim == dim {
			out = append(out, k.id)
		}
	}
	slices.Sort(out)
	return out
}

// Per-bucket figures. Every offered request is refused or attempted;
// an attempt is succeeded (finished without error), failed (a 5xx, or
// a stream that broke after its 200) or a client error (4xx).
// The views call a success completed; REQ/S counts every attempt. A
// daemon too old to send Broken counts a broken stream as succeeded.
func attempted(b *stats.BucketExport) float64 { return float64(b.OK + b.C4xx + b.C5xx) }
func succeeded(b *stats.BucketExport) float64 { return float64(b.OK - min(b.Broken, b.OK)) }
func offered(b *stats.BucketExport) float64   { return float64(b.OK + b.C4xx + b.C5xx + b.Refused) }
func refused(b *stats.BucketExport) float64   { return float64(b.Refused) }
func failed(b *stats.BucketExport) float64    { return float64(b.C5xx + min(b.Broken, b.OK)) }

// Retry figures, counted on the request's final server: attempts after
// a request's first, those of them on another backend than the attempt
// before, and requests that succeeded only after a retry.
func retries(b *stats.BucketExport) float64   { return float64(b.Retries) }
func fallbacks(b *stats.BucketExport) float64 { return float64(b.Fallbacks) }
func rescued(b *stats.BucketExport) float64   { return float64(b.Rescued) }
func tokOut(b *stats.BucketExport) float64    { return float64(b.TokensOut) }
func tokIn(b *stats.BucketExport) float64     { return float64(b.TokensIn) }

// tokGen is the output known to have been generated: tokOut without the
// reservations charged for requests whose usage never came.
func tokGen(b *stats.BucketExport) float64    { return float64(b.TokensOut - b.TokensEst) }
func tokAll(b *stats.BucketExport) float64    { return float64(b.TokensIn + b.TokensOut) }
func bytesIn(b *stats.BucketExport) float64   { return float64(b.BytesIn) }
func bytesOut(b *stats.BucketExport) float64  { return float64(b.BytesOut) }
func gAdmitted(b *stats.BucketExport) float64 { return float64(b.Admitted) }
func gWaiting(b *stats.BucketExport) float64  { return float64(b.Waiting) }

// rate is a per-second figure over the last ten complete seconds:
// steadier than one second, still current.
func (m *Model) rate(h *hist, f func(*stats.BucketExport) float64) float64 {
	if h == nil {
		return 0
	}
	return h.mean(m.seq, 10, f)
}

// perMin is a count over the last minute.
func (m *Model) perMin(h *hist, f func(*stats.BucketExport) float64) float64 {
	if h == nil {
		return 0
	}
	return h.sum(m.seq, 60, f)
}

// spark is the whole window of f, one value a second, ending at m.seq;
// the graph that draws it bins it to its width.
func (m *Model) spark(h *hist, f func(*stats.BucketExport) float64) []float64 {
	if h == nil {
		return make([]float64, window)
	}
	return h.values(m.seq, window, f)
}

// gaugeSpark is spark for a gauge sampled once a second: a second with
// no sample is NaN, which binPeak leaves out, not zero.
func (m *Model) gaugeSpark(h *hist, f func(*stats.BucketExport) float64) []float64 {
	out := make([]float64, window)
	for i := range out {
		out[i] = math.NaN()
		if b := h.at(m.seq - int64(window-1-i)); b != nil && b.Gauged {
			out[i] = f(b)
		}
	}
	return out
}

// bin reduces per-second values ending at second end to at most n
// columns, each the mean of step seconds (see stepFor). Every column but
// the newest is aligned to the daemon's clock, so as time passes the
// graph scrolls by one column every step seconds and older columns never
// change, as btop's graphs do. The newest column is the mean of the last
// step seconds, a trailing window: the same measure as its neighbours,
// moving a little each second, and equal to the column it becomes when
// it scrolls. A partial column made of the seconds since the last
// boundary jumped after every scroll, a single second beside means of
// many. The oldest seconds before the first boundary are not drawn.
func bin(v []float64, end int64, n int) []float64 { return binBy(v, end, n, mean) }

// binPeak is bin for a gauge: each column is the highest sample in it,
// so a short spike is not averaged away, and seconds with no sample
// (NaN) are left out rather than read as zero.
func binPeak(v []float64, end int64, n int) []float64 { return binBy(v, end, n, peak) }

func binBy(v []float64, end int64, n int, agg func([]float64) float64) []float64 {
	if n <= 0 {
		return nil
	}
	if len(v) <= n {
		out := make([]float64, len(v))
		for i := range v {
			out[i] = agg(v[i : i+1])
		}
		return out
	}
	step := stepFor(len(v), n)
	first := end - int64(len(v)) + 1
	i := int(mod(-first, step)) // the first second on a boundary
	var out []float64
	for ; i+step < len(v); i += step {
		out = append(out, agg(v[i:i+step]))
	}
	out = append(out, agg(v[len(v)-step:]))
	return out[max(0, len(out)-n):]
}

// stepFor is the seconds a column covers when len seconds are drawn in
// at most n columns: the smallest divisor of len that fits, so the graph
// always spans the whole window on round boundaries (5 minutes in 50
// columns of 6 s, or 15 of 20 s). Without a divisor near the even split,
// as for a prime span, it is that split rounded up.
func stepFor(length, n int) int {
	even := (length + n - 1) / n
	for d := even; d <= 2*even; d++ {
		if length%d == 0 {
			return d
		}
	}
	return even
}

func mean(v []float64) float64 {
	var sum float64
	for _, x := range v {
		sum += x
	}
	return sum / float64(len(v))
}

// peak is the largest sample, ignoring NaN; zero with none.
func peak(v []float64) float64 {
	var top float64
	for _, x := range v {
		if !math.IsNaN(x) {
			top = max(top, x)
		}
	}
	return top
}

// scaleTop is the scale for drawn values: niceCeil of their peak, but at
// least 1, so one request in a quiet window draws a low column rather
// than a full one. Zero when there is nothing to draw.
func scaleTop(v []float64) float64 {
	top := maxOf(v)
	if top <= 0 {
		return 0
	}
	return niceCeil(max(top, 1))
}

// niceCeil is the scale a graph is drawn to: the smallest round number
// (1, 1.5, 2, 2.5, 3, 4, 5, 6 or 8 times a power of ten) at or above x.
// A scale on round numbers moves only when the data crosses one, where
// the raw peak would move, and the label's width with it, every few
// seconds; the steps are fine enough that a two-row graph loses at most
// a quarter of its height to the rounding.
func niceCeil(x float64) float64 {
	if !(x > 0) {
		return 0
	}
	e := math.Pow(10, math.Floor(math.Log10(x)))
	for _, m := range []float64{1, 1.5, 2, 2.5, 3, 4, 5, 6, 8, 10} {
		if m*e >= x*(1-1e-9) {
			return m * e
		}
	}
	return 10 * e
}

func maxOf(v []float64) float64 {
	var top float64
	for _, x := range v {
		top = max(top, x)
	}
	return top
}

func floorDiv(a int64, b int) int64 {
	q := a / int64(b)
	if a%int64(b) < 0 {
		q--
	}
	return q
}

func mod(a int64, b int) int64 { return a - floorDiv(a, b)*int64(b) }

// percentile estimates a duration percentile over the window from the
// histogram, interpolating within the bucket it falls in; ok is false
// with no completed requests.
func (m *Model) percentile(h *hist, p float64) (ms int64, ok bool) {
	return m.histPercentile(h, p, func(b *stats.BucketExport) []uint32 {
		if b.Hist == nil {
			return nil
		}
		return b.Hist[:]
	})
}

// ttfbPercentile is percentile for time to first byte, over the
// requests that sent one; ok is false with none, or from a daemon too
// old to send the TTFB histogram.
func (m *Model) ttfbPercentile(h *hist, p float64) (ms int64, ok bool) {
	return m.histPercentile(h, p, func(b *stats.BucketExport) []uint32 {
		if b.TTFBHist == nil {
			return nil
		}
		return b.TTFBHist[:]
	})
}

func (m *Model) histPercentile(h *hist, p float64, of func(*stats.BucketExport) []uint32) (ms int64, ok bool) {
	if h == nil || len(m.edges) == 0 {
		return 0, false
	}
	counts := make([]float64, len(m.edges)+1)
	var total float64
	for i := range window {
		b := &h.ring[i]
		if b.Seq <= m.seq-int64(window) || b.Seq > m.seq {
			continue
		}
		for j, c := range of(b) {
			if j < len(counts) {
				counts[j] += float64(c)
				total += float64(c)
			}
		}
	}
	if total == 0 {
		return 0, false
	}
	var run float64
	for j, c := range counts {
		if c > 0 && run+c >= p*total {
			if j >= len(m.edges) {
				return m.edges[len(m.edges)-1], true // past the last edge
			}
			lo := int64(0)
			if j > 0 {
				lo = m.edges[j-1]
			}
			frac := (p*total - run) / c
			return lo + int64(frac*float64(m.edges[j]-lo)), true
		}
		run += c
	}
	return m.edges[len(m.edges)-1], true
}

// ttfb is the mean time to first byte over the window.
func (m *Model) ttfb(h *hist) (time.Duration, bool) {
	if h == nil {
		return 0, false
	}
	var sum, n int64
	for i := range window {
		b := &h.ring[i]
		if b.Seq > m.seq-int64(window) && b.Seq <= m.seq {
			sum += b.TTFBSumMs
			n += int64(b.TTFBN)
		}
	}
	if n == 0 {
		return 0, false
	}
	return time.Duration(sum/n) * time.Millisecond, true
}

// atLimit is the share of the window a key spent at its concurrency
// bound.
func (m *Model) atLimit(h *hist) (float64, bool) {
	if h == nil {
		return 0, false
	}
	var gauged, at int
	for i := range window {
		b := &h.ring[i]
		if b.Seq > m.seq-int64(window) && b.Seq <= m.seq && b.Gauged {
			gauged++
			if b.AtLimit {
				at++
			}
		}
	}
	if gauged == 0 {
		return 0, false
	}
	// A share of the window, not of the seconds the key was busy: a key
	// at its limit for its one burst a minute is not "at limit 100%".
	// Only a daemon younger than the window has fewer seconds to share.
	span := window
	if m.St.StartedMillis > 0 {
		span = min(span, max(int(m.now().Sub(time.UnixMilli(m.St.StartedMillis)).Seconds()), gauged))
	}
	return float64(at) / float64(span), true
}

// refusalReason is the reason behind most of h's refusals in the last n
// seconds. Only the global and key series carry reasons per second.
func (m *Model) refusalReason(h *hist, n int) (string, float64) {
	order := m.St.Stats.RefusalOrder
	counts := make([]float64, len(order))
	for i := range n {
		if b := h.at(m.seq - int64(i)); b != nil && b.Refusals != nil {
			for j, c := range b.Refusals {
				if j < len(counts) {
					counts[j] += float64(c)
				}
			}
		}
	}
	best := -1
	for j, c := range counts {
		if c > 0 && (best < 0 || c > counts[best]) {
			best = j
		}
	}
	if best < 0 {
		return "", 0
	}
	return string(order[best]), counts[best] / float64(n)
}

// dominant is the largest entry of a totals map.
func dominant(m map[string]int64) (string, int64) {
	var best string
	var n int64
	for k, v := range m {
		if v > n || (v == n && k < best) {
			best, n = k, v
		}
	}
	return best, n
}

// finished is the request id among the last to finish, or nil.
func (m *Model) finished(id string) *inflight.Finished {
	for i := range m.St.Recent {
		if m.St.Recent[i].RequestID == id {
			return &m.St.Recent[i]
		}
	}
	return nil
}
