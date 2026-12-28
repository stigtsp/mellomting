package usagehist

import (
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 11, 18, 12, 30, 0, 0, time.UTC)

func line(t time.Time, key, model, backend string, in, out, charged int64, status string) string {
	return fmt.Sprintf(`{"time":%q,"request_id":"r","key_id":%q,"model":%q,"backend":%q,"status":200,`+
		`"input_tokens":%d,"output_tokens":%d,"total_tokens":%d,"cached_tokens":1,"usage_status":%q,"charged_tokens":%d}`+"\n",
		t.Format(time.RFC3339Nano), key, model, backend, in, out, in+out, status, charged)
}

func write(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Join(lines, "")), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeGz(t *testing.T, path string, lines ...string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := gzip.NewWriter(f)
	zw.Write([]byte(strings.Join(lines, "")))
	zw.Close()
	f.Close()
}

func total(rows []Row, id string) Row {
	for _, r := range rows {
		if r.ID == id {
			return r
		}
	}
	return Row{}
}

func TestReadsRotatedGzip(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "usage.jsonl")
	write(t, p, line(now.Add(-time.Hour), "k1", "m", "b", 10, 5, 15, "exact"))
	write(t, p+".1", line(now.Add(-25*time.Hour), "k1", "m", "b", 1, 1, 2, "exact"))
	writeGz(t, p+".2.gz", line(now.Add(-49*time.Hour), "k1", "m", "b", 2, 2, 4, "unknown"))
	h, err := Open(p, now)
	if err != nil {
		t.Fatal(err)
	}
	r := total(h.Totals(ByKey, 7*24*time.Hour, now), "k1")
	if r.Requests != 3 || r.In != 13 || r.Out != 8 || r.Charged != 21 || r.Unknown != 1 || r.Cached != 3 {
		t.Fatalf("row %+v", r)
	}
	from, to := h.Covers()
	if got := to.Sub(from); got < 47*time.Hour || got > 49*time.Hour {
		t.Fatalf("covers %v..%v", from, to)
	}
	if r := total(h.Totals(ByKey, 24*time.Hour, now), "k1"); r.Requests != 1 {
		t.Fatalf("24h window %+v", r)
	}
	hours := h.Hourly(ByKey, "k1", now)
	if hours[167].Requests != 0 || hours[166].Requests != 1 || hours[167-25].Requests != 1 {
		t.Fatalf("hourly placement wrong: %+v %+v", hours[166], hours[167-25])
	}
}

func TestSevenDayBound(t *testing.T) {
	p := filepath.Join(t.TempDir(), "usage.jsonl")
	write(t, p, line(now.Add(-8*24*time.Hour), "k1", "m", "b", 1, 1, 2, "exact"),
		line(now.Add(-time.Minute), "k1", "m", "b", 1, 1, 2, "exact"))
	h, err := Open(p, now)
	if err != nil {
		t.Fatal(err)
	}
	if r := total(h.Totals(ByKey, 30*24*time.Hour, now), "k1"); r.Requests != 1 {
		t.Fatalf("old record counted: %+v", r)
	}
}

func TestTailAppendsAndRotation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "usage.jsonl")
	a := line(now.Add(-time.Minute), "k1", "m", "b", 1, 1, 2, "exact")
	write(t, p, a)
	h, err := Open(p, now)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	b := line(now, "k1", "m", "b", 1, 1, 2, "exact")
	f.WriteString(b + b[:20]) // a whole line and half of the next
	f.Close()
	if err := h.Refresh(now); err != nil {
		t.Fatal(err)
	}
	if r := total(h.Totals(ByKey, time.Hour, now), "k1"); r.Requests != 2 {
		t.Fatalf("after append %+v", r)
	}
	f, _ = os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(b[20:])
	f.Close()
	h.Refresh(now)
	if r := total(h.Totals(ByKey, time.Hour, now), "k1"); r.Requests != 3 {
		t.Fatalf("completed partial line: %+v", r)
	}
	// copytruncate: the content moves to .1 and the current file empties.
	data, _ := os.ReadFile(p)
	write(t, p+".1", string(data))
	write(t, p)
	if err := h.Refresh(now); err != nil {
		t.Fatal(err)
	}
	if r := total(h.Totals(ByKey, time.Hour, now), "k1"); r.Requests != 3 {
		t.Fatalf("after rotation %+v (double count or loss)", r)
	}
}

