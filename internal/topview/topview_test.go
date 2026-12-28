package topview

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"mellomting/internal/inflight"
	"mellomting/internal/logging"
	"mellomting/internal/stats"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"mellomting/internal/adminapi"
	"mellomting/internal/topview/sim"
	"mellomting/internal/topview/term"
	"mellomting/internal/usagehist"
)

var update = flag.Bool("update", false, "rewrite golden frames")

var simStart = time.Date(2026, 11, 18, 13, 23, 34, 0, time.UTC)

func simModel(t *testing.T) (*Model, adminapi.Stats) {
	t.Helper()
	s := sim.New(42, simStart, nil)
	st := s.Snapshot(0)
	m := NewModel(time.UTC)
	if m.Apply(st) {
		t.Fatal("first apply reported a reset")
	}
	// The log comes a page a poll, as from the daemon.
	for {
		next, _ := s.Stats(context.Background(), m.Since(), m.LogsAfter())
		if m.Apply(next) {
			t.Fatal("a log poll reported a reset")
		}
		if len(next.Logs) == 0 {
			break
		}
	}
	return m, st
}

func lines(s *term.Screen) []string { return strings.Split(strings.TrimRight(s.String(), "\n"), "\n") }

func TestGoldenFrames(t *testing.T) {
	m, _ := simModel(t)
	m.activityEnabled = true
	for _, size := range [][2]int{{120, 40}, {80, 24}} {
		for v := range numViews {
			ui := NewUI(Options{})
			ui.View = v
			if v == Keys {
				ui.Detail = true // the detail box, on the selected (first) key
			}
			got := Frame(m, ui, size[0], size[1]).String()
			name := filepath.Join("testdata", strings.ToLower(v.String())+"_"+itoa(size[0])+"x"+itoa(size[1])+".golden")
			if *update {
				os.MkdirAll("testdata", 0o755)
				os.WriteFile(name, []byte(got), 0o644)
				continue
			}
			want, err := os.ReadFile(name)
			if err != nil {
				t.Fatalf("%s: %v (run with -update after checking the frame)", name, err)
			}
			if got != string(want) {
				t.Errorf("%s differs:\n%s", name, got)
			}
		}
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func usageLine(at time.Time, key, model, backend string, charged int64) string {
	return fmt.Sprintf(`{"time":%q,"key_id":%q,"model":%q,"backend":%q,"input_tokens":%d,"output_tokens":0,"usage_status":"exact","charged_tokens":%d}`+"\n",
		at.Format(time.RFC3339Nano), key, model, backend, charged, charged)
}

func writeUsage(t *testing.T, lines []string) *usagehist.History {
	t.Helper()
	p := filepath.Join(t.TempDir(), "usage.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	h, err := usagehist.OpenIn(p, simStart, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestStartsOnOverview(t *testing.T) {
	m, _ := simModel(t)
	ui := NewUI(Options{})
	if ui.View != Overview {
		t.Fatalf("starts on %v", ui.View)
	}
	out := Frame(m, ui, 120, 40).String()
	for _, want := range []string{"Attention", "coding_agents", "connector-lab-6"} {
		if !strings.Contains(out, want) {
			t.Errorf("overview lacks %q", want)
		}
	}
}

func TestOverviewLiveRequest(t *testing.T) {
	m, _ := simModel(t)
	m.St.Requests = m.St.Requests[:1]
	r := &m.St.Requests[0]
	r.Phase = inflight.PhaseStreaming
	r.BytesOut = 96800
	r.UserAgent = "claude-cli/2.1.335 (external)"
	out := Frame(m, NewUI(Options{}), 145, 40).String()
	_, live, ok := strings.Cut(out, "Live · 1 in flight")
	if !ok {
		t.Fatal("missing live request count")
	}
	if strings.Contains(live, "IN PHASE") {
		t.Error("overview includes time in phase")
	}
	for _, want := range []string{"BYTES OUT", "97 KB", "USER AGENT", "claude-cli/2.1.335"} {
		if !strings.Contains(live, want) {
			t.Errorf("live requests lack %q:\n%s", want, live)
		}
	}
}

// The screenshot's two blind spots read as the first things to look at.
func TestAttentionRanking(t *testing.T) {
	m, st := simModel(t)
	st.Global.Accounting.Dropped = 12
	m.St = st
	got := attention(m)
	if len(got) < 4 {
		t.Fatalf("attention %q", texts(got))
	}
	order := []string{"accounting dropped 12", "gpu2: embed-small in cooldown", "coding_agents refused", "connector-lab-6 vLLM queueing"}
	at := 0
	for _, a := range got {
		if at < len(order) && strings.Contains(a.text, order[at]) {
			at++
		}
	}
	if at != len(order) {
		t.Fatalf("attention order %q, want %q in that order", texts(got), order)
	}
	if !strings.Contains(texts(got)[2], "concurrent_requests (8)") {
		t.Errorf("the refusal does not name its limit: %q", texts(got)[2])
	}

	quiet := NewModel(time.UTC)
	quiet.Apply(adminapi.Stats{NowMillis: simStart.UnixMilli(), StartedMillis: 1})
	if a := attention(quiet); len(a) != 1 || a[0].text != "nothing held back" {
		t.Fatalf("quiet attention %q", texts(a))
	}
}

func texts(a []attn) []string {
	var out []string
	for _, x := range a {
		out = append(out, x.text)
	}
	return out
}

func TestSelectionFollowsID(t *testing.T) {
	m, st := simModel(t)
	ui := NewUI(Options{})
	ui.View = Keys
	rows := viewRows(m, &ui)
	ui.Sel[Keys] = rows[1].id
	chosen := rows[1].id
	// Reverse the sort: the chosen key moves, the selection stays on it.
	ui.Sort[Keys] = len(sortModes[Keys]) - 1
	m.Apply(st)
	after := viewRows(m, &ui)
	if after[selIndex(after, ui.Sel[Keys])].id != chosen {
		t.Fatalf("selection lost: %q", ui.Sel[Keys])
	}
	ui.handle(term.Key{Code: term.Down}, m)
	if ui.Sel[Keys] == chosen {
		t.Fatal("down did not move")
	}
	ui.handle(term.Key{Code: term.Home}, m)
	if ui.Sel[Keys] != after[0].id {
		t.Fatal("home did not go to the first row")
	}
	out := Frame(m, ui, 120, 40).String()
	if !strings.Contains(out, "▶") {
		t.Fatal("no selection marker")
	}
}

func TestFilterAndSort(t *testing.T) {
	m, _ := simModel(t)
	ui := NewUI(Options{})
	ui.View = Keys
	for _, k := range []term.Key{{Code: term.Rune, Rune: '/'}, {Code: term.Rune, Rune: 'd'}, {Code: term.Rune, Rune: 'o'}, {Code: term.Enter}} {
		ui.handle(k, m)
	}
	rows := viewRows(m, &ui)
	if len(rows) != 1 || rows[0].name != "doc_indexer" {
		t.Fatalf("filtered rows %v", rowNames(rows))
	}
	ui.handle(term.Key{Code: term.Esc}, m)
	if ui.Filter != "" {
		t.Fatal("esc did not clear the filter")
	}
	ui.Sort[Keys] = sortIndex(Keys, "name")
	rows = viewRows(m, &ui)
	for i := 1; i < len(rows); i++ {
		if rows[i-1].name > rows[i].name {
			t.Fatalf("not sorted by name: %v", rowNames(rows))
		}
	}
	before := ui.Sort[Keys]
	ui.handle(term.Key{Code: term.Rune, Rune: 's'}, m)
	if ui.Sort[Keys] == before {
		t.Fatal("s did not change the sort")
	}
}

func sortIndex(v View, name string) int {
	for i, n := range sortModes[v] {
		if n == name {
			return i
		}
	}
	return 0
}

func rowNames(rows []row) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r.name)
	}
	return out
}

