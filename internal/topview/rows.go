package topview

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"mellomting/internal/adminapi"
	"mellomting/internal/agent"
	"mellomting/internal/backendmetrics"
	"mellomting/internal/inflight"
	"mellomting/internal/topview/term"
	"mellomting/internal/usagehist"
)

// row is one listed item. Its cells line up with its view's columns;
// sortv lines up with the view's sort modes.
type row struct {
	id, name string
	kind     string // key, server, model, request, done, usage, day, attn, log
	cells    []cell
	sortv    []float64
	shown    string // name as drawn, masked when redacting; see display
	ref      string // an Attention line's item, kind:id, whose detail Enter opens
	st       term.Style
	count    int // a log line: how many times in a row it was written
}

// cell is one column of a row: text, optionally a meter or a graph.
type cell struct {
	text  string
	st    term.Style
	meter float64   // fraction 0..1 drawn as a bar before text; <0 none
	graph []float64 // drawn as one row of block characters when set
	hbar  float64   // fraction 0..1 drawn as a bar across the cell; 0 none
	segs  []seg     // text in several styles, drawn in place of text
	gtop  float64   // the graph's scale; 0 scales to its own peak
	color term.Color
}

func txt(s string) cell                   { return cell{text: s, meter: -1} }
func styled(s string, st term.Style) cell { return cell{text: s, st: st, meter: -1} }

// col is a column: its title, width, alignment, and the order in which
// it is dropped when the terminal is too narrow (0: never).
type col struct {
	title string
	w     int
	right bool
	flex  bool
	drop  int
}

var (
	dim  = term.Style{Dim: true}
	bold = term.Style{Bold: true}
	warn = term.Style{FG: term.Ansi256(214)}
	bad  = term.Style{FG: term.Ansi256(203)}
	good = term.Style{FG: term.Ansi256(114)}
)

// columns are each table view's columns.
func columns(v View) []col {
	switch v {
	case Keys:
		return []col{{title: "KEY", w: 14, flex: true}, {title: "INFLIGHT", w: 13}, {title: "REQ/S", w: 9, right: true},
			{title: "REFUSED/MIN", w: 22}, {title: "TOK/S", w: 7, right: true}, {title: "P50", w: 6, right: true, drop: 3},
			{title: "QUOTA", w: 11, drop: 2}, {title: "AT LIMIT", w: 8, right: true, drop: 4}, {title: "LAST 5M", w: 16, drop: 1}}
	case Models:
		return []col{{title: "MODEL", w: 16, flex: true}, {title: "REQ/S", w: 7, right: true}, {title: "TOK/S", w: 7, right: true},
			{title: "FAILED/MIN", w: 10, right: true}, {title: "REFUSED/MIN", w: 11, right: true, drop: 3}, {title: "P50", w: 6, right: true, drop: 2},
			{title: "TTFB", w: 6, right: true, drop: 4}, {title: "SERVERS", w: 16, drop: 5}, {title: "LAST 5M", w: 16, drop: 1}}
	case Servers:
		return []col{{title: "SERVER", w: 14}, {title: "KIND", w: 6, drop: 3}, {title: "STATE", w: 13}, {title: "SLOTS", w: 13},
			{title: "QUEUE", w: 7, right: true, drop: 4}, {title: "ENGINE", w: 22, flex: true, drop: 6}, {title: "REQ/S", w: 7, right: true},
			{title: "FAILED/MIN", w: 10, right: true, drop: 5}, {title: "P50", w: 6, right: true, drop: 2}, {title: "LAST 5M", w: 16, drop: 1}}
	case Requests:
		return []col{{title: "KEY", w: 16}, {title: "REMOTE", w: 20, drop: 5}, {title: "MODEL", w: 20}, {title: "SERVER", w: 12, drop: 6},
			{title: "PHASE", w: 9}, {title: "AGE", w: 7, right: true}, {title: "IN PHASE", w: 8, right: true, drop: 3},
			{title: "TTFB", w: 6, right: true, drop: 4}, {title: "BYTES OUT", w: 9, right: true, drop: 2}, {title: "USER AGENT", w: 10, flex: true, drop: 1}}
	case Usage:
		// The kinds of tokens outlast the request counts and the hour.
		return []col{{title: "NAME", w: 14, flex: true}, {title: "REQ 1H", w: 7, right: true, drop: 4}, {title: "TOK 1H", w: 7, right: true, drop: 5},
			{title: "REQ 24H", w: 8, right: true, drop: 3}, {title: "TOK 24H", w: 8, right: true}, {title: "REQ 7D", w: 7, right: true, drop: 2},
			{title: "TOK 7D", w: 7, right: true}, {title: "IN 7D", w: 7, right: true, drop: 8}, {title: "OUT 7D", w: 7, right: true, drop: 9},
			{title: "CACHED 7D", w: 9, right: true, drop: 6}, {title: "REASONING 7D", w: 12, right: true, drop: 7},
			{title: "NO USAGE 7D", w: 11, right: true, drop: 1}}
	}
	return nil
}

