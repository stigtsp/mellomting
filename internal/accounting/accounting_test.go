package accounting

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseUsageChat(t *testing.T) {
	body := []byte(`{"id":"x","choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":3},"completion_tokens_details":{"reasoning_tokens":2}}}`)
	u := ParseUsage(body)
	if !u.Present {
		t.Fatal("expected present usage")
	}
	if u.Input != 10 || u.Output != 5 || u.Total != 15 || u.Cached != 3 || u.Reasoning != 2 {
		t.Fatalf("unexpected usage: %+v", u)
	}
}

func TestParseUsageResponses(t *testing.T) {
	body := []byte(`{"id":"resp_1","output":[{"type":"message"}],"usage":{"input_tokens":20,"output_tokens":7,"total_tokens":27,"input_tokens_details":{"cached_tokens":9},"output_tokens_details":{"reasoning_tokens":4}}}`)
	u := ParseUsage(body)
	if !u.Present {
		t.Fatal("expected present usage")
	}
	if u.Input != 20 || u.Output != 7 || u.Total != 27 || u.Cached != 9 || u.Reasoning != 4 {
		t.Fatalf("unexpected usage: %+v", u)
	}
}

func TestParseUsageNestedResponse(t *testing.T) {
	// The Responses streaming final event nests usage under "response".
	body := []byte(`{"type":"response.completed","response":{"id":"r","usage":{"input_tokens":3,"output_tokens":4,"total_tokens":7}}}`)
	u := ParseUsage(body)
	if !u.Present || u.Input != 3 || u.Output != 4 || u.Total != 7 {
		t.Fatalf("unexpected usage: %+v", u)
	}
}

func TestParseUsageNone(t *testing.T) {
	u := ParseUsage([]byte(`{"id":"x","choices":[{"message":{"content":"hi"}}]}`))
	if u.Present {
		t.Fatal("expected no usage")
	}
	if u := ParseUsage([]byte(``)); u.Present {
		t.Fatal("expected no usage for empty body")
	}
}

func TestParseUsageZeroIsNotPresent(t *testing.T) {
	u := ParseUsage([]byte(`{"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`))
	if u.Present {
		t.Fatal("all-zero usage must not count as present")
	}
}

func TestParseStreamChunk(t *testing.T) {
	u, reported := ParseStreamChunk([]byte(`{"id":"c","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`))
	if !reported || !u.Present || u.Input != 1 || u.Output != 2 {
		t.Fatalf("unexpected usage: %+v", u)
	}
}

func TestQuotaWindows(t *testing.T) {
	now := time.Date(2026, 8, 20, 15, 30, 0, 0, time.UTC)
	q := &Quota{clock: func() time.Time { return now }}
	lim := WindowLimit{TokensPerHour: 100, TokensPerDay: 1000}

	// Admit with settled 0 and reservation 50 fits.
	if ok, _ := q.Admit("k", lim, 50, now); !ok {
		t.Fatal("expected admit")
	}
	q.Settle("k", 60, now)
	// 60 settled + 50 reservation = 110 > 100 hour limit.
	if ok, reason := q.Admit("k", lim, 50, now); ok {
		t.Fatal("expected reject")
	} else if reason != "tokens_per_hour" {
		t.Fatalf("expected hour reject, got %q", reason)
	}
	// Day window still fits within 60+50.
	if ok, _ := q.Admit("k", WindowLimit{TokensPerDay: 1000}, 50, now); !ok {
		t.Fatal("expected day admit")
	}
}

func TestQuotaHourRollover(t *testing.T) {
	t0 := time.Date(2026, 8, 20, 15, 30, 0, 0, time.UTC)
	t1 := time.Date(2026, 8, 20, 16, 0, 0, 0, time.UTC)
	q := &Quota{}
	q.Settle("k", 80, t0)
	lim := WindowLimit{TokensPerHour: 100}
	if ok, _ := q.Admit("k", lim, 50, t0); ok {
		t.Fatal("expected reject before rollover")
	}
	// New hour window resets.
	if ok, _ := q.Admit("k", lim, 50, t1); !ok {
		t.Fatal("expected admit after hour rollover")
	}
}