func TestFoldsConnectorAttachments(t *testing.T) {
	p := filepath.Join(t.TempDir(), "usage.jsonl")
	// agent-: the prefix before the rename, from a log written then.
	write(t, p, line(now, "k", "m", "agent-lab-3", 1, 1, 2, "exact"),
		line(now, "k", "m", "connector-lab-7", 1, 1, 2, "exact"),
		line(now, "k", "m", "qwen@gpu1", 1, 1, 2, "exact"))
	h, _ := Open(p, now)
	rows := h.Totals(ByServer, time.Hour, now)
	if r := total(rows, "connector-lab"); r.Requests != 2 || len(rows) != 2 {
		t.Fatalf("rows %+v", rows)
	}
}

func TestByteBound(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "usage.jsonl")
	write(t, p, line(now.Add(-time.Hour), "k1", "m", "b", 1, 1, 2, "exact"))
	var old []string
	for range 200 {
		old = append(old, line(now.Add(-30*time.Hour), "k1", "m", "b", 1, 1, 2, "exact"))
	}
	write(t, p+".1", old...)
	h, err := open(p, now, 2*len(old[0]), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	r := total(h.Totals(ByKey, 7*24*time.Hour, now), "k1")
	if r.Requests >= 201 || r.Requests < 1 {
		t.Fatalf("budget ignored: %+v", r)
	}
	if from, _ := h.Covers(); !from.After(now.Add(-30*time.Hour - time.Second)) {
		t.Fatalf("covers from %v", from)
	}
	if !h.Truncated() {
		t.Fatal("cut not reported")
	}
}

func TestCorruptLinesSkipped(t *testing.T) {
	p := filepath.Join(t.TempDir(), "usage.jsonl")
	write(t, p, "not json\n", `{"time":"bogus"}`+"\n", strings.Repeat("x", 100<<10)+"\n",
		line(now, "k1", "m", "b", 1, 1, 2, "exact"))
	h, err := Open(p, now)
	if err != nil {
		t.Fatal(err)
	}
	if r := total(h.Totals(ByKey, time.Hour, now), "k1"); r.Requests != 1 {
		t.Fatalf("row %+v", r)
	}
}

func TestMissingFile(t *testing.T) {
	if _, err := Open(filepath.Join(t.TempDir(), "none.jsonl"), now); err == nil {
		t.Fatal("missing accounting file not reported")
	}
}