// dayColumns are the Usage page's columns by day.
func dayColumns() []col {
	return []col{{title: "DAY", w: 10}, {title: "REQUESTS", w: 8, right: true}, {title: "TOKENS", w: 7, right: true},
		{title: "INPUT", w: 7, right: true, drop: 6}, {title: "CACHED", w: 7, right: true, drop: 5}, {title: "CACHED %", w: 8, right: true, drop: 3},
		{title: "OUTPUT", w: 7, right: true, drop: 7}, {title: "REASONING", w: 9, right: true, drop: 4},
		{title: "NO USAGE", w: 8, right: true, drop: 2}, {title: "", w: 10, flex: true, drop: 1}}
}

// viewRows lists the current view's items, filtered and sorted.
func viewRows(m *Model, ui *UIState) []row {
	m.redact = ui.Redact
	var rows []row
	switch ui.View {
	case Overview:
		return overviewRows(m, ui)
	case Keys:
		rows = keyRows(m)
	case Models:
		rows = modelRows(m)
	case Servers:
		rows = serverRows(m)
	case Logs:
		rows = logRows(m, ui)
	case Requests:
		if ui.Finished {
			rows = finishedRows(m)
		} else {
			rows = requestRows(m)
		}
	case Usage:
		if ui.UsageDays {
			rows = dayRows(m)
		} else {
			rows = usageRows(m, ui.UsageDim)
		}
	}
	if ui.Filter != "" {
		f := strings.ToLower(ui.Filter)
		rows = slices.DeleteFunc(rows, func(r row) bool {
			return !strings.Contains(strings.ToLower(m.show(ui, m.display(r))), f)
		})
	}
	if modes := sortModes[ui.View]; len(modes) > 0 && !unsorted(ui) {
		i := ui.Sort[ui.View] % len(modes)
		slices.SortStableFunc(rows, func(a, b row) int {
			if modes[i] == "name" || modes[i] == "key" {
				return cmp.Compare(a.name, b.name)
			}
			if c := cmp.Compare(b.sortv[i], a.sortv[i]); c != 0 {
				return c
			}
			return cmp.Compare(a.name, b.name)
		})
	}
	return rows
}

// show is text as drawn: sanitized, and with redaction on, its
// addresses masked. Names are masked where each field is put into
// text, by the helpers below.
func (m *Model) show(ui *UIState, s string) string {
	s = term.Sanitize(s)
	if ui.Redact {
		s = Addrs(s)
	}
	return s
}

// The ...T helpers mask a field for display when redaction is on. Frame and
// Plain set m.redact from the UI before building anything, so the row
// and text builders need not carry it; the values themselves stay as
// they are for lookups and sorting.

// nameT masks a key's id or name, or an agent's name or namespace.
func (m *Model) nameT(s string) string {
	// The folded series of keys beyond the bound names nobody; the stats
	// window folds under the same name as usage history.
	if m.redact && s != usagehist.OtherID {
		return Mask(s)
	}
	return s
}

func (m *Model) serverT(s string) string {
	if m.redact {
		return m.red.Server(s)
	}
	return s
}