func TestQuotaUnlimited(t *testing.T) {
	q := &Quota{}
	if ok, _ := q.Admit("k", WindowLimit{}, 1<<30, time.Now()); !ok {
		t.Fatal("no limits must always admit")
	}
}

func TestQuotaReplay(t *testing.T) {
	now := time.Date(2026, 8, 20, 15, 30, 0, 0, time.UTC)
	dir := t.TempDir()
	path := filepath.Join(dir, "usage.jsonl")

	write := func(r Record) {
		b, _ := json.Marshal(r)
		f, _ := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
		_, _ = f.Write(append(b, '\n'))
		_ = f.Close()
	}
	// A record in the current hour/day.
	write(Record{Time: now, KeyID: "k", TotalTokens: 40})
	// A record in an earlier hour and earlier day — must not count.
	write(Record{Time: now.Add(-2 * time.Hour), KeyID: "k", TotalTokens: 999})
	write(Record{Time: now.Add(-30 * time.Hour), KeyID: "k", TotalTokens: 999})

	q := &Quota{clock: func() time.Time { return now }}
	if err := q.Replay(path, 1<<20); err != nil {
		t.Fatalf("replay: %v", err)
	}
	lim := WindowLimit{TokensPerHour: 50, TokensPerDay: 100}
	if ok, _ := q.Admit("k", lim, 20, now); ok {
		t.Fatal("expected reject: 40 settled in hour")
	}
	if ok, _ := q.Admit("k", WindowLimit{TokensPerHour: 60}, 20, now); !ok {
		t.Fatal("expected admit within remaining hour")
	}
	if ok, _ := q.Admit("k", WindowLimit{TokensPerDay: 50}, 10, now); ok {
		t.Fatal("expected reject: 40 settled in day")
	}
}

// FIX-28: the startup replay path also skips an over-long line rather
// than buffering it without bound, and later records still replay.
func TestQuotaReplaySkipsOverlongLine(t *testing.T) {
	now := time.Date(2026, 8, 20, 15, 30, 0, 0, time.UTC)
	dir := t.TempDir()
	path := filepath.Join(dir, "usage.jsonl")

	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(Record{Time: now, KeyID: "k", TotalTokens: 40})
	_, _ = f.Write(append(b, '\n'))
	// A line longer than maxAccountingLine of garbage between two records.
	_, _ = f.Write(make([]byte, maxAccountingLine+4096))
	_, _ = f.WriteString("\n")
	b2, _ := json.Marshal(Record{Time: now, KeyID: "k", TotalTokens: 10})
	_, _ = f.Write(append(b2, '\n'))
	_ = f.Close()

	q := &Quota{clock: func() time.Time { return now }}
	// maxBytes is larger than the whole file, so the full-scan path runs
	// and the over-long line sits between two replays.
	if err := q.Replay(path, 4<<20); err != nil {
		t.Fatalf("replay: %v", err)
	}
	lim := WindowLimit{TokensPerHour: 49}
	if ok, _ := q.Admit("k", lim, 0, now); ok {
		t.Fatal("expected reject: 50 tokens replayed, over-long line skipped")
	}
	if ok, _ := q.Admit("k", WindowLimit{TokensPerHour: 60}, 9, now); !ok {
		t.Fatal("expected admit within the replayed 50-token hour")
	}
}

func TestParseUsageClampsExtremes(t *testing.T) {
	// A single bogus MaxInt64 total_tokens must be clamped, not accepted
	// verbatim, so it can never wrap a quota window negative (T-X11).
	body := []byte(`{"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":9223372036854775807}}`)
	u := ParseUsage(body)
	if !u.Present {
		t.Fatal("expected usage present")
	}
	if u.Total != maxUsageTokens {
		t.Fatalf("total = %d, want clamped %d", u.Total, maxUsageTokens)
	}
	if u.Input != 1 || u.Output != 1 {
		t.Fatalf("input/output mangled: %+v", u)
	}
	// Negative values are clamped to 0, not subtracted from quota.
	neg := ParseUsage([]byte(`{"usage":{"prompt_tokens":-3,"completion_tokens":-2,"total_tokens":-5}}`))
	if StatusOf(neg) != UsageUnknown {
		t.Fatalf("negative counts must trigger the unknown-usage charge: %+v", neg)
	}
	if neg.Input != 0 || neg.Output != 0 || neg.Total != 0 {
		t.Fatalf("negatives not clamped: %+v", neg)
	}
}