func TestRedactStableLabels(t *testing.T) {
	a := Addrs("from 192.0.2.10:4431 via [2001:db8::17]:443")
	if strings.Contains(a, "192.0.2") || strings.Contains(a, "2001:db8") {
		t.Fatalf("address survived: %q", a)
	}
	if a != "from 1░░░░░░░░░:4431 via [2░░░░░░░░░░░]:443" {
		t.Fatalf("Addrs = %q", a)
	}
	if got := Addrs("version 1.2.3 and 999.1.1.1 and a::b::c"); got != "version 1.2.3 and 999.1.1.1 and a::b::c" {
		t.Fatalf("non-addresses rewritten: %q", got)
	}
	m, _ := simModel(t)
	ui := NewUI(Options{Redact: true})
	ui.View = Requests
	out := Frame(m, ui, 160, 50).String()
	if strings.Contains(out, "192.0.2.") || strings.Contains(out, "198.51.100.") || strings.Contains(out, "2001:db8") || strings.Contains(out, "203.0.113") {
		t.Fatalf("redacted frame shows an address:\n%s", out)
	}
	if !strings.Contains(out, "REDACTED") || !strings.ContainsRune(out, MaskRune) {
		t.Fatal("no REDACTED marker or masks")
	}
}

// Redaction hides who a key is: its id, name and connector namespace, on
// every view, the namespace inside a model name included.
func TestRedactKeyNames(t *testing.T) {
	r := NewRedactor()
	r.Learn([]adminapi.KeyInfo{{ID: "k1", Name: "alice"}, {ID: "k2", Name: "lab-key", Connector: "lab"}}, nil)
	r.Key("ops-2")
	if got := r.Server("connector-ops-2") + " " + r.Server("connector-ops-2-9") + " " + r.Server("gpu1"); got != Mask("connector-ops-2")+" "+Mask("connector-ops-2-9")+" gpu1" {
		t.Fatalf("connector of a name ending in digits: %q", got)
	}
	if got := r.Model("lab/llama") + " " + r.Model("alice/llama") + " " + r.Model("llama"); got != "l░░/llama alice/llama llama" {
		t.Fatalf("Model = %q", got)
	}
	if got := r.Scan("alice refused by k1; lab/llama on lab-key; alicex stays; connector-lab-key-3 and connector-lab-key gone"); got != "a░░░░ refused by k░; l░░/llama on l░░░░░░; alicex stays; "+Mask("connector-lab-key-3")+" and "+Mask("connector-lab-key")+" gone" {
		t.Fatalf("Scan = %q", got)
	}
	m, st := simModel(t)
	for i, view := range []View{Overview, Keys, Models, Servers, Requests, Usage, Usage, Usage} {
		ui := NewUI(Options{Redact: true})
		ui.View = view
		ui.UsageDim = max(0, i-5) // keys, models, servers
		out := Frame(m, ui, 200, 60).String()
		words := map[string]bool{}
		for _, w := range word.FindAllString(out, -1) {
			words[w] = true
		}
		for _, k := range st.Keys {
			for _, s := range []string{k.ID, k.Name, k.Connector} {
				if s != "" && words[s] {
					t.Errorf("view %v shows key %q under --redact", view, s)
				}
			}
		}
		for _, a := range st.Connectors {
			if words[a.Name] || words["connector-"+a.KeyName] {
				t.Errorf("view %v shows connector %q under --redact", view, a.Name)
			}
		}
	}
}

func TestTooSmall(t *testing.T) {
	m, _ := simModel(t)
	out := Frame(m, NewUI(Options{}), 60, 20).String()
	if !strings.Contains(out, "too small") {
		t.Fatalf("frame %q", out)
	}
}

func TestResizeRelayout(t *testing.T) {
	m, _ := simModel(t)
	for _, size := range [][2]int{{80, 24}, {120, 40}, {97, 31}, {200, 60}} {
		w, h := size[0], size[1]
		for v := range numViews {
			for _, detail := range []bool{false, true} {
				ui := NewUI(Options{})
				ui.View, ui.Detail = v, detail
				s := Frame(m, ui, w, h)
				ls := lines(s)
				for i, l := range ls {
					if term.Width(l) > w {
						t.Fatalf("%v %dx%d line %d is %d wide", v, w, h, i, term.Width(l))
					}
				}
				if len(ls) != h || !strings.HasSuffix(ls[h-1], "╯") || !strings.Contains(ls[h-1], "q quit") {
					t.Fatalf("%v %dx%d detail=%v: bottom border %q", v, w, h, detail, ls[len(ls)-1])
				}
			}
		}
	}
}

// poll reads the daemon once into m.
func poll(ctx context.Context, src Source, m *Model) {
	st, err := src.Stats(ctx, m.Since(), m.LogsAfter())
	if err != nil {
		m.Fail(err)
		return
	}
	m.Apply(st)
}

type stubSource struct {
	replies []adminapi.Stats
	errs    []error
	since   []int64
}

func (s *stubSource) Stats(_ context.Context, since, _ int64) (adminapi.Stats, error) {
	s.since = append(s.since, since)
	i := len(s.since) - 1
	if i < len(s.errs) && s.errs[i] != nil {
		return adminapi.Stats{}, s.errs[i]
	}
	return s.replies[min(i, len(s.replies)-1)], nil
}

