package topview

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"mellomting/internal/adminapi"
	"mellomting/internal/logging"
	"mellomting/internal/topview/term"
	"mellomting/internal/usagehist"
)

// logCap bounds the records top keeps: more than the daemon's ring, so
// scrolling back is not cut short while the daemon evicts.
const logCap = 5000

// logState is the daemon's log as top has read it.
type logState struct {
	entries []logging.Entry // oldest first
	seq     int64           // the last seq read; the next poll asks after it
	on      bool            // the daemon sends records
	missed  uint64          // records evicted by the daemon before top read them
}

func (l *logState) apply(st adminapi.Stats) {
	if st.LogsFirst == 0 {
		return
	}
	l.on = true
	if l.seq > 0 && st.LogsFirst > uint64(l.seq)+1 {
		l.missed += st.LogsFirst - uint64(l.seq) - 1
	}
	for _, e := range st.Logs {
		if int64(e.Seq) <= l.seq {
			continue
		}
		l.entries = append(l.entries, e)
		l.seq = int64(e.Seq)
	}
	if n := len(l.entries) - logCap; n > 0 {
		l.entries = append(l.entries[:0], l.entries[n:]...)
	}
}

// logProblems counts the log's errors and warnings within d of now,
// auth rejections aside, with the latest message of each.
func (m *Model) logProblems(d time.Duration) (errs, warns int, lastErr, lastWarn string) {
	from := m.now().Add(-d).UnixMilli()
	for i := len(m.logs.entries) - 1; i >= 0; i-- {
		e := &m.logs.entries[i]
		if e.TimeMillis < from {
			break
		}
		switch {
		case e.Level == "ERROR":
			if errs == 0 {
				lastErr = e.Msg
			}
			errs++
		case e.Level == "WARN" && e.Msg != "auth rejected":
			if warns == 0 {
				lastWarn = e.Msg
			}
			warns++
		}
	}
	return
}

// LogsAfter is the last log record read, for the next poll.
func (m *Model) LogsAfter() int64 { return m.logs.seq }

// Log levels the v key cycles through.
// Access lines are hidden at first: the Requests page lists finished
// requests better, and at any load they would bury everything else.
var logLevels = [...]string{"everything", "no access lines", "warnings and errors", "errors"}

const defaultLogLevel = 1

func levelRank(l string) int {
	switch l {
	case "DEBUG":
		return 0
	case "WARN":
		return 2
	case "ERROR":
		return 3
	}
	return 1
}

func (ui *UIState) logShown(e *logging.Entry) bool {
	switch ui.LogLevel {
	case 1:
		return e.Msg != logging.AccessMsg
	case 2:
		return levelRank(e.Level) >= 2
	case 3:
		return levelRank(e.Level) >= 3
	}
	return true
}

func attr(e *logging.Entry, k string) string {
	for _, a := range e.Attrs {
		if a.Key == k {
			return a.Value
		}
	}
	return ""
}

// logRows are the shown records, oldest first; a record repeated
// exactly, time aside, folds into the first with a count.
func logRows(m *Model, ui *UIState) []row {
	rows := make([]row, 0, len(m.logs.entries))
	var last string
	for i := range m.logs.entries {
		e := &m.logs.entries[i]
		if !ui.logShown(e) {
			continue
		}
		// Runs fold on what was written, not on what redaction leaves.
		key := e.Level + "\x00" + logKey(e)
		if len(rows) > 0 && key == last {
			r := &rows[len(rows)-1]
			r.count++
			r.cells[2].segs = m.logSegs(e, r.count)
			r.cells[0] = txt(m.logTime(e.TimeMillis)) // the newest of the run
			continue
		}
		last = key
		text := m.logText(e)
		rows = append(rows, row{id: strconv.FormatUint(e.Seq, 10), name: text, shown: text, kind: "log", count: 1,
			cells: []cell{txt(m.logTime(e.TimeMillis)), styled(levelTag(e.Level)), {meter: -1, segs: m.logSegs(e, 1)}}})
	}
	return rows
}

// logTime is a record's clock time, with the date when not today.
func (m *Model) logTime(ms int64) string {
	t := time.UnixMilli(ms).In(m.Loc)
	if y, mo, d := t.Date(); m.now().Year() != y || m.now().Month() != mo || m.now().Day() != d {
		return t.Format("Jan 02 15:04")
	}
	return t.Format("15:04:05.000")
}

func levelTag(l string) (string, term.Style) {
	switch l {
	case "DEBUG":
		return "DBG", dim
	case "WARN":
		return "WRN", term.Style{FG: warn.FG, Bold: true}
	case "ERROR":
		return "ERR", term.Style{FG: bad.FG, Bold: true}
	}
	return "INF", term.Style{FG: term.Ansi256(75)}
}

