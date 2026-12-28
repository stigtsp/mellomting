// Package usagehist reads the accounting log, current and rotated, into
// hourly totals for `mellomting top`'s usage view (PLAN §43.2). It reads
// the file the daemon writes and nothing else: top stays a viewer, and
// the daemon serves no history.
//
// Rotated files follow deploy/mellomting.logrotate: usage.jsonl.1 plain
// (delaycompress), usage.jsonl.2.gz and older compressed. Files are read
// newest first, so when the byte budget runs out it is the oldest hours
// that are missing, and Covers says where the cut fell.
package usagehist

import (
	"bufio"
	"cmp"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	// Span is how far back hourly history is kept.
	Span = 7 * 24 * time.Hour
	// Days is how many days of daily totals are kept, today included;
	// a day costs one row per name, so they reach further back than
	// the hours do.
	Days = 31
	// Hours is the number of hourly buckets Hourly returns.
	Hours = int(Span / time.Hour)
	// MaxBytes bounds how much log one Open reads, decompressed.
	MaxBytes = 512 << 20
	// maxLine skips a line longer than any record the daemon writes.
	maxLine = 16 << 10
	// maxFiles bounds the rotated files looked for.
	maxFiles = 64
	// maxIDs bounds the distinct names per dimension; the rest fold
	// into OtherID. Model names come from connectors.
	maxIDs = 256
	// OtherID collects names past maxIDs.
	OtherID = "(other)"
	// maxPairs bounds the distinct pairs of names per pair of
	// dimensions; past it a new pair keeps its first name and folds
	// the second into OtherID, so a dimension pair holds at most
	// maxPairs+maxIDs+1 entries. Each entry is up to Hours rows of
	// about 100 bytes with map overhead, so the worst case — every
	// pair busy in every hour of the span — is about 3 × 769 × 168 ×
	// 100 B ≈ 39 MB in top's process; real logs are far sparser.
	maxPairs = 512
)

// pairDims are the dimension pairs Breakdown answers, first name first.
var pairDims = [3][2]Dim{{ByKey, ByModel}, {ByKey, ByServer}, {ByModel, ByServer}}

// Dim is what totals are grouped by.
type Dim int

// Dimensions.
const (
	ByKey Dim = iota
	ByModel
	ByServer
)

// Row is the totals of one key, model or server.
//
// Cached is the part of In the server served from its prefix cache, and
// Reasoning the part of Out a reasoning model spent thinking. Charged is
// what was settled against quota: In plus Out, or the reservation for a
// request whose usage was not reported (counted in Unknown).
type Row struct {
	ID                                                     string
	Requests, In, Out, Cached, Reasoning, Charged, Unknown int64
}

func (r *Row) add(o Row) {
	r.Requests += o.Requests
	r.In += o.In
	r.Out += o.Out
	r.Cached += o.Cached
	r.Reasoning += o.Reasoning
	r.Charged += o.Charged
	r.Unknown += o.Unknown
}

// History is the hourly totals read so far. It is not safe for
// concurrent use; top refreshes and renders from one goroutine.
type History struct {
	path   string
	budget int
	dims   [3]map[string]map[int64]*Row // id → unix hour → totals
	pairs  [len(pairDims)]map[[2]string]map[int64]*Row
	// days and dayTotal are the daily totals by name and over every
	// record, keyed by the local date as yyyymmdd, which sorts as dates.
	days      [3]map[string]map[int32]*Row
	dayTotal  map[int32]*Row
	loc       *time.Location
	hourBound time.Time // records before it are folded into days only
	from, to  time.Time
	truncated bool
	// connectorModels are the models a connector served, whose names carry
	// the connector key's namespace; bounded like the names.
	connectorModels map[string]bool

	// The current file's read position, and its identity to notice
	// rotation by rename.
	offset  int64
	info    os.FileInfo
	rotated os.FileInfo
	marker  string
}

// Open reads the accounting log at path and its rotations, with days in
// the local time zone.
func Open(path string, now time.Time) (*History, error) { return OpenIn(path, now, time.Local) }

// OpenIn is Open with days in loc.
func OpenIn(path string, now time.Time, loc *time.Location) (*History, error) {
	return open(path, now, MaxBytes, loc)
}

func open(path string, now time.Time, budget int, loc *time.Location) (*History, error) {
	if loc == nil {
		loc = time.Local
	}
	h := &History{path: path, budget: budget, loc: loc}
	return h, h.load(now)
}

// dayKey is t's local date as yyyymmdd.
func (h *History) dayKey(t time.Time) int32 {
	y, m, d := t.In(h.loc).Date()
	return int32(y*10000 + int(m)*100 + d)
}

