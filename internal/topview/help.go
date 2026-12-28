package topview

import (
	"fmt"

	"mellomting/internal/topview/term"
)

// helpText is the ? page: the keys, and what the figures mean. Every
// window and word a page uses without explaining it belongs here.
var helpText = []struct{ key, text string }{
	{"", "Keys"},
	{"↑↓ j k", "select a row; PgUp PgDn Home End move by a page"},
	{"⏎ / esc", "open the selected row's detail; close it, or clear the filter"},
	{"←→ h l " + pageKeys, "switch page; Tab is the next"},
	{"a", "on Overview, show more Attention lines; ⏎ on one opens what it names"},
	{"s", "next sort order"},
	{"d", "on Usage, next of keys, models and backends"},
	{"f", "on Requests, those in flight or the last to finish"},
	{"v F =", "on Logs: which records (access lines start hidden); follow the newest; only the selected request's"},
	{"w", "on Usage, totals by name or a row per day; a day's detail splits it by d"},
	{"/", "filter rows by name"},
	{"r", "redact: mask addresses, key and connector names"},
	{"p", "pause; the data stops, the keys still work"},
	{"q", "quit"},
	{"", ""},
	{"", "Windows"},
	{"…/s", "mean of the last 10 seconds"},
	{"…/MIN", "count over the last minute"},
	{"5m", "P50, TTFB, AT LIMIT, the graphs and the \"5m:\" lines cover the last five minutes"},
	{"Usage", "the accounting log: the last hour, 24 hours and 7 days, and 31 days by day"},
	{"NO USAGE", "requests whose backend reported no token counts; charged the reservation"},
	{"", ""},
	{"", "Words"},
	{"completed", "finished without an error"},
	{"failed", "ended in an error from or on the way to the backend, or the backend broke its stream; a client hanging up is not counted"},
	{"refused", "turned away by a limit before reaching a backend"},
	{"retries", "attempts after a request's first, before any byte reached the client; counted on the backend that answered"},
	{"rescued", "requests that completed only because a retry did"},
	{"p50 p95 p99", "half, 95 and 99 in 100 requests took at most this long"},
	{"tok/s", "prompt and output tokens together"},
	{"TOKENS", "on Usage, tokens charged: input and output, or the reservation"},
	{"CACHED", "input tokens the backend took from its prefix cache"},
	{"REASONING", "output tokens a reasoning model spent thinking"},
	{"· ◦ •", "brighter dots mean more request activity or bytes per second; each row shows its own traffic"},
	{"TTFB", "from the request's arrival to its first byte back, queueing included"},
	{"AT LIMIT", "share of the window the key spent at concurrent_requests"},
	{"QUOTA", "tokens used of tokens_per_hour this hour"},
	{"queued", "waiting for a free slot on its backend (edge queue)"},
	{"waiting", "sent to the backend; no first byte yet"},
	{"cooldown", "a model is not routed to a backend for the time shown, after failures"},
	{"KV", "the engine's KV cache in use; ↑↓ its trend over a minute, ! preempting requests"},
	{"HIT", "prompt tokens the engine found in its prefix cache, over the last minute"},
	{"SLOTS", "requests admitted to a backend of its max_concurrency"},
	{"DECODE", "tokens a second the engine generated, a mean decaying over a minute; a model's row is its share of its backends'"},
	{"PREFILL", "prompt tokens a second the engine processed, likewise; – when it counts none"},
	{"≈", "the engine counts no tokens (Ollama): output the edge counted as each request ended"},
	{"10s 1m", "on tokens, means decaying over that time, as load averages do, so a burst fades rather than drops out"},
	{"peak", "the highest 10-second mean in the window; engines are read every few seconds"},
	{"per stream", "a streamed request's output tokens over the time after its first byte"},
	{"STATE", "the one thing most worth knowing: cooldown, connector state, failures, preempting, N queued at the edge, N waiting in the engine, full, else ok"},
	{"GPU", "the host's GPUs by count and model, cut to fit; the detail has the name whole"},
	{"BUSY TEMP", "their mean busy and the hottest; amber from 83°C until below 80, ! when one has its clocks held down (marked 30s) or ECC errors, ∘ when shared with the host's other backends"},
	{"PWR", "the power the host's GPUs draw together"},
	{"gpu held", "in STATE, only in place of ok: a GPU's clocks are held down; gpu ecc, it has uncorrected ECC errors"},
	{"host", "a machine running one or more backends (connectors say which); a row of its own when it runs several"},
	{"⇄ ∘", "an attached connector; a backend shared by several models, its figures the whole backend's"},
	{"×2", "a model folded onto one line for want of room: its backends' slots together, failures, cooldowns and busy backends summed"},
	{"↑N", "the top of a graph's scale"},
}

// helpPages splits the help into pages that fit h rows: one on a tall
// terminal, else at the section breaks, as many sections a page as fit,
// and within a section taller than the page.
func helpPages(h int) [][]int {
	var sections [][]int
	cur := []int{}
	for i, l := range helpText {
		if l.key == "" && l.text == "" {
			sections = append(sections, cur)
			cur = []int{}
			continue
		}
		cur = append(cur, i)
	}
	sections = append(sections, cur)
	rows := max(h-2, 1)
	var pages [][]int
	var page []int
	for _, sec := range sections {
		if len(page) > 0 && len(page)+1+len(sec) > rows {
			pages = append(pages, page)
			page = nil
		}
		if len(page) > 0 {
			page = append(page, -1) // a blank line between sections
		}
		for len(sec) > rows { // the page is empty, or sec would have fitted
			pages = append(pages, sec[:rows])
			sec = sec[rows:]
		}
		page = append(page, sec...)
	}
	return append(pages, page)
}

// help draws the ? page over the whole frame.
func (f *frame) help() {
	pages := helpPages(f.h)
	p := min(f.ui.Help, len(pages)) - 1
	title := "Help · any key closes"
	if len(pages) > 1 {
		title = fmt.Sprintf("Help %d/%d · ⏎ next page · any other key closes", p+1, len(pages))
	}
	f.s.Fill(0, 0, f.w, f.h, ' ', term.Style{})
	f.box(0, 0, f.w, f.h, title)
	kw := 0
	for _, l := range helpText {
		kw = max(kw, term.Width(l.key))
	}
	y := 1
	for _, i := range pages[p] {
		l := struct{ key, text string }{}
		if i >= 0 {
			l = helpText[i]
		}
		if y >= f.h-1 {
			break
		}
		switch {
		case l.key == "" && l.text != "":
			f.put(2, y, f.w-4, l.text, headSt, false)
		case l.key != "":
			f.put(2, y, kw, l.key, term.Style{Bold: true}, false)
			f.put(4+kw, y, f.w-6-kw, l.text, term.Style{}, false)
		}
		y++
	}
}