func (m *Model) modelT(s string) string {
	if m.redact {
		return m.red.Model(s)
	}
	return s
}

// scanT masks text from outside that no field describes.
func (m *Model) scanT(s string) string {
	if m.redact {
		return m.red.Scan(s)
	}
	return s
}

func (m *Model) keyInfo(id string) *adminapi.KeyInfo {
	for i := range m.St.Keys {
		if m.St.Keys[i].ID == id {
			return &m.St.Keys[i]
		}
	}
	return nil
}

// keyName is how a key is shown. Every key shown goes through here, so
// the redactor learns it here too: usage history can name keys that
// neither the store nor the stats window has.
func keyName(m *Model, id string) string {
	name := id
	if k := m.keyInfo(id); k != nil {
		name = k.Name
	} else if h := m.get("key", id); h != nil && h.name != "" {
		name = h.name
	}
	m.red.Key(id, name)
	return name
}

// keyRows lists the client keys: every key in the store that is not an
// agent's, and any key series beyond them (the folded "(other)").
func keyRows(m *Model) []row {
	seen := map[string]bool{}
	var rows []row
	add := func(id, name string, k *adminapi.KeyInfo) {
		seen[id] = true
		h := m.get("key", id)
		rps := m.rate(h, attempted)
		refMin := m.perMin(h, refused)
		tok := m.rate(h, tokAll)
		r := row{id: id, name: name, shown: m.nameT(name), kind: "key"}
		inflightN, conc := 0, 0
		var quota cell = styled("–", dim)
		if k != nil {
			inflightN, conc = k.Inflight, k.ConcurrentRequests
			if k.TokensPerHour > 0 {
				f := float64(k.HourUsed) / float64(k.TokensPerHour)
				quota = cell{text: fmt.Sprintf("%3.0f%%", 100*f), meter: f}
			}
		}
		meterCell := txt(strconv.Itoa(inflightN))
		if conc > 0 {
			f := float64(inflightN) / float64(conc)
			meterCell = cell{text: fmt.Sprintf("%d/%d", inflightN, conc), meter: f}
		}
		rateText := num(rps)
		if k != nil && k.RequestsPerSecond > 0 {
			rateText += "/" + num(k.RequestsPerSecond)
		}
		refCell := styled("0", dim)
		if refMin > 0 {
			reason, _ := m.refusalReason(h, 60)
			refCell = styled(num(refMin)+" "+limitName(reason), bad)
		}
		p50 := styled("–", dim)
		if v, ok := m.percentile(h, 0.5); ok {
			p50 = txt(dur(ms(v)))
		}
		lim := styled("–", dim)
		if f, ok := m.atLimit(h); ok && conc > 0 {
			st := term.Style{}
			if f > 0.5 {
				st = warn
			}
			lim = styled(fmt.Sprintf("%.0f%%", 100*f), st)
		}
		r.cells = []cell{txt(r.shown), meterCell, txt(rateText), refCell, txt(num(tok)), p50, quota, lim,
			{graph: m.spark(h, offered), color: term.Ansi256(75), meter: -1}}
		r.sortv = []float64{refMin, float64(inflightN), rps, tok, 0}
		rows = append(rows, r)
	}
	for i := range m.St.Keys {
		k := &m.St.Keys[i]
		if k.Agent != "" {
			continue // an agent's attach key, not a client's
		}
		add(k.ID, k.Name, k)
	}
	for _, id := range m.ids("key") {
		if !seen[id] {
			add(id, keyName(m, id), nil)
		}
	}
	return rows
}

// serversOf maps each model to the servers and agents serving it.
func serversOf(m *Model) map[string][]string {
	out := map[string][]string{}
	for _, s := range m.St.Servers {
		for _, model := range s.Models {
			out[model] = append(out[model], s.Name)
		}
	}
	for _, a := range m.St.Agents {
		for _, model := range a.Models {
			out[model.Name] = append(out[model.Name], a.Name)
		}
	}
	return out
}