func TestSatAddNegative(t *testing.T) {
	// FIX-07/N4: a negative addend must never wrap to MaxInt64 via the
	// overflow guard's own arithmetic.
	if got := satAdd(0, -1); got != 0 {
		t.Fatalf("satAdd(0,-1) = %d, want 0", got)
	}
	if got := satAdd(100, -5); got != 95 {
		t.Fatalf("satAdd(100,-5) = %d, want 95", got)
	}
	if got := satAdd(5, -10); got != 0 {
		t.Fatalf("satAdd(5,-10) = %d, want 0 (floored)", got)
	}
	// The positive overflow behaviour is unchanged.
	if got := satAdd(math.MaxInt64, 1); got != math.MaxInt64 {
		t.Fatalf("satAdd(MaxInt64,1) = %d, want MaxInt64", got)
	}
	if got := satAdd(1, math.MaxInt64); got != math.MaxInt64 {
		t.Fatalf("satAdd(1,MaxInt64) = %d, want MaxInt64", got)
	}
	if got := satAdd(math.MaxInt64, -1); got != math.MaxInt64-1 {
		t.Fatalf("satAdd(MaxInt64,-1) = %d, want MaxInt64-1", got)
	}
}

func TestQuotaMaxInt64DoesNotVoidWindow(t *testing.T) {
	now := time.Now()
	u := ParseUsage([]byte(`{"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":9223372036854775807}}`))
	q := &Quota{}
	q.Settle("k", u.Total, now)
	lim := WindowLimit{TokensPerHour: 1000, TokensPerDay: 2000}
	// The key must remain quota-bound: admission with a reservation must
	// reject, never admit because an overflow wrapped the counter.
	if ok, _ := q.Admit("k", lim, 1, now); ok {
		t.Fatal("expected reject: clamped MaxInt64 exceeds window")
	}
	// A second settle saturates rather than wrapping negative.
	q.Settle("k", u.Total, now)
	if ok, _ := q.Admit("k", lim, 1, now); ok {
		t.Fatal("expected reject after second settle: counter must not wrap")
	}
}

func TestQuotaReplayChargedTokens(t *testing.T) {
	// A conservatively-charged unknown-usage record (total_tokens 0 but
	// charged_tokens set) must replay to the same settled state so a
	// restart does not reset the quota (PLAN §39, §40).
	now := time.Date(2026, 8, 20, 15, 30, 0, 0, time.UTC)
	dir := t.TempDir()
	path := filepath.Join(dir, "usage.jsonl")
	b, _ := json.Marshal(Record{Time: now, KeyID: "k", TotalTokens: 0, ChargedTokens: 40})
	f, _ := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	_, _ = f.Write(append(b, '\n'))
	_ = f.Close()

	q := &Quota{clock: func() time.Time { return now }}
	if err := q.Replay(path, 1<<20); err != nil {
		t.Fatalf("replay: %v", err)
	}
	// 40 charged settled: an hour limit below 40 must reject.
	if ok, _ := q.Admit("k", WindowLimit{TokensPerHour: 39}, 0, now); ok {
		t.Fatal("expected reject: 40 charged settled exceeds hour limit 39")
	}
	if ok, _ := q.Admit("k", WindowLimit{TokensPerHour: 41}, 0, now); !ok {
		t.Fatal("expected admit within remaining hour")
	}
}

func TestQuotaReplayMissingFile(t *testing.T) {
	q := &Quota{}
	if err := q.Replay(filepath.Join(t.TempDir(), "nope.jsonl"), 1<<20); err != nil {
		t.Fatalf("missing file should not error: %v", err)
	}
}