func TestSeqResetRefetches(t *testing.T) {
	first := sim.New(1, simStart, nil).Snapshot(0)
	lower := first
	lower.Stats.Seq -= 100
	restarted := sim.New(1, simStart.Add(time.Minute), nil).Snapshot(0)
	restarted.StartedMillis += 5000
	src := &stubSource{replies: []adminapi.Stats{first, lower, first, restarted, restarted}}
	m := NewModel(time.UTC)
	ctx := context.Background()
	for range 5 {
		poll(ctx, src, m)
	}
	want := []int64{0, first.Stats.Seq, 0, first.Stats.Seq, 0}
	for i, s := range src.since {
		if s != want[i] {
			t.Fatalf("since sequence %v, want %v", src.since, want)
		}
	}
}

func TestDisconnectBanner(t *testing.T) {
	first := sim.New(1, simStart, nil).Snapshot(0)
	src := &stubSource{replies: []adminapi.Stats{first}, errs: []error{nil, errors.New("dial unix /run/mellomting/admin.sock: connect: connection refused")}}
	m := NewModel(time.UTC)
	ctx := context.Background()
	poll(ctx, src, m)
	poll(ctx, src, m)
	out := Frame(m, NewUI(Options{}), 120, 40).String()
	if !strings.Contains(out, "disconnected") || !strings.Contains(out, "coding_agents") {
		t.Fatalf("banner or last data missing:\n%s", out)
	}
	if strings.Contains(out, "/run/mellomting") {
		t.Fatal("banner shows the error text verbatim")
	}
	poll(ctx, src, m)
	if len(src.since) != 3 || src.since[2] != first.Stats.Seq {
		t.Fatalf("did not retry from the last seq: %v", src.since)
	}
	if strings.Contains(Frame(m, NewUI(Options{}), 120, 40).String(), "disconnected") {
		t.Fatal("banner stayed after reconnecting")
	}
}

func TestPlainNoEscapes(t *testing.T) {
	_, st := simModel(t)
	st.Requests[0].UserAgent = "evil\x1b[31m/1.0"
	st.Keys[0].Name = "key\x1b]0;pwned\x07name"
	var b bytes.Buffer
	Plain(&b, st, Options{Redact: true})
	out := b.String()
	if strings.ContainsRune(out, 0x1b) || strings.ContainsRune(out, 0x07) {
		t.Fatalf("escape in plain output: %q", out)
	}
	for _, want := range []string{"evil/1.0", "c░░░░░░░░░░░░", Mask("connector-lab-6"), "REQUESTS"} {
		if !strings.Contains(out, want) {
			t.Errorf("plain output lacks %q", want)
		}
	}
	for _, leak := range []string{"coding_agents", "connector-lab-6"} {
		if strings.Contains(out, leak) {
			t.Errorf("plain --redact shows %q", leak)
		}
	}
	if strings.Contains(out, "192.0.2.") {
		t.Fatal("plain --redact shows an address")
	}
}

func TestUsageMapsBackendsToServers(t *testing.T) {
	m, _ := simModel(t)
	h := writeUsage(t, []string{
		usageLine(simStart.Add(-time.Hour), "k-agents", "chat-fast", "auto-gpu1-aaaaaaaaaaaa", 100),
		usageLine(simStart.Add(-time.Hour), "k-agents", "chat-large", "auto-gpu1-bbbbbbbbbbbb", 50),
		usageLine(simStart.Add(-2*time.Hour), "k-index", "chat-large", "connector-lab-6", 7),
	})
	m.SetUsage(h, "")
	ui := NewUI(Options{})
	ui.View = Usage
	ui.UsageDim = 2
	rows := viewRows(m, &ui)
	if len(rows) != 2 || rows[0].name != "gpu1" || rows[1].name != "connector-lab" {
		t.Fatalf("usage rows %v", rowNames(rows))
	}
	ui.UsageDim = 0
	rows = viewRows(m, &ui)
	if rows[0].name != "coding_agents" {
		t.Fatalf("key id not resolved to its name: %v", rowNames(rows))
	}
	// The key's detail splits its 150 tokens by model (100 and 50) and
	// by server, the generated backends folded into one.
	ui.Sel[Usage], ui.Detail = rows[0].id, true
	out := Frame(m, ui, 120, 40).String()
	for _, want := range []string{"models 7d     chat-fast 67% · chat-large 33%", "backends 7d   gpu1 100%"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
	ui.UsageDim, ui.Sel[Usage], ui.Redact = 2, "connector-lab", true
	if out := Frame(m, ui, 120, 40).String(); !strings.Contains(out, "keys 7d") || strings.Contains(out, "doc_indexer") {
		t.Fatalf("server detail's key split missing or not redacted:\n%s", out)
	}
}

// hangingSource never answers until ctx ends, like a stuck daemon.
type hangingSource struct{ calls chan struct{} }

func (h hangingSource) Stats(ctx context.Context, _, _ int64) (adminapi.Stats, error) {
	h.calls <- struct{}{}
	<-ctx.Done()
	return adminapi.Stats{}, ctx.Err()
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// A key press redraws at once even while the daemon does not answer,
// and q quits.
func TestRunInputIndependentOfPoll(t *testing.T) {
	inR, inW := io.Pipe()
	out := &syncBuf{}
	src := hangingSource{calls: make(chan struct{}, 4)}
	done := make(chan error, 1)
	go func() {
		done <- Run(context.Background(), src, term.FakeSession(out, 100, 30), Options{In: inR, Interval: time.Hour})
	}()
	<-src.calls // the poll is now stuck
	inW.Write([]byte("2"))
	deadline := time.After(2 * time.Second)
	for !strings.Contains(out.String(), "Keys ·") {
		select {
		case <-deadline:
			t.Fatal("the key press did not redraw while the poll hung")
		case <-time.After(5 * time.Millisecond):
		}
	}
	inW.Write([]byte("q"))
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("q did not quit")
	}
}

func TestRunTerminalInputEnds(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   io.Reader
		want error
	}{
		{"terminal closed", strings.NewReader(""), io.EOF},
		{"terminal error", iotest.ErrReader(syscall.EIO), syscall.EIO},
		{"quit after interrupted read", io.MultiReader(&interruptedOnce{}, strings.NewReader("q")), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			err := Run(ctx, hangingSource{make(chan struct{}, 1)}, term.FakeSession(io.Discard, 90, 24), Options{In: tc.in})
			if !errors.Is(err, tc.want) || ctx.Err() != nil {
				t.Fatalf("Run returned %v, context %v; want %v", err, ctx.Err(), tc.want)
			}
		})
	}
}