// An unrotated log larger than the budget loses its oldest records, not
// its newest, and tailing continues from its end.
func TestLargeCurrentFileKeepsNewest(t *testing.T) {
	p := filepath.Join(t.TempDir(), "usage.jsonl")
	var lines []string
	for range 100 {
		lines = append(lines, line(now.Add(-30*time.Hour), "old", "m", "b", 1, 1, 2, "exact"))
	}
	lines = append(lines, line(now.Add(-time.Minute), "new", "m", "b", 1, 1, 2, "exact"))
	write(t, p, lines...)
	h, err := open(p, now, 3*len(lines[0]), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	rows := h.Totals(ByKey, Span, now)
	if total(rows, "new").Requests != 1 || total(rows, "old").Requests > 3 || !h.Truncated() {
		t.Fatalf("rows %+v truncated=%v", rows, h.Truncated())
	}
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(line(now, "new", "m", "b", 1, 1, 2, "exact"))
	f.Close()
	h.Refresh(now)
	if r := total(h.Totals(ByKey, Span, now), "new"); r.Requests != 2 {
		t.Fatalf("tail after cut %+v", r)
	}
}

type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// A run without newlines, such as a decompressed bomb in a rotated
// file, is skipped within the byte budget, not read to its end.
func TestLongLineSkipKeepsBudget(t *testing.T) {
	c := &countReader{r: strings.NewReader(strings.Repeat("x", 10<<20))}
	h := &History{}
	_, _, cut, err := h.scan(c, now.Add(-Span), 64<<10, false)
	if err != nil || !cut || c.n > 64<<10+2*maxLine {
		t.Fatalf("read %d bytes, cut %v, err %v", c.n, cut, err)
	}
}

// A configured server's generated backend names fold into the server
// from the name alone, so its history survives the server leaving the
// configuration or a model change altering the hash.
func TestFoldsGeneratedBackends(t *testing.T) {
	p := filepath.Join(t.TempDir(), "usage.jsonl")
	write(t, p, line(now, "k", "m1", "auto-gpu-1-6a1d0c3e9b27", 1, 1, 2, "exact"),
		line(now, "k", "m2", "auto-gpu-1-0f9e8d7c6b5a", 1, 1, 2, "exact"),
		line(now, "k", "m", "auto-short-6a1d0c3e9b2", 1, 1, 2, "exact"),
		line(now, "k", "m", "auto-upper-6A1D0C3E9B27", 1, 1, 2, "exact"))
	h, _ := Open(p, now)
	rows := h.Totals(ByServer, time.Hour, now)
	if r := total(rows, "gpu-1"); r.Requests != 2 {
		t.Fatalf("rows %+v", rows)
	}
	// Not the generated shape: kept as written.
	for _, id := range []string{"auto-short-6a1d0c3e9b2", "auto-upper-6A1D0C3E9B27"} {
		if total(rows, id).Requests != 1 {
			t.Errorf("%s folded: %+v", id, rows)
		}
	}
}

func TestBreakdown(t *testing.T) {
	p := filepath.Join(t.TempDir(), "usage.jsonl")
	write(t, p,
		line(now, "k1", "m1", "auto-gpu1-6a1d0c3e9b27", 1, 1, 2, "exact"),
		line(now, "k1", "m1", "auto-gpu2-6a1d0c3e9b27", 1, 1, 5, "exact"),
		line(now, "k1", "m2", "auto-gpu1-0f9e8d7c6b5a", 1, 1, 3, "exact"),
		line(now, "k2", "m1", "connector-lab-4", 1, 1, 7, "exact"),
		line(now.Add(-2*time.Hour), "k2", "m2", "connector-lab-4", 1, 1, 1, "exact"))
	h, err := Open(p, now)
	if err != nil {
		t.Fatal(err)
	}
	got := func(dim Dim, id string, by Dim, window time.Duration) string {
		var s []string
		for _, r := range h.Breakdown(dim, id, by, window, now) {
			s = append(s, fmt.Sprintf("%s:%d/%d", r.ID, r.Requests, r.Charged))
		}
		return strings.Join(s, " ")
	}
	for _, c := range []struct {
		dim    Dim
		id     string
		by     Dim
		window time.Duration
		want   string
	}{
		{ByKey, "k1", ByModel, Span, "m1:2/7 m2:1/3"},
		{ByKey, "k1", ByServer, Span, "gpu1:2/5 gpu2:1/5"},
		{ByModel, "m1", ByKey, Span, "k1:2/7 k2:1/7"},
		{ByServer, "connector-lab", ByModel, Span, "m1:1/7 m2:1/1"},
		{ByServer, "connector-lab", ByModel, time.Hour, "m1:1/7"},
		{ByModel, "m2", ByServer, Span, "gpu1:1/3 connector-lab:1/1"},
		{ByKey, "k1", ByKey, Span, ""},
		{ByKey, "nobody", ByModel, Span, ""},
	} {
		if g := got(c.dim, c.id, c.by, c.window); g != c.want {
			t.Errorf("Breakdown(%d, %s, %d, %v) = %q, want %q", c.dim, c.id, c.by, c.window, g, c.want)
		}
	}
}

// Past maxPairs a new pair folds its second name, so the pairs stay
// bounded and each first name's total is kept.
func TestBreakdownBounded(t *testing.T) {
	p := filepath.Join(t.TempDir(), "usage.jsonl")
	var lines []string
	for i := range maxPairs + 100 {
		lines = append(lines, line(now, fmt.Sprintf("k%d", i%10), fmt.Sprintf("m%d", i), "b", 1, 1, 1, "exact"))
	}
	write(t, p, lines...)
	h, err := Open(p, now)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(h.pairs[0]); n > maxPairs+maxIDs+1 {
		t.Fatalf("%d key/model pairs", n)
	}
	var sum int64
	other := false
	for _, r := range h.Breakdown(ByKey, "k3", ByModel, Span, now) {
		sum += r.Requests
		other = other || r.ID == OtherID
	}
	if want := total(h.Totals(ByKey, Span, now), "k3").Requests; sum != want || !other {
		t.Fatalf("k3 breakdown sums to %d (other %v), total %d", sum, other, want)
	}
}

// Unknown counts only a backend's success without usage: not a refusal,
// a failure, or a request with none due, whatever an older log called
// them.
func TestUnknownOnlyForSuccessWithoutUsage(t *testing.T) {
	p := filepath.Join(t.TempDir(), "usage.jsonl")
	rec := func(status int, usage string) string {
		return fmt.Sprintf(`{"time":%q,"key_id":"k1","model":"m","backend":"b","status":%d,"usage_status":%q,"charged_tokens":0}`+"\n",
			now.Format(time.RFC3339Nano), status, usage)
	}
	write(t, p, rec(200, "unknown"), rec(400, "unknown"), rec(429, "unknown"), rec(502, "unknown"),
		rec(200, "none"), rec(503, "none"), rec(200, "exact"))
	h, err := Open(p, now)
	if err != nil {
		t.Fatal(err)
	}
	if r := total(h.Totals(ByKey, time.Hour, now), "k1"); r.Requests != 7 || r.Unknown != 1 {
		t.Fatalf("row %+v, want 7 requests and 1 unknown", r)
	}
}

// A window of N hours is the current clock hour and the N-1 before it,
// at every point in the hour: never the hour before as well.
func TestWindowsAreWholeClockHours(t *testing.T) {
	for _, at := range []time.Time{
		time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC),
		time.Date(2026, 11, 18, 12, 30, 0, 0, time.UTC),
		time.Date(2026, 11, 18, 12, 59, 59, 0, time.UTC),
	} {
		p := filepath.Join(t.TempDir(), "usage.jsonl")
		cur := at.Truncate(time.Hour)
		write(t, p,
			line(cur, "k1", "m", "b", 1, 1, 2, "exact"),
			line(cur.Add(-time.Second), "k1", "m", "b", 1, 1, 2, "exact"),
			line(cur.Add(-23*time.Hour), "k1", "m", "b", 1, 1, 2, "exact"),
			line(cur.Add(-23*time.Hour-time.Second), "k1", "m", "b", 1, 1, 2, "exact"),
			line(cur.Add(-167*time.Hour), "k1", "m", "b", 1, 1, 2, "exact"))
		h, err := Open(p, at)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			window time.Duration
			want   int64
		}{{time.Hour, 1}, {24 * time.Hour, 3}, {Span, 5}} {
			if r := total(h.Totals(ByKey, c.window, at), "k1"); r.Requests != c.want {
				t.Errorf("at %s, %v window: %d requests, want %d", at.Format("15:04:05"), c.window, r.Requests, c.want)
			}
		}
		var sum int64
		for _, r := range h.Hourly(ByKey, "k1", at) {
			sum += r.Requests
		}
		if r := total(h.Totals(ByKey, Span, at), "k1"); r.Requests != sum {
			t.Errorf("at %s: span total %d, hourly sum %d", at.Format("15:04:05"), r.Requests, sum)
		}
	}
}