func modelRows(m *Model) []row {
	where := serversOf(m)
	names := map[string]bool{}
	for model := range where {
		names[model] = true
	}
	for _, id := range m.ids("model") {
		names[id] = true
	}
	var rows []row
	for _, name := range slices.Sorted(maps.Keys(names)) {
		h := m.get("model", name)
		rps, tok := m.rate(h, attempted), m.rate(h, tokAll)
		errMin, refMin := m.perMin(h, failed), m.perMin(h, refused)
		p50, ttfb := styled("–", dim), styled("–", dim)
		if v, ok := m.percentile(h, 0.5); ok {
			p50 = txt(dur(ms(v)))
		}
		if p, ok := m.ttfbPercentile(h, 0.5); ok {
			ttfb = txt(dur(ms(p)))
		} else if d, ok := m.ttfb(h); ok {
			ttfb = txt(dur(d))
		}
		errCell := styled("0", dim)
		if errMin > 0 {
			errCell = styled(num(errMin), bad)
		}
		refCell := styled("0", dim)
		if refMin > 0 {
			refCell = styled(num(refMin), bad)
		}
		srv := slices.Clone(where[name])
		slices.Sort(srv)
		for i := range srv {
			srv[i] = m.serverT(srv[i])
		}
		rows = append(rows, row{id: name, name: name, shown: m.modelT(name), kind: "model",
			cells: []cell{txt(m.modelT(name)), txt(num(rps)), txt(num(tok)), errCell, refCell, p50, ttfb, txt(strings.Join(srv, ", ")),
				{graph: m.spark(h, attempted), color: term.Ansi256(141), meter: -1}},
			sortv: []float64{rps, tok, errMin, 0}})
	}
	return rows
}

// server is one row of the Servers view: a configured server or an
// agent attachment.
type server struct {
	name, kind       string
	admitted, max    int
	queued, queueMax int
	metrics          *backendmetrics.Reading
	health           []adminapi.HealthInfo
	models           []string
	agent            *agent.Record
}

func servers(m *Model) []server {
	var out []server
	for _, s := range m.St.Servers {
		out = append(out, server{name: s.Name, kind: "config", admitted: s.Admitted, max: s.MaxConcurrency, queued: s.Queued,
			queueMax: s.QueueSize, metrics: s.Metrics, health: s.Health, models: s.Models})
	}
	for i := range m.St.Agents {
		a := &m.St.Agents[i]
		var models []string
		for _, mo := range a.Models {
			models = append(models, mo.Name)
		}
		out = append(out, server{name: a.Name, kind: "agent", admitted: a.Admitted, max: a.MaxConcurrency, queued: a.Queued,
			metrics: a.Metrics, models: models, agent: a})
	}
	return out
}

func (m *Model) server(name string) *server {
	for _, s := range servers(m) {
		if s.name == name {
			return &s
		}
	}
	return nil
}

// engine describes a server's own report: queue and cache for vLLM and
// SGLang, loaded models for Ollama.
func engine(r *backendmetrics.Reading) (string, term.Style) {
	if r == nil {
		return "no metrics", dim
	}
	if !r.HasQueue {
		var vram int64
		for _, l := range r.Loaded {
			vram += l.VRAMBytes
		}
		return fmt.Sprintf("%s %d loaded %s", engineName(r.Engine), len(r.Loaded), size(float64(vram))), term.Style{}
	}
	s := fmt.Sprintf("%s %.0f run %.0f wait KV %.0f%%", engineName(r.Engine), r.Running, r.Waiting, r.KVPercent)
	switch {
	case r.Waiting > 0:
		return s, warn
	case r.KVPercent >= 90:
		return s, warn
	}
	return s, term.Style{}
}

func cooldown(s server, now time.Time) (time.Duration, string) {
	var longest time.Duration
	var model string
	for _, h := range s.health {
		if d := time.UnixMilli(h.CooldownUntilMillis).Sub(now); d > longest {
			longest, model = d, h.Model
		}
	}
	return longest, model
}