func TestQuotaReplayTail(t *testing.T) {
	now := time.Date(2026, 8, 20, 15, 30, 0, 0, time.UTC)
	dir := t.TempDir()
	path := filepath.Join(dir, "usage.jsonl")
	var f *os.File
	f, _ = os.Create(path)
	// Many old records, one current.
	for range 500 {
		b, _ := json.Marshal(Record{Time: now.Add(-5 * time.Hour), KeyID: "old", TotalTokens: 10})
		_, _ = f.Write(append(b, '\n'))
	}
	b, _ := json.Marshal(Record{Time: now, KeyID: "k", TotalTokens: 30})
	_, _ = f.Write(append(b, '\n'))
	_ = f.Close()

	q := &Quota{clock: func() time.Time { return now }}
	// Replay only the tail (small budget), so only the final record
	// (and possibly part of the last old record) is seen.
	if err := q.Replay(path, 2000); err != nil {
		t.Fatalf("replay: %v", err)
	}
	lim := WindowLimit{TokensPerHour: 40}
	if ok, _ := q.Admit("k", lim, 20, now); ok {
		t.Fatal("expected reject: current record replayed")
	}
}

func TestWriterEnqueueAndDrain(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "usage.jsonl")
	w, err := NewWriter(WriterConfig{Path: path, QueueSize: 8, FSync: "every"})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	for i := range 5 {
		w.Enqueue(Record{KeyID: "k", TotalTokens: int64(i + 1), Time: time.Now()})
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	f, _ := os.Open(path)
	defer f.Close()
	var lines int
	var total int64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r Record
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("bad line: %v", err)
		}
		lines++
		total += r.TotalTokens
	}
	if lines != 5 || total != 15 {
		t.Fatalf("expected 5 lines/15 tokens, got %d/%d", lines, total)
	}
}

func TestWriterDropAndAlert(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "usage.jsonl")
	w, err := NewWriter(WriterConfig{Path: path, QueueSize: 2, FSync: "never"})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	// Fill the queue; further Enqueue calls must not block and must drop.
	for range 100 {
		w.Enqueue(Record{KeyID: "k", TotalTokens: 1, Time: time.Now()})
	}
	if w.Dropped() == 0 {
		t.Fatal("expected some dropped records")
	}
	_ = w.Close()
}

// TestOverflowAlertCadence reproduces the review's sim (T-M6): 200
// simulated seconds of drops must produce alerts at the configured
// cadence (not 0). lastAlert starts at 0 and the timestamps are real
// Unix seconds (non-zero), so a CAS that expects `now` as the old value
// would never match and the alert would never fire.
func TestOverflowAlertCadence(t *testing.T) {
	w := &Writer{}
	base := time.Now().Unix()
	var alerts int
	for sec := 0; sec < 200; sec += 5 {
		if w.alertDue(base + int64(sec)) {
			alerts++
		}
	}
	if alerts == 0 {
		t.Fatal("overflow alert never fired (T-M6 regression)")
	}
	want := 200/alertCadence + 1 // alerts at 0, 30, ..., 180
	if alerts != want {
		t.Fatalf("alerts = %d, want %d (cadence %ds)", alerts, want, alertCadence)
	}
	// lastAlert must have advanced past the final alert.
	if w.lastAlert.Load() < base+180+alertCadence {
		t.Fatalf("lastAlert did not advance: %d", w.lastAlert.Load())
	}
}

// TestOverflowAlertFirstDropFires is the minimal T-M6 regression: the
// very first drop (lastAlert == 0) must fire an alert. Before the fix
// the CompareAndSwap compared against `now`, which never equals the
// initial 0, so the alert could never fire.
func TestOverflowAlertFirstDropFires(t *testing.T) {
	w := &Writer{}
	if !w.alertDue(time.Now().Unix()) {
		t.Fatal("first drop did not fire an alert (T-M6 regression)")
	}
	// Within the cadence no further alert fires.
	if w.alertDue(time.Now().Unix()) {
		t.Fatal("alert fired again within the cadence")
	}
}

