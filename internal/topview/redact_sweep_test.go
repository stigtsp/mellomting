package topview

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"mellomting/internal/adminapi"
	"mellomting/internal/stats"
	"mellomting/internal/topview/sim"
)

// sensitive is every identifying string the simulator puts on screen:
// key ids and names, the agent key's namespace and attachments, and
// client addresses.
var sensitive = []string{
	"k-agents", "coding_agents", "k-index", "doc_indexer", "k-batch", "batch_jobs", "k-ops", "dashboard",
	"k-lab", "notebooks", "k-agent", "lab", "agent-lab-3", "agent-lab-6", "agent-lab",
	"192.0.2.10", "198.51.100.7", "2001:db8::17", "192.0.2.44", "198.51.100.23", "203.0.113.50", "203.0.113.24",
}

// screens draws every page, every row's detail, every mode and the help
// with ui as given, and returns what they showed.
func screens(t *testing.T, m *Model, base UIState) []string {
	t.Helper()
	var out []string
	draw := func(ui UIState) { out = append(out, Frame(m, ui, 140, 50).String(), Frame(m, ui, 80, 24).String()) }
	for v := Overview; v < numViews; v++ {
		modes := []func(*UIState){func(*UIState) {}}
		switch v {
		case Usage:
			modes = append(modes, func(u *UIState) { u.UsageDays = true })
			for d := range len(usageDims) {
				modes = append(modes, func(u *UIState) { u.UsageDim = d }, func(u *UIState) { u.UsageDays, u.UsageDim = true, d })
			}
		case Requests:
			modes = append(modes, func(u *UIState) { u.Finished = true })
		case Logs:
			modes = append(modes, func(u *UIState) { u.LogLevel = 0 })
		}
		for _, mode := range modes {
			ui := base
			ui.View = v
			mode(&ui)
			draw(ui)
			// Every row's detail, or forty spread across a long list:
			// the Logs page's access lines differ only in their values.
			rows := viewRows(m, &ui)
			if len(rows) > 40 {
				spread := make([]row, 0, 40)
				for i := range 40 {
					spread = append(spread, rows[i*(len(rows)-1)/39])
				}
				rows = spread
			}
			for _, r := range rows {
				d := ui
				d.Sel[v], d.Detail, d.LogFollow = r.id, true, false
				out = append(out, Frame(m, d, 140, 50).String())
				// The same detail once a filter hides its row: the
				// "no longer listed" line names the row by its id.
				d.Filter = "\x00no-row-matches"
				out = append(out, Frame(m, d, 140, 50).String())
			}
		}
	}
	ui := base
	for p := 1; p <= len(helpPages(24)); p++ {
		ui.Help = p
		draw(ui)
	}
	return out
}

func wordRe(s string) *regexp.Regexp {
	return regexp.MustCompile(`(^|[^A-Za-z0-9_.@-])` + regexp.QuoteMeta(s) + `($|[^A-Za-z0-9_.@-])`)
}

// With redaction on, no page, detail or mode shows an identifying name
// or address.
func TestRedactionSweep(t *testing.T) {
	m, _ := simModel(t)
	m.SetUsage(writeUsage(t, []string{
		usageLine(simStart.Add(-30*60e9), "k-agents", "chat-large", "agent-lab-6", 100),
		usageLine(simStart.Add(-90*60e9), "k-index", "lab/chat-large", "agent-lab-3", 50),
		usageLine(simStart.Add(-3*24*3600e9), "k-retired", "chat-fast", "auto-gpu1-aaaaaaaaaaaa", 7),
		// An agent key revoked before top started: nothing but its
		// usage names it.
		usageLine(simStart.Add(-2*24*3600e9), "k-gone", "gone/chat", "agent-gone-4", 9),
	}), "")
	// Sites the simulation does not reach by itself: a key near its
	// hourly quota, a namespaced model in flight.
	m.St.Keys[0].TokensPerHour, m.St.Keys[0].HourUsed = 1000, 950
	m.St.Requests[0].Model = "lab/chat-large"
	ui := NewUI(Options{Redact: true})
	leaks := map[string]bool{}
	for _, s := range screens(t, m, ui) {
		for _, l := range strings.Split(s, "\n") {
			for _, name := range append(sensitive, "k-retired", "k-gone", "gone", "agent-gone") {
				if wordRe(name).MatchString(l) {
					leaks[strings.TrimSpace(l)] = true
				}
			}
		}
	}
	var plain strings.Builder
	Plain(&plain, m.St, Options{Redact: true, Loc: time.UTC})
	for _, l := range strings.Split(plain.String(), "\n") {
		for _, name := range sensitive {
			if wordRe(name).MatchString(l) {
				leaks["plain: "+l] = true
			}
		}
	}
	for l := range leaks {
		t.Errorf("shown with redaction on: %s", l)
	}
}

// Redaction masks names where they are names, not every word that
// happens to match one: a server named like a key, and a key named like
// a word in the log, stay readable where they are not the key.
func TestRedactionIsSpecific(t *testing.T) {
	s := sim.New(42, simStart, nil)
	st := s.Snapshot(0)
	st.Keys = append(st.Keys, adminapi.KeyInfo{ID: "k-gpu1", Name: "gpu1"}, adminapi.KeyInfo{ID: "k-ready", Name: "ready"})
	m := NewModel(time.UTC)
	m.Apply(st)
	next, _ := s.Stats(t.Context(), m.Since(), m.LogsAfter())
	next.Keys = st.Keys
	m.Apply(next)
	ui := NewUI(Options{Redact: true})
	ui.View = Servers
	if out := Frame(m, ui, 140, 50).String(); !wordRe("gpu1").MatchString(out) || !wordRe("ollama1").MatchString(out) {
		t.Fatalf("a configured server masked for sharing a key's name:\n%s", out)
	}
	ui.View = Keys
	if out := Frame(m, ui, 140, 50).String(); wordRe("gpu1").MatchString(out) || wordRe("ready").MatchString(out) {
		t.Fatalf("a key name shown on Keys:\n%s", out)
	}
	ui.View = Logs
	if out := Frame(m, ui, 140, 50).String(); !strings.Contains(out, "mellomting ready") {
		t.Fatalf("a log message masked for a word that is a key's name:\n%s", out)
	}
	var plain strings.Builder
	Plain(&plain, m.St, Options{Redact: true, Loc: time.UTC})
	if !wordRe("gpu1").MatchString(plain.String()) {
		t.Fatalf("a configured server masked in plain output:\n%s", plain.String())
	}
	// The folded series of keys beyond the bound is no one's name.
	m.redact = true
	if got := m.nameT(stats.OtherID); got != stats.OtherID {
		t.Fatalf("the (other) key shown as %q", got)
	}
	ui.View, ui.Help = Keys, 1
	if out := Frame(m, ui, 140, 50).String(); !strings.Contains(out, "s ") || strings.ContainsRune(out, MaskRune) {
		t.Fatalf("help masked:\n%s", out)
	}
}