// serverState is whether a server takes traffic: cooling down (some or
// all of its models), an agent discovering or draining, or ok. rank
// orders a load sort so a server out of rotation comes first.
func serverState(s server, now time.Time) (text string, st term.Style, rank float64) {
	if d, _ := cooldown(s, now); d > 0 {
		cooling := 0
		for _, h := range s.health {
			if time.UnixMilli(h.CooldownUntilMillis).After(now) {
				cooling++
			}
		}
		text = "cooldown " + dur(d)
		if n := len(s.models); n > 1 && cooling < n {
			text += fmt.Sprintf(" (%d of %d models)", cooling, n)
		}
		return text, bad, 10
	}
	if a := s.agent; a != nil && a.State != "" && a.State != "serving" {
		return a.State, warn, 5
	}
	return "ok", dim, 0
}

func serverRows(m *Model) []row {
	var rows []row
	now := m.now()
	for _, s := range servers(m) {
		h := m.get("server", s.name)
		rps, errMin := m.rate(h, attempted), m.perMin(h, failed)
		slots := txt(strconv.Itoa(s.admitted))
		load := 0.0
		if s.max > 0 {
			load = float64(s.admitted) / float64(s.max)
			slots = cell{text: fmt.Sprintf("%d/%d", s.admitted, s.max), meter: load}
		}
		queue := styled("–", dim)
		if s.queueMax > 0 || s.queued > 0 {
			st := dim
			if s.queued > 0 {
				st = warn
			}
			queue = styled(fmt.Sprintf("%d/%d", s.queued, s.queueMax), st)
		}
		eng, est := engine(s.metrics)
		state, sst, rank := serverState(s, now)
		errCell := styled("0", dim)
		if errMin > 0 {
			errCell = styled(num(errMin), bad)
		}
		p50 := styled("–", dim)
		if v, ok := m.percentile(h, 0.5); ok {
			p50 = txt(dur(ms(v)))
		}
		rows = append(rows, row{id: s.name, name: s.name, shown: m.serverT(s.name), kind: "server",
			cells: []cell{txt(m.serverT(s.name)), styled(s.kind, dim), styled(state, sst), slots, queue, styled(eng, est), txt(num(rps)), errCell, p50,
				{graph: m.spark(h, attempted), color: term.Ansi256(114), meter: -1}},
			sortv: []float64{rank + load + float64(s.queued), rps, errMin, 0}})
	}
	return rows
}

var phaseOrder = map[inflight.Phase]float64{inflight.PhaseReading: 1, inflight.PhaseRouting: 2, inflight.PhaseQueued: 6,
	inflight.PhaseWaiting: 5, inflight.PhaseStreaming: 4, inflight.PhaseSending: 3}

func phaseStyle(p inflight.Phase) term.Style {
	switch p {
	case inflight.PhaseQueued:
		return bad
	case inflight.PhaseWaiting:
		return warn
	case inflight.PhaseStreaming, inflight.PhaseSending:
		return good
	}
	return dim
}

func requestRows(m *Model) []row {
	var rows []row
	for _, r := range m.St.Requests {
		ttfb := styled("–", dim)
		if r.TTFBMillis > 0 {
			ttfb = txt(dur(ms(r.TTFBMillis)))
		}
		rows = append(rows, row{id: r.RequestID, name: r.KeyName, shown: m.nameT(r.KeyName), kind: "request",
			cells: []cell{txt(m.nameT(r.KeyName)), txt(r.Remote), txt(m.modelT(r.Model)), txt(m.serverT(r.Backend)), styled(string(r.Phase), phaseStyle(r.Phase)),
				txt(dur(ms(r.AgeMillis))), txt(dur(ms(r.PhaseMillis))), ttfb, txt(size(float64(r.BytesOut))), styled(m.scanT(r.UserAgent), dim)},
			sortv: []float64{float64(r.AgeMillis), phaseOrder[r.Phase], 0, float64(r.BytesOut)}})
	}
	return rows
}

// usageRow sums one name's history rows (several backends may map to
// one server) over three windows.
type usageRow struct {
	name             string
	ids              []string // the history's names shown as name
	h1, h24, d7, d31 usagehist.Row
	hourly           [usagehist.Hours]usagehist.Row
	daily            [usagehist.Days]usagehist.Row
}