// dayBound is the start of the oldest day kept.
func (h *History) dayBound(now time.Time) time.Time {
	noon := h.noon(now, -(Days - 1))
	y, m, d := noon.Date()
	t := time.Date(y, m, d, 0, 0, 0, 0, h.loc)
	// Where daylight saving starts at midnight that day has none, and Date
	// can answer with a time on the day before.
	for h.dayKey(t) < h.dayKey(noon) {
		t = t.Add(15 * time.Minute)
	}
	return t
}

// noon is 12:00 on the local day the given days after now's: a time every
// day has, for walking days by.
func (h *History) noon(now time.Time, days int) time.Time {
	y, m, d := now.In(h.loc).Date()
	return time.Date(y, m, d+days, 12, 0, 0, 0, h.loc)
}

func (h *History) load(now time.Time) error {
	for i := range h.dims {
		h.dims[i] = make(map[string]map[int64]*Row)
	}
	for i := range h.pairs {
		h.pairs[i] = make(map[[2]string]map[int64]*Row)
	}
	for i := range h.days {
		h.days[i] = make(map[string]map[int32]*Row)
	}
	h.connectorModels = make(map[string]bool)
	h.dayTotal = make(map[int32]*Row)
	h.hourBound = now.Add(-Span)
	h.from, h.to, h.truncated, h.offset, h.info = time.Time{}, time.Time{}, false, 0, nil

	f, err := os.Open(h.path)
	if err != nil {
		return err
	}
	defer f.Close()
	if h.info, err = f.Stat(); err != nil {
		return err
	}
	bound := h.dayBound(now)
	h.rotated, err = firstRotation(h.path)
	if err != nil {
		return err
	}
	left := h.budget
	// A live file larger than the budget is read from its tail, so what
	// the cut loses is its oldest records.
	var start int64
	if size := h.info.Size(); size > int64(left) {
		start = size - int64(left)
		if start, err = skipToLine(f, start, size); err != nil {
			return err
		}
		h.truncated = true
	}
	n, _, _, err := h.scan(io.LimitReader(f, h.info.Size()-start), bound, -1, true)
	if err != nil {
		return err
	}
	h.offset = start + n
	h.marker, err = cursorMarker(f, h.offset)
	if err != nil {
		return err
	}
	left -= int(n)
	cut := h.truncated
	for i := 1; i <= maxFiles && !cut && left > 0; i++ {
		rf, gz, err := openRotated(h.path, i)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return err
		}
		var r io.Reader = rf
		if gz {
			zr, err := gzip.NewReader(rf)
			if err != nil {
				rf.Close()
				break // a corrupt archive ends the history
			}
			r = zr
		}
		var read int64
		var newest time.Time
		read, newest, cut, err = h.scan(r, bound, left, false)
		rf.Close()
		if err != nil {
			break
		}
		left -= int(read)
		// A file wholly older than the span: the older ones are too.
		if newest.Before(bound) {
			break
		}
	}
	if cut || left <= 0 {
		h.truncated = true
	}
	return nil
}

// skipToLine positions f at the first line that starts at or after off
// and returns that offset.
func skipToLine(f *os.File, off, end int64) (int64, error) {
	if _, err := f.Seek(off-1, io.SeekStart); err != nil {
		return 0, err
	}
	pos := off - 1
	br := bufio.NewReader(io.LimitReader(f, end-pos))
	for {
		part, err := br.ReadSlice('\n')
		pos += int64(len(part))
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil && err != io.EOF {
			return 0, err
		}
		return f.Seek(pos, io.SeekStart)
	}
}

func openRotated(path string, i int) (*os.File, bool, error) {
	f, err := os.Open(fmt.Sprintf("%s.%d", path, i))
	if err == nil {
		return f, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	f, err = os.Open(fmt.Sprintf("%s.%d.gz", path, i))
	return f, true, err
}

// scan folds complete lines from r into the totals, reading at most
// budget bytes. It returns the bytes consumed (up to the last complete
// line, so a tail picks up a half-written record when it is finished),
// the newest record time seen, and whether the budget cut it short.
func (h *History) scan(r io.Reader, bound time.Time, budget int, tail bool) (int64, time.Time, bool, error) {
	br := bufio.NewReaderSize(r, maxLine)
	var consumed int64
	var newest time.Time
	for {
		if budget >= 0 && consumed >= int64(budget) {
			return consumed, newest, true, nil
		}
		line, err := br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			skipped := int64(len(line))
			for errors.Is(err, bufio.ErrBufferFull) {
				if budget >= 0 && consumed+skipped >= int64(budget) {
					return consumed + skipped, newest, true, nil
				}
				line, err = br.ReadSlice('\n')
				skipped += int64(len(line))
			}
			if err != nil {
				// An over-long line still being written: leave it.
				return consumed, newest, false, ignoreEOF(err)
			}
			consumed += skipped
			continue
		}
		if err != nil {
			// A last line without its newline is unfinished in the live
			// file; in a rotated one it is complete.
			if !tail && len(line) > 0 && errors.Is(err, io.EOF) {
				consumed += int64(len(line))
				if t, ok := h.fold(line, bound); ok && t.After(newest) {
					newest = t
				}
			}
			return consumed, newest, false, ignoreEOF(err)
		}
		consumed += int64(len(line))
		if t, ok := h.fold(line, bound); ok && t.After(newest) {
			newest = t
		}
	}
}

func ignoreEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

type record struct {
	Time    time.Time `json:"time"`
	KeyID   string    `json:"key_id"`
	Model   string    `json:"model"`
	Backend string    `json:"backend"`
	In      int64     `json:"input_tokens"`
	Out     int64     `json:"output_tokens"`
	Cached  int64     `json:"cached_tokens"`
	Charged int64     `json:"charged_tokens"`
	// Reasoning is reasoning_tokens, part of Out.
	Reasoning int64 `json:"reasoning_tokens"`
	// HTTPStatus is the reply's status; UsageStatus whether the
	// backend reported usage.
	HTTPStatus  int    `json:"status"`
	UsageStatus string `json:"usage_status"`
}

// fold adds one record. It reports the record's time, also for one
// older than bound, which is not added.
func (h *History) fold(line []byte, bound time.Time) (time.Time, bool) {
	var rec record
	if json.Unmarshal(line, &rec) != nil || rec.Time.IsZero() {
		return time.Time{}, false
	}
	if rec.Time.Before(bound) {
		return rec.Time, true
	}
	row := Row{Requests: 1, In: max(rec.In, 0), Out: max(rec.Out, 0), Cached: max(rec.Cached, 0),
		Reasoning: max(rec.Reasoning, 0), Charged: max(rec.Charged, 0)}
	// Unknown is a backend's success without a usage report. Logs from
	// before usage_status "none" also mark refusals and failures
	// unknown; their status tells them apart.
	if rec.UsageStatus == "unknown" && rec.HTTPStatus >= 200 && rec.HTTPStatus < 300 {
		row.Unknown = 1
	}
	if rest, ok := strings.CutPrefix(rec.Backend, legacyPrefix); ok {
		rec.Backend = connectorPrefix + rest
	}
	ids := [3]string{rec.KeyID, rec.Model, Server(rec.Backend)}
	day := h.dayKey(rec.Time)
	addAt(h.dayTotal, day, row)
	if h.from.IsZero() || rec.Time.Before(h.from) {
		h.from = rec.Time
	}
	if rec.Time.After(h.to) {
		h.to = rec.Time
	}
	hourly := !rec.Time.Before(h.hourBound)
	hour := rec.Time.Unix() / 3600
	for d, id := range ids {
		if id == "" {
			continue
		}
		dailyID := addGroup(h.days[d], id, OtherID, maxIDs, day, row)
		visible := dailyID == id
		if hourly {
			ids[d] = addGroup(h.dims[d], id, OtherID, maxIDs, hour, row)
			visible = visible || ids[d] == id
		}
		if Dim(d) == ByModel && visible && id != OtherID && strings.HasPrefix(rec.Backend, connectorPrefix) {
			h.connectorModels[id] = true
		}
	}
	if !hourly {
		return rec.Time, true
	}
	for p, dims := range pairDims {
		a, b := ids[dims[0]], ids[dims[1]]
		if a != "" && b != "" {
			addGroup(h.pairs[p], [2]string{a, b}, [2]string{a, OtherID}, maxPairs, hour, row)
		}
	}
	return rec.Time, true
}

// addGroup returns the retained key so breakdowns and redaction use the
// same identity as the count. Existing groups stay separate past the limit.
func addGroup[K comparable, T comparable](groups map[K]map[T]*Row, key, overflow K, limit int, period T, row Row) K {
	if groups[key] == nil && len(groups) >= limit {
		key = overflow
	}
	if groups[key] == nil {
		groups[key] = make(map[T]*Row)
	}
	addAt(groups[key], period, row)
	return key
}

// addAt adds row to the bucket of one hour or day.
func addAt[K comparable](buckets map[K]*Row, at K, row Row) {
	b := buckets[at]
	if b == nil {
		b = &Row{}
		buckets[at] = b
	}
	b.add(row)
}