type interruptedOnce struct{ interrupted bool }

func (r *interruptedOnce) Read([]byte) (int, error) {
	if r.interrupted {
		return 0, io.EOF
	}
	r.interrupted = true
	return 0, syscall.EINTR
}

// Colour on a terminal marks headings and attention only; the tables
// carry none, so they still align.
func TestPlainColorIsSparing(t *testing.T) {
	_, st := simModel(t)
	var b bytes.Buffer
	Plain(&b, st, Options{Color: true})
	out := b.String()
	if !strings.Contains(out, "\x1b[1mATTENTION\x1b[0m") || !strings.Contains(out, "\x1b[38;5;203m●") {
		t.Fatalf("no colour on headings or attention:\n%q", out)
	}
	tables := out[strings.Index(out, "KEYS"):]
	// The KEYS heading's reset, then BACKENDS, MODELS and REQUESTS.
	if strings.Count(tables, "\x1b[") != 1+2*3 {
		t.Fatalf("colour inside tables:\n%q", tables)
	}
}

// Bins sit on the clock: a second later the old columns are unchanged
// and only the newest moves, so the graph scrolls rather than shimmers.
func TestBinAligned(t *testing.T) {
	series := func(end int64) []float64 { // value at second t is t%7
		out := make([]float64, 300)
		for i := range out {
			out[i] = float64((end - 299 + int64(i)) % 7)
		}
		return out
	}
	a, b, c := bin(series(1003), 1003, 60), bin(series(1004), 1004, 60), bin(series(1005), 1005, 60)
	if len(a) != 60 || len(b) != 60 || len(c) != 60 {
		t.Fatalf("lengths %d %d %d", len(a), len(b), len(c))
	}
	// Within a bin only the newest column moves; crossing into the next
	// shifts every column left by one.
	if !slices.Equal(a[:59], b[:59]) || a[59] == b[59] {
		t.Fatalf("old columns moved:\n%v\n%v", a, b)
	}
	if !slices.Equal(b[1:], c[:59]) {
		t.Fatalf("not scrolled:\n%v\n%v", b, c)
	}
	if got := bin([]float64{1, 3, 5, 7}, 3, 2); !slices.Equal(got, []float64{2, 6}) {
		t.Fatalf("bin = %v", got)
	}
	if got := bin([]float64{1, 2, 3}, 2, 9); len(got) != 3 {
		t.Fatalf("short input rebinned: %v", got)
	}
}

func TestNiceCeil(t *testing.T) {
	for in, want := range map[float64]float64{0: 0, 0.07: 0.08, 1: 1, 1.01: 1.5, 68: 80, 51: 60, 101: 150, 2400: 2500, 9000: 10000} {
		if got := niceCeil(in); math.Abs(got-want) > 1e-9*want {
			t.Errorf("niceCeil(%v) = %v, want %v", in, got, want)
		}
	}
}

// AT LIMIT is a share of the five minutes: 15 seconds at the limit in a
// 30-second burst is 5%, not 50%, once the daemon has run that long; a
// daemon up for one minute shares out that minute.
func TestAtLimitShareOfWindow(t *testing.T) {
	m := NewModel(time.UTC)
	m.seq = 1000
	h := &hist{}
	for i := range int64(30) {
		b := &h.ring[(m.seq-i)%int64(window)]
		*b = stats.BucketExport{Seq: m.seq - i, Gauged: true, AtLimit: i < 15}
	}
	now := time.Unix(1_000_000, 0)
	m.St.NowMillis = now.UnixMilli()
	m.St.StartedMillis = now.Add(-time.Hour).UnixMilli()
	if f, ok := m.atLimit(h); !ok || math.Abs(f-0.05) > 1e-9 {
		t.Fatalf("an hour up: atLimit = %v, %v; want 0.05", f, ok)
	}
	m.St.StartedMillis = now.Add(-time.Minute).UnixMilli()
	if f, _ := m.atLimit(h); math.Abs(f-0.25) > 1e-9 {
		t.Fatalf("a minute up: atLimit = %v; want 0.25", f)
	}
}

// ? opens help over the page, any key closes it, and the hint for it
// survives the narrowest terminal.
func TestHelp(t *testing.T) {
	m, _ := simModel(t)
	ui := NewUI(Options{})
	ui.View = Keys
	if !strings.Contains(Frame(m, ui, 80, 24).String(), "? help") {
		t.Fatal("no ? help hint at 80 columns")
	}
	ui.handle(term.Key{Code: term.Rune, Rune: '?'}, m)
	ui.Height = 40
	var out string
	for range helpPages(40) {
		out += Frame(m, ui, 120, 40).String()
		ui.handle(term.Key{Code: term.Enter}, m)
	}
	ui.Help = 1
	for _, want := range []string{"Help", "mean of the last 10 seconds", "AT LIMIT", "cooldown", "rescued"} {
		if !strings.Contains(out, want) {
			t.Errorf("help lacks %q", want)
		}
	}
	// 24 rows take several pages: Enter turns to the second, with the words.
	ui.Height = 24
	ui.handle(term.Key{Code: term.Enter}, m)
	if out := Frame(m, ui, 80, 24).String(); ui.Help != 2 || !strings.Contains(out, fmt.Sprintf("Help 2/%d", len(helpPages(24)))) || !strings.Contains(out, "refused") {
		t.Fatalf("second page %d:\n%s", ui.Help, out)
	}
	ui.handle(term.Key{Code: term.Rune, Rune: 'q'}, m)
	if ui.Help > 0 || ui.Quit {
		t.Fatalf("a key on the help page should only close it: help %v quit %v", ui.Help, ui.Quit)
	}
}

// Usage sorts by any window and switches dimension with d, and its first
// column names the dimension.
func TestUsageSortAndDimension(t *testing.T) {
	m, _ := simModel(t)
	m.SetUsage(writeUsage(t, []string{
		`{"time":"` + simStart.Add(-30*time.Minute).Format(time.RFC3339) + `","key_id":"k-a","model":"m1","backend":"b","charged_tokens":10}` + "\n",
		`{"time":"` + simStart.Add(-48*time.Hour).Format(time.RFC3339) + `","key_id":"k-b","model":"m1","backend":"b","charged_tokens":100}` + "\n",
	}), "")
	ui := NewUI(Options{})
	ui.View = Usage
	first := func() string { return viewRows(m, &ui)[0].id }
	if first() != "k-b" {
		t.Fatalf("by 7 days: first %q", first())
	}
	ui.handle(term.Key{Code: term.Rune, Rune: 's'}, m) // 24h
	ui.handle(term.Key{Code: term.Rune, Rune: 's'}, m) // 1h
	if first() != "k-a" {
		t.Fatalf("by the last hour: first %q", first())
	}
	ui.handle(term.Key{Code: term.Rune, Rune: 'd'}, m)
	if out := Frame(m, ui, 120, 40).String(); !strings.Contains(out, "MODEL") || !strings.Contains(out, "Usage · models") {
		t.Fatalf("d did not switch to models:\n%s", out)
	}
}