// usageName is how a Usage row is shown: a key by its name, a model or
// server as the history names it.
func (m *Model) usageName(which int, id string) string {
	if which == int(usagehist.ByKey) {
		return keyName(m, id)
	}
	return id
}

// usageShown is a usage row's name as drawn.
func (m *Model) usageShown(which int, name string) string {
	switch usagehist.Dim(which) {
	case usagehist.ByKey:
		return m.nameT(name)
	case usagehist.ByModel:
		return m.modelT(name)
	}
	return m.serverT(name)
}

// display is a row's name as drawn: what its builder masked, or, for a
// row whose name is its own text (an Attention or log line, a day), that
// text, scanned in case a builder forgot.
func (m *Model) display(r row) string {
	if r.shown != "" {
		return r.shown
	}
	return m.scanT(r.name)
}

func usageTable(m *Model, which int) []usageRow {
	if m.usage == nil {
		return nil
	}
	now := m.now()
	d := usagehist.Dim(which)
	byName := map[string]*usageRow{}
	var order []string
	get := func(id string) *usageRow {
		name := m.usageName(which, id)
		u := byName[name]
		if u == nil {
			u = &usageRow{name: name}
			byName[name] = u
			order = append(order, name)
		}
		if !slices.Contains(u.ids, id) {
			u.ids = append(u.ids, id)
		}
		return u
	}
	add := func(dst *usagehist.Row, r usagehist.Row) {
		dst.Requests += r.Requests
		dst.In += r.In
		dst.Out += r.Out
		dst.Cached += r.Cached
		dst.Reasoning += r.Reasoning
		dst.Charged += r.Charged
		dst.Unknown += r.Unknown
	}
	// Every name of the month gets a row, the ones idle all week too.
	for _, r := range m.usage.DayNames(d) {
		u := get(r.ID)
		add(&u.d31, r)
		days := m.usage.Daily(d, r.ID, now)
		for i := range days {
			add(&u.daily[i], days[i])
		}
	}
	for _, r := range m.usage.Totals(d, usagehist.Span, now) {
		u := get(r.ID)
		add(&u.d7, r)
		hours := m.usage.Hourly(d, r.ID, now)
		for i := range hours {
			add(&u.hourly[i], hours[i])
		}
	}
	for _, r := range m.usage.Totals(d, 24*time.Hour, now) {
		add(&get(r.ID).h24, r)
	}
	for _, r := range m.usage.Totals(d, time.Hour, now) {
		add(&get(r.ID).h1, r)
	}
	out := make([]usageRow, 0, len(order))
	for _, name := range order {
		out = append(out, *byName[name])
	}
	slices.SortFunc(out, func(a, b usageRow) int {
		if c := cmp.Compare(b.d7.Charged, a.d7.Charged); c != 0 {
			return c
		}
		if c := cmp.Compare(b.d31.Charged, a.d31.Charged); c != 0 {
			return c
		}
		return cmp.Compare(a.name, b.name)
	})
	return out
}

// unsorted is a list kept in time order: Usage by day and finished
// requests newest first, Logs oldest first.
func unsorted(ui *UIState) bool {
	return (ui.View == Usage && ui.UsageDays) || (ui.View == Requests && ui.Finished) || ui.View == Logs
}

// finishedRows are the last requests to finish, newest first, as the
// daemon sends them.
func finishedRows(m *Model) []row {
	rows := make([]row, 0, len(m.St.Recent))
	for _, r := range m.St.Recent {
		ttfb := styled("–", dim)
		if r.TTFBMillis > 0 {
			ttfb = txt(dur(ms(r.TTFBMillis)))
		}
		tokens := styled("–", dim)
		if r.TokensIn > 0 || r.TokensOut > 0 {
			tokens = txt(num(float64(r.TokensIn)) + " → " + num(float64(r.TokensOut)))
		}
		st, res := resultStyle(r.Status, r.ErrorClass)
		rows = append(rows, row{id: r.RequestID, name: r.KeyName, shown: m.nameT(r.KeyName), kind: "done",
			cells: []cell{txt(m.nameT(r.KeyName)), txt(m.modelT(r.Model)), txt(m.serverT(r.Server)), styled(strconv.Itoa(r.Status), st), styled(res, st),
				txt(dur(ms(r.DurationMillis))), ttfb, tokens, txt(size(float64(r.BytesOut))),
				txt(time.UnixMilli(r.FinishedMillis).In(m.Loc).Format("15:04:05")), styled(m.scanT(r.UserAgent), dim)}})
	}
	return rows
}