// Days are local dates and reach back Days days, past the hourly span;
// the total row counts every record; reasoning tokens are summed.
func TestDaily(t *testing.T) {
	oslo, err := time.LoadLocation("Europe/Oslo")
	if err != nil {
		t.Skip(err)
	}
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, oslo)
	p := filepath.Join(t.TempDir(), "usage.jsonl")
	reasoning := `{"time":"` + now.Add(-time.Hour).UTC().Format(time.RFC3339) + `","key_id":"k1","model":"m","backend":"b","input_tokens":5,"output_tokens":7,"reasoning_tokens":4,"charged_tokens":12,"status":200,"usage_status":"exact"}` + "\n"
	write(t, p,
		// 23:30 UTC on the 27th is 00:30 on the 28th in Oslo.
		line(time.Date(2026, 11, 27, 23, 30, 0, 0, time.UTC), "k1", "m", "b", 1, 1, 2, "exact"),
		line(now.AddDate(0, 0, -20), "k2", "m", "b", 10, 10, 20, "exact"),
		line(now.AddDate(0, 0, -40), "k1", "m", "b", 1, 1, 2, "exact"),
		line(now.Add(-time.Minute), "", "m", "b", 1, 1, 2, "exact"),
		reasoning)
	h, err := OpenIn(p, now, oslo)
	if err != nil {
		t.Fatal(err)
	}
	days := h.Daily(ByKey, "k1", now)
	if days[Days-1].ID != "2026-11-29" || days[Days-2].ID != "2026-11-28" {
		t.Fatalf("dates %s %s", days[Days-2].ID, days[Days-1].ID)
	}
	if days[Days-2].Requests != 1 || days[Days-1].Reasoning != 4 || days[Days-1].Out != 7 {
		t.Fatalf("k1 days: %+v %+v", days[Days-2], days[Days-1])
	}
	if d := h.Daily(ByKey, "k2", now)[Days-1-20]; d.Charged != 20 {
		t.Fatalf("20 days back: %+v", d)
	}
	if r := total(h.Totals(ByKey, Span, now), "k2"); r.Requests != 0 {
		t.Fatalf("a 20-day-old record in the hourly totals: %+v", r)
	}
	var all int64
	for _, d := range h.Daily(ByKey, "", now) {
		all += d.Requests
	}
	if all != 4 { // the 40-day-old record is out; the keyless one is in
		t.Fatalf("total requests %d, want 4", all)
	}
	if on := h.OnDay(ByKey, "2026-11-28"); len(on) != 1 || on[0].ID != "k1" || on[0].Requests != 1 {
		t.Fatalf("on the 28th: %+v", on)
	}
	if on := h.OnDay(ByModel, "2026-11-29"); len(on) != 1 || on[0].Requests != 2 {
		t.Fatalf("models today: %+v", on)
	}
	if names := h.DayNames(ByKey); len(names) != 2 || names[0].ID != "k2" {
		t.Fatalf("names %+v", names)
	}
}