// An Attention line is selectable and opens the detail of what it names;
// a shows the lines a small terminal hides.
func TestAttentionOpensItsItem(t *testing.T) {
	m, _ := simModel(t)
	ui := NewUI(Options{})
	ui.Height = 24
	rows := overviewRows(m, &ui)
	if rows[0].kind != "attn" {
		t.Fatalf("first row %+v", rows[0])
	}
	var cool int
	for i, r := range rows {
		if strings.Contains(r.name, "gpu2: embed-small in cooldown") {
			cool = i
		}
	}
	ui.Sel[Overview] = rows[cool].id
	ui.handle(term.Key{Code: term.Enter}, m)
	if out := Frame(m, ui, 80, 24).String(); !strings.Contains(out, "backend gpu2") {
		t.Fatalf("Enter on the cooldown line did not open gpu2:\n%s", out)
	}
	before := len(attnRows(m, &ui))
	ui.handle(term.Key{Code: term.Rune, Rune: 'a'}, m)
	if after := len(attnRows(m, &ui)); after <= before {
		t.Fatalf("a showed %d lines, was %d", after, before)
	}
}

// A server in cooldown says so in STATE, keeps its engine report, and
// sorts first under load.
func TestServerStateColumn(t *testing.T) {
	m, _ := simModel(t)
	ui := NewUI(Options{})
	ui.View = Servers
	rows := viewRows(m, &ui)
	if rows[0].id != "gpu2" || !strings.HasPrefix(rows[0].cells[2].text, "cooldown") {
		t.Fatalf("first server %q state %q", rows[0].id, rows[0].cells[2].text)
	}
	if strings.Contains(rows[0].cells[5].text, "cooldown") {
		t.Fatalf("cooldown still replaces the engine report: %q", rows[0].cells[5].text)
	}
}

// Before the first reply nothing claims all is well; a lost daemon says
// how long ago and how old the screen is; --simulate says it is made up.
func TestContextStates(t *testing.T) {
	out := Frame(NewModel(time.UTC), NewUI(Options{}), 120, 40).String()
	if strings.Contains(out, "nothing held back") || strings.Contains(out, "accounting off") || !strings.Contains(out, "first reply") {
		t.Fatalf("before any data:\n%s", out)
	}
	m, _ := simModel(t)
	m.Fail(errors.New("boom"))
	m.lostAt = time.Now().Add(-42 * time.Second)
	if out := Frame(m, NewUI(Options{}), 120, 40).String(); !strings.Contains(out, "disconnected for 42s") || !strings.Contains(out, "showing 13:23:34") {
		t.Fatalf("disconnected banner:\n%s", out)
	}
	if out := Frame(m, NewUI(Options{Simulated: true}), 120, 40).String(); !strings.Contains(out, "SIMULATED") {
		t.Fatal("no SIMULATED badge")
	}
}

// A request's detail stays on it after it finishes, rather than showing
// whichever request is now first.
func TestDetailStaysOnFinishedRequest(t *testing.T) {
	m, st := simModel(t)
	ui := NewUI(Options{})
	ui.View = Requests
	ui.handle(term.Key{Code: term.Enter}, m)
	id := ui.Sel[Requests]
	if id == "" {
		t.Fatal("Enter did not pin the selection")
	}
	st.Requests = slices.DeleteFunc(st.Requests, func(r inflight.Record) bool { return r.RequestID == id })
	st.Stats.Seq++
	m.Apply(st)
	if out := Frame(m, ui, 120, 40).String(); !strings.Contains(out, id+" finished") {
		t.Fatalf("detail after the request finished:\n%s", out)
	}
	// Once the daemon lists it among the last to finish, the detail
	// says how it ended.
	st.Recent = append([]inflight.Finished{{RequestID: id, KeyName: "coding_agents", Model: "chat-large", Server: "gpu1",
		Endpoint: "POST /v1/chat/completions", Status: 502, ErrorClass: "backend_connect", DurationMillis: 40,
		FinishedMillis: st.NowMillis}}, st.Recent...)
	st.Stats.Seq++
	m.Apply(st)
	if out := Frame(m, ui, 120, 40).String(); !strings.Contains(out, "request "+id+" · finished") || !strings.Contains(out, "502 backend_connect") {
		t.Fatalf("detail does not say how it ended:\n%s", out)
	}
}

