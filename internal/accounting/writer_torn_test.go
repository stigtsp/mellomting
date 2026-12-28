//go:build linux || darwin

package accounting

import (
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A write the disk cuts short loses its own record only: the next one
// starts a line of its own.
func TestShortWriteDoesNotTakeNextRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	w, err := NewWriter(WriterConfig{Path: path, FSync: "never"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rec := func(tokens int64) Record {
		return Record{Time: now, KeyID: "k", Status: 200, TotalTokens: tokens, ChargedTokens: tokens, UsageStatus: UsageExact}
	}
	size := func() int64 {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return st.Size()
	}
	until := func(ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("writer made no progress")
			}
		}
	}
	w.Enqueue(rec(1))
	until(func() bool { return size() > 0 })

	// A file size limit stands in for the full disk.
	signal.Ignore(syscall.SIGXFSZ)
	t.Cleanup(func() { signal.Reset(syscall.SIGXFSZ) })
	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Fatal(err)
	}
	full := old
	full.Cur = uint64(size() + 40)
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &full); err != nil {
		t.Fatal(err)
	}
	restore := func() { _ = syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old) }
	t.Cleanup(restore)
	w.Enqueue(rec(10))  // cut short
	w.Enqueue(rec(100)) // no byte written
	until(func() bool { return w.Dropped() == 2 })
	restore()
	w.Enqueue(rec(1000))
	w.Enqueue(rec(10000))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	q := NewQuota()
	if err := q.Replay(path, 0); err != nil {
		t.Fatal(err)
	}
	if _, day, _, _ := q.Usage("k", now); day != 11001 {
		b, _ := os.ReadFile(path)
		t.Fatalf("replayed %d tokens, want 11001:\n%s", day, b)
	}
}
