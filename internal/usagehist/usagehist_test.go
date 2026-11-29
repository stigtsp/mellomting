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

func TestFoldsAgentAttachments(t *testing.T) {
	p := filepath.Join(t.TempDir(), "usage.jsonl")
	write(t, p, line(now, "k", "m", "agent-lab-3", 1, 1, 2, "exact"),
		line(now, "k", "m", "agent-lab-7", 1, 1, 2, "exact"),
		line(now, "k", "m", "qwen@gpu1", 1, 1, 2, "exact"))
	h, _ := Open(p, now)
	rows := h.Totals(ByServer, time.Hour, now)
	if r := total(rows, "agent-lab"); r.Requests != 2 || len(rows) != 2 {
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
	h, err := open(p, now, 2*len(old[0]))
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
	h, err := open(p, now, 3*len(lines[0]))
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
