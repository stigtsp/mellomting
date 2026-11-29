package topview

import (
	"testing"

	"mellomting/internal/stats"
)

// A broken stream is an attempt that failed, not a success; an old
// daemon's bucket, without Broken, reads as before.
func TestBucketFigures(t *testing.T) {
	b := &stats.BucketExport{OK: 5, Broken: 2, C4xx: 1, C5xx: 3, Refused: 4}
	if a, s, f, o := attempted(b), succeeded(b), failed(b), offered(b); a != 9 || s != 3 || f != 5 || o != 13 {
		t.Fatalf("attempted %v succeeded %v failed %v offered %v", a, s, f, o)
	}
	old := &stats.BucketExport{OK: 5, C5xx: 3}
	if s, f := succeeded(old), failed(old); s != 5 || f != 3 {
		t.Fatalf("old daemon: succeeded %v failed %v", s, f)
	}
	// Broken past OK cannot come from the daemon; it must not wrap.
	if s := succeeded(&stats.BucketExport{OK: 1, Broken: 3}); s != 0 {
		t.Fatalf("succeeded %v", s)
	}
}