func TestWriterMissingDirFailsClosed(t *testing.T) {
	if _, err := NewWriter(WriterConfig{Path: filepath.Join(t.TempDir(), "no", "such", "dir", "usage.jsonl")}); err == nil {
		t.Fatal("expected error for missing directory")
	}
}

func TestWriterOverflowKnobGoverns(t *testing.T) {
	// T-Q7: accounting.overflow is threaded from config into the writer
	// and fails closed on a policy the writer does not implement, so the
	// parsed knob actually governs the writer.
	if _, err := NewWriter(WriterConfig{Path: filepath.Join(t.TempDir(), "u.jsonl"), Overflow: "panic"}); err == nil {
		t.Fatal("unsupported overflow policy accepted")
	}
	w, err := NewWriter(WriterConfig{Path: filepath.Join(t.TempDir(), "u.jsonl"), Overflow: "drop-and-alert"})
	if err != nil {
		t.Fatalf("drop-and-alert writer: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

// T-T6: the dropped counter must be exercised through the real Enqueue
// path (queue-full drops), not by poking w.dropped directly, which only
// re-tests sync/atomic. Race many Enqueues against a tiny queue and
// assert the accounting invariant: every record is either written to the
// file or counted dropped — never lost.
func TestWriterDroppedCounterRealPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	w, err := NewWriter(WriterConfig{Path: path, QueueSize: 2, FSync: "never"})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	const total = 2000
	var wg sync.WaitGroup
	for range total {
		wg.Go(func() {
			w.Enqueue(Record{KeyID: "k", TotalTokens: 1, Time: time.Now()})
		})
	}
	wg.Wait()
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var written int64
	for ln := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		if ln != "" {
			written++
		}
	}
	dropped := w.Dropped()
	if dropped == 0 {
		t.Fatal("expected some records dropped through the real queue-full path")
	}
	if written+dropped != total {
		t.Fatalf("written(%d)+dropped(%d) = %d, want %d (accounting lost records)", written, dropped, written+dropped, total)
	}
}

// T-M11: records submitted after Close() must be counted as dropped, not
// silently vanish into a queue the consumer has already left.
func TestWriterEnqueueAfterCloseCountsDropped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	w, err := NewWriter(WriterConfig{Path: path, QueueSize: 8, FSync: "never"})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	w.Enqueue(Record{KeyID: "k", TotalTokens: 1, Time: time.Now()})
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if w.Dropped() != 0 {
		t.Fatalf("pre-close record dropped: %d", w.Dropped())
	}
	for range 3 {
		w.Enqueue(Record{KeyID: "k", TotalTokens: 1, Time: time.Now()})
	}
	if w.Dropped() != 3 {
		t.Fatalf("records after Close() must count as dropped, got %d", w.Dropped())
	}
}

// Every record raced against Close is either written or counted
// dropped: none is queued after the drain and lost.
func TestWriterCloseRaceLosesNothing(t *testing.T) {
	for range 50 {
		path := filepath.Join(t.TempDir(), "usage.jsonl")
		w, err := NewWriter(WriterConfig{Path: path, QueueSize: 1024, FSync: "never"})
		if err != nil {
			t.Fatal(err)
		}
		const senders, each = 8, 50
		var wg sync.WaitGroup
		for range senders {
			wg.Go(func() {
				for range each {
					w.Enqueue(Record{KeyID: "k", TotalTokens: 1, Time: time.Now()})
				}
			})
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := int64(bytes.Count(data, []byte("\n"))) + w.Dropped(); got != senders*each {
			t.Fatalf("written + dropped = %d, want %d", got, senders*each)
		}
	}
}

// T-M11: Close must surface the final-sync error (e.g. ENOSPC) instead of
// discarding it. /dev/full makes every write and sync fail, exactly the
// full-disk class of failure the final-sync path must report.
func TestWriterCloseSurfacesFinalSyncError(t *testing.T) {
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("/dev/full unavailable")
	}
	w, err := NewWriter(WriterConfig{Path: "/dev/full", QueueSize: 4, FSync: "never"})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	w.Enqueue(Record{KeyID: "k", TotalTokens: 1, Time: time.Now()})
	if err := w.Close(); err == nil {
		t.Fatal("Close must surface the final-sync error, got nil")
	}
}