// f lists the last requests to finish, newest first whatever the sort,
// redacted like the live ones.
func TestFinishedRequests(t *testing.T) {
	m, st := simModel(t)
	if len(st.Recent) == 0 {
		t.Fatal("the simulator sends no finished requests")
	}
	ui := NewUI(Options{})
	ui.View = Requests
	ui.handle(term.Key{Code: term.Rune, Rune: 's'}, m)
	ui.handle(term.Key{Code: term.Rune, Rune: 'f'}, m)
	rows := viewRows(m, &ui)
	if len(rows) != len(st.Recent) || rows[0].id != st.Recent[0].RequestID || rows[len(rows)-1].id != st.Recent[len(st.Recent)-1].RequestID {
		t.Fatalf("rows not in the daemon's order: %d of %d", len(rows), len(st.Recent))
	}
	out := Frame(m, ui, 120, 40).String()
	for _, want := range []string{"last 64 to finish", "RESULT", "backend_connect", "f in flight/finished"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
	ui.Redact = true
	if out := Frame(m, ui, 120, 40).String(); strings.Contains(out, "coding_agents") || strings.Contains(out, "connector-lab-6") {
		t.Fatalf("a name in the redacted finished list:\n%s", out)
	}
}

// Arrows move the selection while a filter is typed; h and l turn pages
// as ← and → do.
func TestNavigationKeys(t *testing.T) {
	m, _ := simModel(t)
	ui := NewUI(Options{})
	ui.View = Keys
	ui.handle(term.Key{Code: term.Rune, Rune: '/'}, m)
	before := ui.Sel[Keys]
	ui.handle(term.Key{Code: term.Down}, m)
	if !ui.Filtering || ui.Sel[Keys] == before {
		t.Fatalf("down while filtering: filtering %v sel %q", ui.Filtering, ui.Sel[Keys])
	}
	ui.handle(term.Key{Code: term.Esc}, m)
	ui.handle(term.Key{Code: term.Rune, Rune: 'l'}, m)
	if ui.View != Models {
		t.Fatalf("l went to %v", ui.View)
	}
	ui.handle(term.Key{Code: term.Rune, Rune: 'h'}, m)
	if ui.View != Keys {
		t.Fatalf("h went to %v", ui.View)
	}
}

// w lists the month by day, newest first whatever the sort; a day's
// detail splits it by the dimension d picks, every kind of token shown.
func TestUsageByDay(t *testing.T) {
	m, _ := simModel(t)
	m.SetUsage(writeUsage(t, []string{
		`{"time":"` + simStart.Add(-30*time.Minute).Format(time.RFC3339) + `","key_id":"k-agents","model":"m1","backend":"auto-gpu1-aaaaaaaaaaaa","input_tokens":80,"cached_tokens":20,"output_tokens":20,"reasoning_tokens":5,"charged_tokens":100,"status":200,"usage_status":"exact"}` + "\n",
		`{"time":"` + simStart.AddDate(0, 0, -20).Format(time.RFC3339) + `","key_id":"k-index","model":"m2","backend":"b","charged_tokens":7,"status":200,"usage_status":"exact"}` + "\n",
		// A key since deleted, its id longer than the detail's name column.
		`{"time":"` + simStart.Add(-20*time.Minute).Format(time.RFC3339) + `","key_id":"k-retired-batch-importer","model":"m2","backend":"b","charged_tokens":3,"status":200,"usage_status":"exact"}` + "\n",
	}), "")
	ui := NewUI(Options{})
	ui.View = Usage
	ui.handle(term.Key{Code: term.Rune, Rune: 's'}, m)
	ui.handle(term.Key{Code: term.Rune, Rune: 'w'}, m)
	rows := viewRows(m, &ui)
	if len(rows) != usagehist.Days || rows[0].name != "today" || rows[20].id != simStart.AddDate(0, 0, -20).Format("2006-01-02") {
		t.Fatalf("day rows: %d, first %q, 20th %q", len(rows), rows[0].name, rows[20].id)
	}
	ui.Sel[Usage] = rows[0].id
	ui.handle(term.Key{Code: term.Enter}, m)
	out := Frame(m, ui, 120, 40).String()
	for _, want := range []string{"Usage · by day", "REASONING", "cached 20 (25%)", "reasoning 5 (25%)", "by key (d)", "coding_agents"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
	ui.handle(term.Key{Code: term.Rune, Rune: 'd'}, m)
	ui.handle(term.Key{Code: term.Rune, Rune: 'd'}, m)
	if !ui.Detail {
		t.Fatal("d closed the day's detail")
	}
	if out := Frame(m, ui, 120, 40).String(); !strings.Contains(out, "by backend (d)") || !strings.Contains(out, "gpu1") {
		t.Fatalf("not split by server:\n%s", out)
	}
	ui.Redact = true
	ui.handle(term.Key{Code: term.Rune, Rune: 'd'}, m) // back to keys
	if out := Frame(m, ui, 120, 40).String(); strings.Contains(out, "coding_agents") || strings.Contains(out, "retired") {
		t.Fatalf("a key name in a redacted day:\n%s", out)
	}
}

// The Logs page: access lines start hidden and v shows them; it follows
// the newest record until moved up, and again from the end; repeats
// fold; the detail has every field; = narrows to a request; redaction
// covers the log too.
func TestLogsPage(t *testing.T) {
	m, st := simModel(t)
	ui := NewUI(Options{})
	ui.View = Logs
	out := Frame(m, ui, 120, 40).String()
	for _, want := range []string{"since the daemon started", "no access lines (v)", "following", "mellomting ready", "×25 auth rejected"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "→ gpu2") {
		t.Fatal("access lines shown by default")
	}
	for range 3 { // warnings, errors, everything
		ui.handle(term.Key{Code: term.Rune, Rune: 'v'}, m)
	}
	if out := Frame(m, ui, 120, 40).String(); !strings.Contains(out, "chat-fast → gpu1") {
		t.Fatalf("v did not show access lines:\n%s", out)
	}
	ui.handle(term.Key{Code: term.Up}, m)
	if ui.LogFollow || !strings.Contains(Frame(m, ui, 120, 40).String(), "paused, 1 newer below") {
		t.Fatal("moving up did not stop following")
	}
	// A new record arrives while paused: the selection stays.
	sel := ui.Sel[Logs]
	st.Logs = []logging.Entry{{Seq: uint64(m.LogsAfter()) + 1, TimeMillis: st.NowMillis, Level: "ERROR", Msg: "accounting write failed",
		Attrs: []logging.Attr{{Key: "error_class", Value: "io"}}}}
	st.LogsFirst = 1
	m.Apply(st)
	if ui.Sel[Logs] != sel || !strings.Contains(Frame(m, ui, 120, 40).String(), "paused, 2 newer below") {
		t.Fatal("a new record moved a paused selection")
	}
	ui.handle(term.Key{Code: term.End}, m)
	if !ui.LogFollow {
		t.Fatal("End did not follow again")
	}
	ui.handle(term.Key{Code: term.Enter}, m)
	if out := Frame(m, ui, 120, 40).String(); !strings.Contains(out, "log record") || !strings.Contains(out, "error_class  io") {
		t.Fatalf("detail of the newest record:\n%s", out)
	}
	// = on an access line keeps that request's lines only.
	ui.Detail = false
	rows := viewRows(m, &ui)
	ui.LogFollow, ui.Sel[Logs] = false, rows[len(rows)-3].id
	ui.handle(term.Key{Code: term.Rune, Rune: '='}, m)
	if !strings.HasPrefix(ui.Filter, "req-") || len(viewRows(m, &ui)) != 1 {
		t.Fatalf("= filter %q leaves %d rows", ui.Filter, len(viewRows(m, &ui)))
	}
	ui.Filter, ui.Redact = "", true
	ui.handle(term.Key{Code: term.End}, m)
	if out := Frame(m, ui, 120, 40).String(); strings.Contains(out, "203.0.113.50") || strings.Contains(out, "coding_agents") {
		t.Fatalf("an address or key name in the redacted log:\n%s", out)
	}
	// The error is on Overview, and Enter on it opens the log there.
	ov := NewUI(Options{})
	var at int
	for i, r := range overviewRows(m, &ov) {
		if r.ref == "logs:error" {
			at = i + 1
		}
	}
	if at == 0 {
		t.Fatal("no Attention line for the log's error")
	}
	ov.Sel[Overview] = overviewRows(m, &ov)[at-1].id
	ov.handle(term.Key{Code: term.Enter}, m)
	if ov.View != Logs || ov.LogLevel != 3 {
		t.Fatalf("Enter on the log's error: view %v level %d", ov.View, ov.LogLevel)
	}
}

// A daemon older than the log ring says so rather than showing an empty
// log.
func TestLogsFromOldDaemon(t *testing.T) {
	st := sim.New(42, simStart, nil).Snapshot(0)
	m := NewModel(time.UTC)
	m.Apply(st)
	ui := NewUI(Options{})
	ui.View = Logs
	if out := Frame(m, ui, 120, 40).String(); !strings.Contains(out, "older than this top") {
		t.Fatalf("old daemon:\n%s", out)
	}
}

// A value the detail wraps is redacted whole: a name cut at the wrap no
// longer matches what the redactor learned.
func TestLogDetailRedactsBeforeWrapping(t *testing.T) {
	m, st := simModel(t)
	// 116 cells of detail text, less "note" and its gap: the wrap falls
	// four characters into the key name.
	v := strings.Repeat("a", 105) + " coding_agents"
	st.Logs = []logging.Entry{{Seq: uint64(m.LogsAfter()) + 1, TimeMillis: st.NowMillis, Level: "WARN", Msg: "x",
		Attrs: []logging.Attr{{Key: "note", Value: v}}}}
	st.LogsFirst = 1
	m.Apply(st)
	ui := NewUI(Options{Redact: true})
	ui.View = Logs
	ui.handle(term.Key{Code: term.Enter}, m)
	if out := Frame(m, ui, 120, 40).String(); strings.Contains(out, "_connectors") || !strings.Contains(out, "c░░░") {
		t.Fatalf("a wrapped key name not redacted:\n%s", out)
	}
}

// A server's detail shows what the engine reports of itself: version,
// KV cache and its own time to first token; Ollama's loaded models
// carry their size and quantization.
func TestServerDetailShowsEngine(t *testing.T) {
	m, _ := simModel(t)
	for name, want := range map[string][]string{
		"gpu1":    {"vLLM · running", "version 0.11.2 · KV 959.1k tokens fp8", "first token p50 420ms · p95 1s"},
		"gpu2":    {"SGLang · running", "version 0.5.21 · KV 384.9k tokens · runs 8 at once"},
		"ollama1": {"local-30b 30.5B Q4_K_M 19 GB"},
	} {
		ui := NewUI(Options{})
		ui.View, ui.Detail = Servers, true
		for _, r := range serverRows(m) {
			if r.name == name {
				ui.Sel[Servers] = r.id
			}
		}
		out := Frame(m, ui, 120, 40).String()
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Errorf("%s: %q missing:\n%s", name, w, out)
			}
		}
	}
}