// Daylight saving starts at midnight in these zones, so the day has no
// 00:00.
func TestDailyAcrossMissingMidnight(t *testing.T) {
	for zone, gap := range map[string]string{"America/Santiago": "2026-09-06", "America/Havana": "2026-03-08"} {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Skip(err)
		}
		noon, err := time.ParseInLocation("2006-01-02 15", gap+" 12", loc)
		if err != nil {
			t.Fatal(err)
		}
		for _, after := range []int{0, 1, Days - 1} { // the last has the gap as the oldest day
			now := noon.AddDate(0, 0, after)
			p := filepath.Join(t.TempDir(), "usage.jsonl")
			var lines []string
			for i := range Days {
				day := now.AddDate(0, 0, i-(Days-1))
				lines = append(lines, line(day, "k", "m", "b", 0, 0, int64(100+i), "exact"))
			}
			write(t, p, lines...)
			h, err := OpenIn(p, now, loc)
			if err != nil {
				t.Fatal(err)
			}
			for i, d := range h.Daily(ByKey, "k", now) {
				want := now.AddDate(0, 0, i-(Days-1)).Format("2006-01-02")
				if d.ID != want || d.Charged != int64(100+i) {
					t.Errorf("%s, %d days after: row %d is %s with %d, want %s with %d", zone, after, i, d.ID, d.Charged, want, 100+i)
				}
				if on := h.OnDay(ByKey, want); len(on) != 1 || on[0].Charged != int64(100+i) {
					t.Errorf("%s, %d days after: on %s: %+v", zone, after, want, on)
				}
			}
		}
	}
}