// resultStyle is how a finished request's outcome reads: "ok", or its
// error class, red for a server's failure.
func resultStyle(status int, class string) (term.Style, string) {
	switch {
	case class == "" || class == "ok":
		return term.Style{}, "ok"
	case status >= 500 || class == "backend_stream_error":
		return bad, class
	case strings.HasPrefix(class, "client_"):
		return dim, class
	default:
		return warn, class
	}
}

// finishedColumns are the Requests page's columns for finished requests.
func finishedColumns() []col {
	return []col{{title: "KEY", w: 16}, {title: "MODEL", w: 18}, {title: "SERVER", w: 12, drop: 5}, {title: "STATUS", w: 6, right: true},
		{title: "RESULT", w: 18}, {title: "TOOK", w: 7, right: true}, {title: "TTFB", w: 6, right: true, drop: 4},
		{title: "TOKENS IN → OUT", w: 15, right: true, drop: 3}, {title: "BYTES OUT", w: 9, right: true, drop: 2},
		{title: "ENDED", w: 8, right: true}, {title: "USER AGENT", w: 10, flex: true, drop: 1}}
}

// dayRows is the Usage page by day: the last usagehist.Days days over
// every record, newest first, idle days included, so a gap shows.
func dayRows(m *Model) []row {
	if m.usage == nil {
		return nil
	}
	days := m.usage.Daily(0, "", m.now())
	cut := partialBefore(m)
	var peak int64
	for _, d := range days {
		peak = max(peak, d.Charged)
	}
	rows := make([]row, 0, len(days))
	for i := len(days) - 1; i >= 0; i-- {
		d := days[i]
		t, _ := time.ParseInLocation("2006-01-02", d.ID, m.Loc)
		name := t.Format("Mon Jan 2")
		var nameSt term.Style
		if wd := t.Weekday(); wd == time.Saturday || wd == time.Sunday {
			nameSt = dim
		}
		if i == len(days)-1 {
			name, nameSt = "today", term.Style{Bold: true}
		}
		partial := d.ID <= cut
		if partial {
			name, nameSt = name+" …", dim
		}
		n := func(v int64) cell {
			if v == 0 || partial {
				return styled(num(float64(v)), dim)
			}
			return txt(num(float64(v)))
		}
		unknown := styled("0", dim)
		if d.Unknown > 0 {
			unknown = styled(num(float64(d.Unknown)), warn)
		}
		var bar float64
		if peak > 0 {
			bar = float64(d.Charged) / float64(peak)
		}
		tok := n(d.Charged)
		tok.st.Bold = true
		rows = append(rows, row{id: d.ID, name: name, shown: name, kind: "day",
			cells: []cell{styled(name, nameSt), n(d.Requests), tok, n(d.In), n(d.Cached), cachedShare(d),
				n(d.Out), n(d.Reasoning), unknown, {hbar: bar, color: term.Ansi256(141), meter: -1}}})
	}
	return rows
}

// partialBefore is the last date the read budget cut short, as Daily
// names it, or "" when the whole span was read: that day and those
// before it are missing records.
func partialBefore(m *Model) string {
	if m.usage == nil || !m.usage.Truncated() {
		return ""
	}
	from, _ := m.usage.Covers()
	if from.IsZero() {
		return ""
	}
	return from.In(m.Loc).Format("2006-01-02")
}

// cachedShare is the part of input served from the prefix cache.
func cachedShare(r usagehist.Row) cell {
	if r.In == 0 {
		return styled("–", dim)
	}
	return txt(fmt.Sprintf("%.0f%%", 100*float64(r.Cached)/float64(r.In)))
}