// The newest column is the mean of the last step seconds, whatever the
// second within its bin: a burst moves it by its share, not by itself.
func TestBinTrailingNewest(t *testing.T) {
	v := make([]float64, 300)
	v[299] = 60 // one busy second, just after a boundary
	for end := int64(1000); end < 1006; end++ {
		got := bin(v, end, 60)
		if last := got[len(got)-1]; last != 12 {
			t.Fatalf("end %d: newest column %v, want 60/5", end, last)
		}
	}
}

// A column covers a divisor of the window, so every graph spans the
// whole five minutes on round boundaries.
func TestStepFor(t *testing.T) {
	for n, want := range map[int]int{300: 1, 150: 2, 60: 5, 54: 6, 50: 6, 24: 15, 20: 15, 16: 20, 15: 20} {
		if got := stepFor(300, n); got != want {
			t.Errorf("stepFor(300, %d) = %d, want %d", n, got, want)
		}
		if got := len(bin(make([]float64, 300), 1007, n)); got != 300/stepFor(300, n) {
			t.Errorf("%d columns: %d bins", n, got)
		}
	}
	if got := stepFor(31, 4); got != 8 {
		t.Errorf("prime span: step %d", got)
	}
}

// A gauge's column is its peak, and seconds without a sample are left
// out rather than averaged in as zero.
func TestBinPeak(t *testing.T) {
	v := make([]float64, 300)
	for i := range v {
		v[i] = math.NaN()
	}
	v[297], v[298] = 8, 1
	got := binPeak(v, 1004, 60)
	if got[len(got)-1] != 8 || got[0] != 0 {
		t.Fatalf("peaks %v", got)
	}
}