// Quota windows must only ever advance. Rolling on any *different* key
// also rolled backwards, zeroing the counter and handing out a fresh
// quota — and that needs no clock change: Admit and Settle each sample
// time.Now() at the call site and then contend for the quota lock, so a
// goroutine that sampled just before an hour boundary can take the lock
// after one that sampled just after it.
func TestQuotaWindowNeverRollsBackwards(t *testing.T) {
	lim := WindowLimit{TokensPerHour: 100}
	base := time.Date(2026, 1, 1, 16, 0, 0, 0, time.UTC)

	t.Run("wall clock steps backwards", func(t *testing.T) {
		q := NewQuota()
		q.Settle("k", 100, base)
		if ok, _ := q.Admit("k", lim, 1, base); ok {
			t.Fatal("admitted at the limit")
		}
		if ok, _ := q.Admit("k", lim, 100, base.Add(-time.Hour)); ok {
			t.Fatal("a backwards clock step handed out a fresh hourly quota")
		}
	})

	t.Run("straggler settle across the boundary", func(t *testing.T) {
		q := NewQuota()
		now := base                         // 16:00:00.000
		late := base.Add(-time.Millisecond) // 15:59:59.999, sampled first, applied later
		q.Settle("k", 90, now)
		if ok, _ := q.Admit("k", lim, 20, now); ok {
			t.Fatal("admitted past the limit")
		}
		q.Settle("k", 1, late)
		if ok, _ := q.Admit("k", lim, 20, now); ok {
			t.Fatal("a late settle from the previous hour reset the current window")
		}
	})

	t.Run("forward rollover still resets", func(t *testing.T) {
		q := NewQuota()
		q.Settle("k", 100, base)
		if ok, _ := q.Admit("k", lim, 1, base); ok {
			t.Fatal("admitted at the limit")
		}
		if ok, _ := q.Admit("k", lim, 100, base.Add(time.Hour)); !ok {
			t.Fatal("the next hour did not get a fresh quota")
		}
	})
}