func usageRows(m *Model, which int) []row {
	var rows []row
	for _, u := range usageTable(m, which) {
		unknown := styled("0", dim)
		if u.d7.Unknown > 0 {
			unknown = styled(num(float64(u.d7.Unknown)), warn)
		}
		rows = append(rows, row{id: u.name, name: u.name, shown: m.usageShown(which, u.name), kind: "usage",
			sortv: []float64{float64(u.d7.Charged), float64(u.h24.Charged), float64(u.h1.Charged), 0},
			cells: []cell{txt(m.usageShown(which, u.name)), txt(num(float64(u.h1.Requests))), txt(num(float64(u.h1.Charged))),
				txt(num(float64(u.h24.Requests))), txt(num(float64(u.h24.Charged))), txt(num(float64(u.d7.Requests))),
				styled(num(float64(u.d7.Charged)), term.Style{Bold: true}), txt(num(float64(u.d7.In))), txt(num(float64(u.d7.Out))),
				txt(num(float64(u.d7.Cached))), txt(num(float64(u.d7.Reasoning))), unknown}})
	}
	return rows
}

// attnLimit is how many Attention lines Overview shows: a few, or with
// a pressed, up to half the screen.
func attnLimit(ui *UIState, total int) int {
	n := 2
	if ui.Height >= 34 {
		n = 5
	}
	if ui.AttnAll {
		n = max(n, ui.Height/2)
	}
	return min(total, n)
}

// attnRows are the Attention lines shown, as selectable rows. A line's
// id is its item and its place among that item's lines, so selection
// stays on it while the numbers in its text change.
func attnRows(m *Model, ui *UIState) []row {
	att := attention(m)
	att = att[:attnLimit(ui, len(att))]
	seen := map[string]int{}
	out := make([]row, 0, len(att))
	for _, a := range att {
		key := a.id
		if key == "" {
			key = a.text
		}
		seen[key]++
		r := row{id: fmt.Sprintf("attn:%s#%d", key, seen[key]), kind: "attn", name: a.text, shown: a.text, ref: a.id, st: a.st}
		out = append(out, r)
	}
	return out
}

// overviewRows are the dashboard's selectable items: the Attention lines
// shown, then the keys refused or busiest, then the Serving panel's rows.
func overviewRows(m *Model, ui *UIState) []row {
	out := attnRows(m, ui)
	lay := overviewPanels(m, ui)
	if lay.keys {
		// Keys rank by refusals, then rate: a key refused outright
		// completes nothing and would rank last by rate alone.
		keys := keyRows(m)
		slices.SortStableFunc(keys, func(a, b row) int {
			if c := cmp.Compare(b.sortv[0], a.sortv[0]); c != 0 {
				return c
			}
			return cmp.Compare(b.sortv[2], a.sortv[2])
		})
		for _, r := range keys[:min(lay.budget, len(keys))] {
			r.id = "key:" + r.id
			out = append(out, r)
		}
	}
	return append(out, lay.rows...)
}

// panels is how Overview lays out its middle band this frame.
type panels struct {
	keys, tree bool // the Keys box is drawn; Serving is a tree
	budget     int  // lines inside each box
	groups     []serving
	rows       []row
	more       int
}

// keysWidth is the Keys box's width beside a tree.
const keysWidth = 38

// overviewPanels lays out the Keys box and the Serving panel. A narrow
// terminal drops Keys, whose refusals Attention names anyway, so Serving
// gets the width; a short one gives Serving a line per model.
func overviewPanels(m *Model, ui *UIState) panels {
	p := panels{keys: ui.Width >= treeWidth, groups: servingGroups(m)}
	attn := attnLimit(ui, len(attention(m)))
	// Wide enough is the only test: a short terminal still gets the
	// tree's columns, and servingRows folds a model that does not fit
	// whole onto one line.
	p.tree = p.keys
	p.budget = overviewBudget(ui, attn, servingNeed(p.groups, p.tree))
	p.rows, p.more = servingRows(m, p.groups, p.budget, p.tree)
	return p
}

func topN(h int) int {
	if h >= 34 {
		return 5
	}
	return 3
}