func TestRefreshAfterCopytruncateRegrows(t *testing.T) {
	p := filepath.Join(t.TempDir(), "usage.jsonl")
	a := line(now, "k", "m", "s", 1, 1, 2, "exact")
	write(t, p, a)
	h, err := Open(p, now)
	if err != nil {
		t.Fatal(err)
	}
	write(t, p+".1", a)
	write(t, p, a, a)
	if err := h.Refresh(now); err != nil {
		t.Fatal(err)
	}
	if got := total(h.Totals(ByKey, time.Hour, now), "k").Requests; got != 3 {
		t.Fatalf("count after rotation = %d, want 3", got)
	}
}

func TestRefreshAfterLargeAppend(t *testing.T) {
	p := filepath.Join(t.TempDir(), "usage.jsonl")
	a := line(now, "k", "m", "s", 1, 1, 2, "exact")
	write(t, p, a)
	h, err := open(p, now, len(a)*2, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	write(t, p, strings.Repeat(a, 5))
	if err := h.Refresh(now); err != nil {
		t.Fatal(err)
	}
	if got := total(h.Totals(ByKey, time.Hour, now), "k").Requests; got != 2 || !h.Truncated() {
		t.Fatalf("count = %d, truncated = %v", got, h.Truncated())
	}
}

func TestConnectorModelRetention(t *testing.T) {
	p := filepath.Join(t.TempDir(), "usage.jsonl")
	var rows strings.Builder
	for i := range maxIDs {
		rows.WriteString(line(now, "k", fmt.Sprintf("old/model%d", i), "connector-old-1", 1, 1, 2, "exact"))
	}
	write(t, p, rows.String())
	h, err := Open(p, now)
	if err != nil {
		t.Fatal(err)
	}
	later := now.AddDate(0, 0, Days+1)
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.WriteString(f, line(later, "k", "new/model", "connector-new-1", 1, 1, 2, "exact"))
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Refresh(later); err != nil {
		t.Fatal(err)
	}
	if got := h.ConnectorModels(); len(got) != 1 || got[0] != "new/model" {
		t.Fatalf("retained models = %v", got)
	}
}

func TestRefreshAfterCompressedRotation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "usage.jsonl")
	a := line(now, "k", "m", "s", 1, 1, 2, "exact")
	write(t, p, a)
	h, err := Open(p, now)
	if err != nil {
		t.Fatal(err)
	}
	writeGz(t, p+".1.gz", a)
	write(t, p, a, a)
	if err := h.Refresh(now); err != nil {
		t.Fatal(err)
	}
	if got := total(h.Totals(ByKey, time.Hour, now), "k").Requests; got != 3 {
		t.Fatalf("count after compressed rotation = %d, want 3", got)
	}
}

func TestRefreshAfterUnarchivedRewrite(t *testing.T) {
	for _, count := range []int{1, 2} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "usage.jsonl")
			write(t, p, line(now, "a", "m", "s", 1, 1, 2, "exact"))
			h, err := Open(p, now)
			if err != nil {
				t.Fatal(err)
			}
			write(t, p, strings.Repeat(line(now, "b", "m", "s", 1, 1, 2, "exact"), count))
			if err := h.Refresh(now); err != nil {
				t.Fatal(err)
			}
			if rows := h.Totals(ByKey, time.Hour, now); len(rows) != 1 || rows[0].ID != "b" || rows[0].Requests != int64(count) {
				t.Fatalf("after rewrite: %+v", rows)
			}
		})
	}
}