// The scale is at least 1: a single request in a quiet window draws a
// low column, not a full one.
func TestScaleTop(t *testing.T) {
	for _, c := range []struct{ in, want float64 }{{0, 0}, {0.2, 1}, {1.2, 1.5}, {73, 80}} {
		if got := scaleTop([]float64{c.in}); got != c.want {
			t.Errorf("scaleTop(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}

// Polls fall just after the daemon's second, so each brings one.
func TestPollDelay(t *testing.T) {
	if d := pollDelay(time.Second, 1_800_000_000_250); d != 850*time.Millisecond {
		t.Fatalf("delay %v", d)
	}
	if d := pollDelay(2*time.Second, 1_800_000_000_250); d != 2*time.Second {
		t.Fatalf("other interval: %v", d)
	}
	if d := pollDelay(time.Second, 0); d != time.Second {
		t.Fatalf("no clock: %v", d)
	}
}

// The four header graphs share a time axis: one width, so each scale
// sits the same distance into its half, however wide the label.
func TestHeaderGraphsAligned(t *testing.T) {
	m, _ := simModel(t)
	lines := strings.Split(Frame(m, NewUI(Options{}), 120, 40).String(), "\n")
	pw := (120 - 2) / 2
	for _, row := range []int{1, 3} { // completed/s and tok/s; net and refused/s
		r := []rune(lines[row])
		var at []int
		for i, c := range r {
			if c == '↑' {
				at = append(at, i)
			}
		}
		if len(at) != 2 || at[1]-at[0] != pw {
			t.Fatalf("line %d: scales at %v, want %d apart:\n%s", row, at, pw, lines[row])
		}
	}
	if gw := graphWidth(pw); stepFor(300, 2*gw) != 6 {
		t.Fatalf("120 columns: %d s a column", stepFor(300, 2*gw))
	}
}

func TestLiveFramesShowTrafficAndPreserveHistory(t *testing.T) {
	m, first := simModel(t)
	m.activityEnabled = true
	seq, logSeq := m.Since(), m.LogsAfter()
	requests := slices.Clone(first.Requests)
	requests[0].BytesOut++
	live := adminapi.Stats{LiveOnly: true, NowMillis: first.NowMillis + 200, Requests: requests, Recent: first.Recent}
	ui := NewUI(Options{})
	before := Frame(m, ui, 120, 40)
	m.Apply(live)
	if m.pulse == 0 || m.activeRows[requests[0].RequestID] == 0 || m.activeModels[requests[0].Model] == 0 || m.Since() != seq || m.LogsAfter() != logSeq || len(m.St.Keys) == 0 {
		t.Fatal("live progress or retained history missing")
	}
	glyph, _ := m.pulse.lamp(m.lastPulse)
	if got := Frame(m, NewUI(Options{}), 120, 40).String(); !strings.Contains(got, "mellomting"+glyph) {
		t.Fatal("traffic light missing from frame")
	}
	if got := Frame(m, NewUI(Options{}), 120, 40).String(); !strings.Contains(got, glyph+requests[0].Model) {
		t.Fatal("model missing activity marker")
	}
	var diff, full bytes.Buffer
	after := Frame(m, ui, 120, 40)
	if err := after.Diff(before, &diff); err != nil {
		t.Fatal(err)
	}
	if err := after.Diff(nil, &full); err != nil {
		t.Fatal(err)
	}
	if diff.Len() == 0 || diff.Len() > full.Len()/4 || strings.Contains(diff.String(), "\x1b[2J") {
		t.Fatalf("one request wrote %d bytes, full screen %d", diff.Len(), full.Len())
	}
	requests = slices.Clone(requests)
	requests[0].AgeMillis += 200
	live.Requests = requests
	m.Apply(live)
	if m.pulse != 0 || len(m.activeRows) != 0 {
		t.Fatal("age change lit an idle request")
	}
	live.Recent = []inflight.Finished{{RequestID: "short-request"}}
	m.Apply(live)
	if m.pulse == 0 {
		t.Fatal("missed a request completed between frames")
	}
}

type streamCall struct {
	ctx          context.Context
	since, after int64
	frames       chan adminapi.Stats
}
type viewerSource struct {
	calls  chan streamCall
	polled chan struct{}
}

func (s viewerSource) Stream(ctx context.Context, since, after int64, emit func(adminapi.Stats)) error {
	call := streamCall{ctx, since, after, make(chan adminapi.Stats)}
	select {
	case s.calls <- call:
	case <-ctx.Done():
		return ctx.Err()
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case st, ok := <-call.frames:
			if !ok {
				return io.ErrUnexpectedEOF
			}
			emit(st)
		}
	}
}
func (s viewerSource) Stats(context.Context, int64, int64) (adminapi.Stats, error) {
	s.polled <- struct{}{}
	return adminapi.Stats{}, nil
}

func TestViewerResumesFromAppliedCursors(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	src := viewerSource{calls: make(chan streamCall, 1), polled: make(chan struct{}, 1)}
	in, keys := io.Pipe()
	defer in.Close()
	defer keys.Close()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, src, term.FakeSession(io.Discard, 90, 24), Options{In: in, Interval: 15 * time.Millisecond})
	}()
	call := func() streamCall {
		t.Helper()
		select {
		case c := <-src.calls:
			return c
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return streamCall{}
	}
	send := func(c streamCall, st adminapi.Stats) {
		t.Helper()
		select {
		case c.frames <- st:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	c := call()
	send(c, adminapi.Stats{StartedMillis: 1, Stats: stats.Export{Seq: 37}, LogsFirst: 1, Logs: []logging.Entry{{Seq: 9}}})
	close(c.frames)
	c = call()
	if c.since != 37 || c.after != 9 {
		t.Fatalf("reconnect sent cursors %d/%d", c.since, c.after)
	}
	keys.Write([]byte("p"))
	select {
	case <-c.ctx.Done():
	case <-ctx.Done():
		t.Fatal("pause kept stream open")
	}
	keys.Write([]byte("p"))
	c = call()
	if c.since != 37 || c.after != 9 {
		t.Fatal("resume lost cursors")
	}
	send(c, adminapi.Stats{StartedMillis: 2, Stats: stats.Export{Seq: 40}})
	c = call()
	if c.since != 0 || c.after != 0 {
		t.Fatal("restart kept old cursors")
	}
	keys.Write([]byte("q"))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case <-src.polled:
		t.Fatal("polled during streaming")
	default:
	}
}

type oldViewerSource struct{ viewerSource }

func (s oldViewerSource) Stream(context.Context, int64, int64, func(adminapi.Stats)) error {
	return ErrStreamUnavailable
}
func TestViewerFallsBackToStats(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := oldViewerSource{viewerSource{polled: make(chan struct{}, 1)}}
	done := make(chan error, 1)
	go func() { done <- Run(ctx, src, term.FakeSession(io.Discard, 90, 24), Options{Interval: time.Hour}) }()
	select {
	case <-src.polled:
	case <-time.After(2 * time.Second):
		t.Fatal("no snapshot fallback")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestActivityLightsReflectRowTrafficRate(t *testing.T) {
	for _, tc := range []struct {
		interval int64
		want     string
	}{{200, "•"}, {1000, "◦"}, {3000, "·"}} {
		m := NewModel(time.UTC)
		m.activityEnabled = true
		before := []inflight.Record{{RequestID: "quiet", Model: "idle"}, {RequestID: "small", Model: "shared"}, {RequestID: "large", Model: "shared"}}
		m.Apply(adminapi.Stats{NowMillis: 1000, Requests: before})
		after := slices.Clone(before)
		after[1].BytesOut = 1
		after[2].BytesOut = 2048
		m.Apply(adminapi.Stats{LiveOnly: true, NowMillis: 1000 + tc.interval, Requests: after})
		glyph, _ := m.activeRows["large"].lamp(false)
		small, _ := m.activeRows["small"].lamp(false)
		if glyph != tc.want || small != "·" || m.activeModels["idle"] != 0 {
			t.Errorf("%dms: large=%s small=%s idle=%v", tc.interval, glyph, small, m.activeModels["idle"])
		}
		sum := m.activeRows["small"] + m.activeRows["large"]
		if m.activeModels["shared"] != sum || m.pulse != sum {
			t.Fatalf("model or header lost activity")
		}
	}
}