// logKey tells repeats apart.
func logKey(e *logging.Entry) string {
	var b strings.Builder
	b.WriteString(e.Msg)
	for _, a := range e.Attrs {
		b.WriteString("\x00" + a.Key + "\x00" + a.Value)
	}
	return b.String()
}

// logText is a record as one line of plain text, as shown, for the
// filter.
func (m *Model) logText(e *logging.Entry) string {
	var b strings.Builder
	b.WriteString(e.Msg)
	for _, a := range e.Attrs {
		b.WriteString(" " + a.Key + "=" + quote(m.logValue(a.Key, a.Value)))
	}
	return b.String()
}

func quote(v string) string {
	if v == "" || strings.ContainsAny(v, " \"=") {
		return strconv.Quote(v)
	}
	return v
}

// logSegs styles a record's line: the message, then its fields with the
// names dimmed and the values that say something went wrong coloured.
// The access line is summarised instead; its detail has every field.
func (m *Model) logSegs(e *logging.Entry, count int) []seg {
	var out []seg
	if count > 1 {
		out = append(out, seg{fmt.Sprintf("×%d ", count), term.Style{FG: warn.FG, Bold: true}})
	}
	msgSt := term.Style{Bold: true}
	if e.Level == "ERROR" {
		msgSt.FG = bad.FG
	}
	if e.Msg == logging.AccessMsg {
		return append(out, m.accessSegs(e)...)
	}
	out = append(out, seg{e.Msg, msgSt})
	for _, a := range e.Attrs {
		out = append(out, seg{"  " + a.Key + "=", dim}, seg{quote(m.logValue(a.Key, a.Value)), valueStyle(a.Key, a.Value)})
	}
	return out
}

func valueStyle(k, v string) term.Style {
	switch k {
	case "error", "error_class", "class", "reason":
		if v != "ok" && v != "" {
			return bad
		}
	case "status":
		if n, _ := strconv.Atoi(v); n >= 500 {
			return bad
		} else if n >= 400 {
			return warn
		}
	}
	return term.Style{}
}

// accessSegs summarise the access line, most telling first so a narrow
// terminal cuts the least: how it ended, how long it took, who, which
// model on which server, the endpoint.
func (m *Model) accessSegs(e *logging.Entry) []seg {
	status, class := attr(e, "status"), attr(e, "error_class")
	st := valueStyle("status", status)
	if st == (term.Style{}) {
		st = good
	}
	out := []seg{{status, st}}
	if class != "" && class != "ok" {
		out = append(out, seg{" " + class, valueStyle("error_class", class)})
	}
	if d, err := strconv.ParseInt(attr(e, "duration_ms"), 10, 64); err == nil {
		out = append(out, seg{fmt.Sprintf(" %6s", dur(ms(d))), term.Style{}})
	}
	out = append(out, seg{"  " + m.nameT(attr(e, "key_name")), term.Style{Bold: true}})
	if pm := attr(e, "public_model"); pm != "" {
		out = append(out, seg{"  " + m.modelT(pm), term.Style{}})
	}
	if b := attr(e, "backend"); b != "" {
		out = append(out, seg{" → " + m.serverT(usagehist.Server(b)), term.Style{}})
	}
	if ep := attr(e, "endpoint"); ep != "" {
		_, path, _ := strings.Cut(ep, " ")
		out = append(out, seg{"  " + strings.TrimPrefix(path, "/v1/"), dim})
	}
	if in, out2 := attr(e, "tokens_in"), attr(e, "tokens_out"); in != "" && in != "0" || out2 != "" && out2 != "0" {
		out = append(out, seg{"  tokens " + in + " → " + out2, dim})
	}
	if r := attr(e, "retry_count"); r != "" && r != "0" {
		out = append(out, seg{"  retried " + r, warn})
	}
	return out
}

// logValue is a field's value as shown: masked, with redaction on, for
// what the field is. The fields are the daemon's (proxy.go's access
// line, agent/edge.go, httpapi); one top does not know is scanned for
// every learned name, so text it cannot classify fails closed. The
// message itself is a constant in the daemon's source and never names
// anyone.
func (m *Model) logValue(k, v string) string {
	switch k {
	case "key_id", "key_name", "key", "agent", "namespace":
		return m.nameT(v)
	case "backend", "server":
		return m.serverT(v)
	case "public_model", "model":
		return m.modelT(v)
	case "models": // agent/edge.go's modelSummary: name(ctx n),...
		parts := strings.Split(v, ",")
		for i, p := range parts {
			parts[i] = m.modelT(p)
		}
		return strings.Join(parts, ",")
	case "request_id", "endpoint", "status", "duration_ms", "bytes_in", "bytes_out", "tokens_in", "tokens_out",
		"tokens_total", "usage_status", "retry_count", "queue_ms", "error_class", "class", "reason", "suppressed",
		"path", "address", "network", "version", "tls", "mode", "signal",
		// Constant or the daemon's own text; an address in one is still
		// masked by show.
		"hint", "host", "upstream", "edge", "component", "role", "count":
		return v
	}
	return m.scanT(v)
}