var (
	attachment = regexp.MustCompile(`^(` + connectorPrefix + `.+)-[0-9]+$`)
	generated  = regexp.MustCompile(`^auto-(.+)-[0-9a-f]{12}$`)
)

// connectorPrefix starts every attachment's backend name (connector's
// backendPrefix); configured backends start auto-.
const connectorPrefix = "connector-"

// legacyPrefix is connectorPrefix before the rename from agents, read as
// it, so a connector's history does not split at the upgrade.
const legacyPrefix = "agent-"

// Server folds a backend name into the server it ran on. A configured
// server's backends are named auto-<server>-<hash of model and server>
// (config.defaultBackendName), and the name alone gives the server: a
// mapping through the current configuration loses the history of a
// server since removed or renamed, and splits a server's rows when a
// model change alters the hash. A connector attachment's name carries a
// sequence number that changes on every reconnect; it folds into one
// name per connector key.
func Server(backend string) string {
	if m := generated.FindStringSubmatch(backend); m != nil {
		return m[1]
	}
	if m := attachment.FindStringSubmatch(backend); m != nil {
		return m[1]
	}
	return backend
}

// copytruncate keeps the active inode. A new .1 identifies a rotation even
// when the writer has already grown past the previous cursor.
func firstRotation(path string) (os.FileInfo, error) {
	info, err := os.Stat(path + ".1")
	if errors.Is(err, os.ErrNotExist) {
		info, err = os.Stat(path + ".1.gz")
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
	}
	return info, err
}

// An in-place rewrite without a numbered archive can keep both inode and
// size. Remember up to one record immediately before the next read.
func cursorMarker(f *os.File, offset int64) (string, error) {
	n := min(offset, int64(maxLine))
	b := make([]byte, n)
	_, err := f.ReadAt(b, offset-n)
	return string(b), err
}