// The tail window discards its first line because it is usually a
// fragment — but when the window happens to start exactly on a record
// boundary that line is whole, and dropping it silently under-counts the
// quota by one record.
func TestReplayKeepsWholeFirstLineWhenWindowIsAligned(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "usage.jsonl")
	now := time.Now().UTC()

	line := func(tokens int64) string {
		b, err := json.Marshal(Record{
			Time: now, KeyID: "k", ChargedTokens: tokens, TotalTokens: tokens,
			UsageStatus: UsageExact,
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\n"
	}
	first, second := line(11), line(22)
	if err := os.WriteFile(path, []byte(first+second), 0o600); err != nil {
		t.Fatal(err)
	}

	// A window of exactly the second line starts on the boundary, so the
	// second record is whole and must be counted.
	q := NewQuota()
	if err := q.Replay(path, int64(len(second))); err != nil {
		t.Fatal(err)
	}
	lim := WindowLimit{TokensPerHour: 22}
	if ok, _ := q.Admit("k", lim, 1, now); ok {
		t.Fatal("the aligned first line was discarded: 22 tokens were not replayed")
	}
}

func TestQuotaUsage(t *testing.T) {
	q := NewQuota()
	now := time.Date(2026, 11, 18, 13, 25, 0, 0, time.UTC)
	q.Settle("k1", 100, now)
	hour, day, hr, dr := q.Usage("k1", now)
	if hour != 100 || day != 100 {
		t.Fatalf("usage hour=%d day=%d", hour, day)
	}
	if !hr.Equal(time.Date(2026, 11, 18, 14, 0, 0, 0, time.UTC)) || !dr.Equal(time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("resets %v %v", hr, dr)
	}
	if hour, _, _, _ := q.Usage("k1", now.Add(time.Hour)); hour != 0 {
		t.Fatalf("next hour still shows %d", hour)
	}
	if h, d, _, _ := q.Usage("unknown", now); h != 0 || d != 0 {
		t.Fatal("unknown key has usage")
	}
	var nilQ *Quota
	if h, _, _, _ := nilQ.Usage("k1", now); h != 0 {
		t.Fatal("nil quota has usage")
	}
}

func TestWriterSeparatesTornTail(t *testing.T) {
	now := time.Now()
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	if err := os.WriteFile(path, []byte(`{"time":`), 0600); err != nil {
		t.Fatal(err)
	}
	w, err := NewWriter(WriterConfig{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	w.Enqueue(Record{Time: now, KeyID: "k", ChargedTokens: 500})
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	q := &Quota{clock: func() time.Time { return now }}
	if err := q.Replay(path, 1<<20); err != nil {
		t.Fatal(err)
	}
	if h, d, _, _ := q.Usage("k", now); h != 500 || d != 500 {
		t.Fatalf("replayed hour=%d day=%d", h, d)
	}
}

func TestQuotaReplayRotations(t *testing.T) {
	now := time.Date(2026, 8, 20, 15, 30, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	line := func(id string, at time.Time, n int64) string {
		b, err := json.Marshal(Record{RequestID: id, Time: at, KeyID: "k", ChargedTokens: n})
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\n"
	}
	write := func(suffix, data string) {
		t.Helper()
		if strings.HasSuffix(suffix, ".gz") {
			var buf bytes.Buffer
			z := gzip.NewWriter(&buf)
			if _, err := z.Write([]byte(data)); err != nil {
				t.Fatal(err)
			}
			if err := z.Close(); err != nil {
				t.Fatal(err)
			}
			data = buf.String()
		}
		if err := os.WriteFile(path+suffix, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(budget int64, hour, day int64) {
		t.Helper()
		q := &Quota{clock: func() time.Time { return now }}
		if err := q.Replay(path, budget); err != nil {
			t.Fatal(err)
		}
		if h, d, _, _ := q.Usage("k", now); h != hour || d != day {
			t.Fatalf("budget %d: hour=%d day=%d, want %d and %d", budget, h, d, hour, day)
		}
	}

	current := line("current", now, 10)
	previous := line("previous", now.Add(-time.Minute), 20)
	archive := line("earlier", now.Add(-time.Hour), 40)
	write("", "")
	write(".1", previous)
	check(1<<20, 20, 20)
	write("", current)
	write(".2.gz", archive)
	write(".3.gz", line("yesterday", now.Add(-24*time.Hour), 80))
	check(1<<20, 30, 70)
	check(int64(len(current)), 10, 10)
	check(int64(len(current)+len(previous)+len(archive)-2), 30, 30)
	write(".1", previous+current)
	check(1<<20, 30, 70)
}

// Usage settled under a clock that ran ahead must not lock the key until
// that time comes round again, nor be forgotten, and Usage shows what
// Admit enforces.
func TestQuotaAfterClockSetBack(t *testing.T) {
	limit := WindowLimit{TokensPerDay: 100}
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for _, ahead := range []time.Duration{24 * time.Hour, 48 * time.Hour, 365 * 24 * time.Hour} {
		q := NewQuota()
		q.Settle("k", 100, now.Add(ahead))
		if _, day, _, _ := q.Usage("k", now); day != 100 {
			t.Errorf("%s ahead: usage shows %d of the 100 tokens enforced", ahead, day)
		}
		if ok, _ := q.Admit("k", limit, 10, now); ok {
			t.Errorf("%s ahead: setting the clock back handed out a fresh quota", ahead)
		}
		_, _, _, resets := q.Usage("k", now)
		if resets.Sub(now) > 48*time.Hour {
			t.Errorf("%s ahead: locked until %s", ahead, resets)
		}
		if ok, why := q.Admit("k", limit, 10, resets); !ok {
			t.Errorf("%s ahead: still refused by %s at the reset shown", ahead, why)
		}
	}
}