func (m *Model) logEntry(id string) *logging.Entry {
	seq, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return nil
	}
	for i := len(m.logs.entries) - 1; i >= 0; i-- {
		if m.logs.entries[i].Seq == seq {
			return &m.logs.entries[i]
		}
	}
	return nil
}

// logDetail is every field of a record, values wrapped to the width.
func (f *frame) logDetail(r row, w int) []line {
	e := f.m.logEntry(strings.TrimPrefix(r.id, "log:"))
	if e == nil {
		return []line{plain("no longer held; top keeps the last %d records", logCap)}
	}
	tag, st := levelTag(e.Level)
	when := time.UnixMilli(e.TimeMillis).In(f.m.Loc).Format("2006-01-02 15:04:05.000 -07:00")
	head := line{{tag + " ", st}, {when, dim}}
	if r.count > 1 {
		head = append(head, seg{fmt.Sprintf(" · %d times in a row, this the first", r.count), warn})
	}
	out := []line{head, {{e.Msg, term.Style{Bold: true}}}}
	// Two columns of fields where they fit, so the access line's
	// nineteen fit the box.
	cols := 1
	if w >= 100 && len(e.Attrs) > 6 {
		cols = 2
	}
	cw := (w - 2*(cols-1)) / cols
	per := (len(e.Attrs) + cols - 1) / cols
	var parts [2][]line
	for c := range cols {
		as := e.Attrs[min(c*per, len(e.Attrs)):min((c+1)*per, len(e.Attrs))]
		kw := 0
		for _, a := range as {
			kw = max(kw, term.Width(a.Key))
		}
		vw := max(cw-kw-2, 12)
		for _, a := range as {
			// Redacted before it is wrapped: a name cut at the wrap no
			// longer matches what the redactor learned. Masking keeps
			// the rune count, so the wrap is the same either way.
			v := []rune(f.m.show(f.ui, f.m.logValue(a.Key, a.Value)))
			for first := true; first || len(v) > 0; first = false {
				n := min(len(v), vw)
				k := ""
				if first {
					k = a.Key
				}
				parts[c] = append(parts[c], line{{fmt.Sprintf("%-*s  ", kw, k), dim},
					{fmt.Sprintf("%-*s", vw, string(v[:n])), valueStyle(a.Key, a.Value)}})
				v = v[n:]
			}
		}
	}
	for i := range max(len(parts[0]), len(parts[1])) {
		var l line
		for c := range cols {
			if c > 0 {
				l = append(l, seg{"  ", term.Style{}})
			}
			if i < len(parts[c]) {
				l = append(l, parts[c][i]...)
			} else {
				l = append(l, seg{strings.Repeat(" ", cw), term.Style{}})
			}
		}
		out = append(out, l)
	}
	if id := attr(e, "request_id"); id != "" {
		out = append(out, line{{"= shows every line of this request", dim}})
	}
	return out
}

// logsTitle says what the page holds and whether it follows the end.
func (f *frame) logsTitle(rows []row, sel int) string {
	l := &f.m.logs
	t := "Logs"
	if len(l.entries) > 0 {
		from := "from " + f.m.logTime(l.entries[0].TimeMillis)
		if l.entries[0].Seq == 1 {
			from = "since the daemon started, " + f.m.logTime(l.entries[0].TimeMillis)
		}
		t += " · " + from
	}
	if f.ui.LogLevel > 0 {
		t += " · " + logLevels[f.ui.LogLevel] + " (v)"
	}
	switch {
	case len(rows) == 0:
	case f.ui.LogFollow:
		t += " · following"
	default:
		t += fmt.Sprintf(" · paused, %d newer below", len(rows)-1-sel)
	}
	if l.missed > 0 {
		t += fmt.Sprintf(" · %d records lost before top read them", l.missed)
	}
	if f.ui.Filter != "" || f.ui.Filtering {
		t += " · filter " + f.ui.Filter
	}
	return t
}

// logColumns are the Logs page's columns.
func logColumns() []col {
	return []col{{title: "TIME", w: 12}, {title: "LVL", w: 3}, {title: "MESSAGE", w: 20, flex: true}}
}

// filterToRequest narrows the page to the selected record's request.
func (ui *UIState) filterToRequest(m *Model) {
	rows := viewRows(m, ui)
	if len(rows) == 0 {
		return
	}
	if e := m.logEntry(rows[ui.selected(rows)].id); e != nil {
		if id := attr(e, "request_id"); id != "" {
			// Every level, or the request's own access line, hidden
			// by default, would be missing from what = promises.
			ui.Filter, ui.LogLevel = id, 0
		}
	}
}