// Refresh reads what was appended since the last read. When the file
// was truncated (copytruncate) or replaced (rename rotation), it reads
// everything again, so a rotated record is counted once.
func (h *History) Refresh(now time.Time) error {
	f, err := os.Open(h.path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	rotated, err := firstRotation(h.path)
	if err != nil {
		return err
	}
	changed := (rotated != nil || h.rotated != nil) && !os.SameFile(rotated, h.rotated)
	delta := info.Size() - h.offset
	if changed || h.info == nil || !os.SameFile(info, h.info) || delta < 0 || delta > int64(h.budget) {
		return h.load(now)
	}
	marker, err := cursorMarker(f, h.offset)
	if err != nil {
		return err
	}
	if marker != h.marker {
		return h.load(now)
	}
	h.prune(now)
	if delta == 0 {
		return nil
	}
	if _, err := f.Seek(h.offset, io.SeekStart); err != nil {
		return err
	}
	h.hourBound = now.Add(-Span)
	n, _, _, err := h.scan(io.LimitReader(f, delta), h.dayBound(now), -1, true)
	h.offset += n
	h.info = info
	if err == nil && n > 0 {
		h.marker, err = cursorMarker(f, h.offset)
	}
	return err
}

// prune drops the days and hours that left their spans.
func (h *History) prune(now time.Time) {
	firstDay := h.dayKey(h.dayBound(now))
	for _, m := range h.days {
		for id, days := range m {
			for d := range days {
				if d < firstDay {
					delete(days, d)
				}
			}
			if len(days) == 0 {
				delete(m, id)
			}
		}
	}
	for d := range h.dayTotal {
		if d < firstDay {
			delete(h.dayTotal, d)
		}
	}
	first := firstHour(Span, now)
	for _, m := range h.dims {
		pruneHours(m, first)
	}
	for _, m := range h.pairs {
		pruneHours(m, first)
	}
	for id := range h.connectorModels {
		if h.days[ByModel][id] == nil && h.dims[ByModel][id] == nil {
			delete(h.connectorModels, id)
		}
	}
}

func pruneHours[K comparable](m map[K]map[int64]*Row, first int64) {
	for id, hours := range m {
		for hr := range hours {
			if hr < first {
				delete(hours, hr)
			}
		}
		if len(hours) == 0 {
			delete(m, id)
		}
	}
}

// firstHour is the oldest clock hour, as a unix hour, of a window
// ending at now. A window of N hours is the current, partial clock hour
// and the N-1 before it, so it never reaches further back than window:
// counting from the clock hour that holds now-window summed N+1 hours,
// so "1H" at 10:20 held 80 minutes. Hourly's buckets are these hours,
// so a window's total is the sum of its last N entries.
func firstHour(window time.Duration, now time.Time) int64 {
	n := int64((window + time.Hour - 1) / time.Hour)
	return now.Unix()/3600 - max(n, 1) + 1
}

// Totals sums each name's hours within window of now (see firstHour),
// largest charge first.
func (h *History) Totals(dim Dim, window time.Duration, now time.Time) []Row {
	first := firstHour(window, now)
	var out []Row
	for id, hours := range h.dims[dim] {
		r := Row{ID: id}
		for hr, b := range hours {
			if hr >= first {
				r.add(*b)
			}
		}
		if r.Requests > 0 {
			out = append(out, r)
		}
	}
	sortRows(out)
	return out
}

func sortRows(rows []Row) {
	slices.SortFunc(rows, func(a, b Row) int {
		if c := cmp.Compare(b.Charged, a.Charged); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

// Breakdown sums, within window of now (see firstHour), the usage of
// one name split by a second dimension: the models and servers a key
// used, or the keys behind a model. Rows are named in dimension by,
// largest charge first; nil when dim and by are the same.
//
// Names past maxIDs are OtherID here as in Totals. Past maxPairs a new
// pair's second name is OtherID, so in that case the second name's own
// breakdown misses what folded and its first name shows it as OtherID.
func (h *History) Breakdown(dim Dim, id string, by Dim, window time.Duration, now time.Time) []Row {
	p, mine := -1, 0
	for i, d := range pairDims {
		switch {
		case d[0] == dim && d[1] == by:
			p, mine = i, 0
		case d[0] == by && d[1] == dim:
			p, mine = i, 1
		}
	}
	if p < 0 {
		return nil
	}
	first := firstHour(window, now)
	sums := map[string]*Row{}
	for k, hours := range h.pairs[p] {
		if k[mine] != id {
			continue
		}
		other := k[1-mine]
		r := sums[other]
		if r == nil {
			r = &Row{ID: other}
			sums[other] = r
		}
		for hr, b := range hours {
			if hr >= first {
				r.add(*b)
			}
		}
	}
	var out []Row
	for _, r := range sums {
		if r.Requests > 0 {
			out = append(out, *r)
		}
	}
	sortRows(out)
	return out
}

// Hourly returns one name's last Hours hours, oldest first; the last
// entry is the current hour.
func (h *History) Hourly(dim Dim, id string, now time.Time) [Hours]Row {
	var out [Hours]Row
	cur := now.Unix() / 3600
	for hr, b := range h.dims[dim][id] {
		if i := Hours - 1 - int(cur-hr); i >= 0 && i < Hours {
			out[i] = *b
			out[i].ID = id
		}
	}
	return out
}

// Daily is one name's last Days days, oldest first, the last being
// today; an empty id gives the totals over every record. Each row's ID
// is its date, as 2006-01-02.
func (h *History) Daily(dim Dim, id string, now time.Time) [Days]Row {
	src := h.dayTotal
	if id != "" {
		src = h.days[dim][id]
	}
	var out [Days]Row
	for i := range Days {
		t := h.noon(now, i-(Days-1))
		if b := src[h.dayKey(t)]; b != nil {
			out[i] = *b
		}
		out[i].ID = t.Format("2006-01-02")
	}
	return out
}

// OnDay is each name's totals on date (2006-01-02, as Daily names its
// rows) in dim, largest charge first; nil for a date not kept.
func (h *History) OnDay(dim Dim, date string) []Row {
	t, err := time.ParseInLocation("2006-01-02 15", date+" 12", h.loc)
	if err != nil {
		return nil
	}
	day := h.dayKey(t)
	var out []Row
	for id, days := range h.days[dim] {
		if b := days[day]; b != nil {
			r := *b
			r.ID = id
			out = append(out, r)
		}
	}
	sortRows(out)
	return out
}

// DayNames lists every name with a record in the last Days days in dim,
// largest charge first.
func (h *History) DayNames(dim Dim) []Row {
	var out []Row
	for id, days := range h.days[dim] {
		r := Row{ID: id}
		for _, b := range days {
			r.add(*b)
		}
		out = append(out, r)
	}
	sortRows(out)
	return out
}

// Covers is the time of the oldest and newest record read.
func (h *History) Covers() (from, to time.Time) { return h.from, h.to }

// ConnectorModels are the models an attached connector served, in no order.
func (h *History) ConnectorModels() []string { return slices.Collect(maps.Keys(h.connectorModels)) }

// Truncated reports whether the byte budget stopped the read before the
// span was covered.
func (h *History) Truncated() bool { return h.truncated }
