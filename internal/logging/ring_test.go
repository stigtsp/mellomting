package logging

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// The ring holds what the logger writes, at its level, with groups and
// WithAttrs fields flattened as the text handler names them.
func TestRingCopiesWhatIsWritten(t *testing.T) {
	r := NewRing()
	var out bytes.Buffer
	log, err := NewWithRing(&out, "info", "json", r)
	if err != nil {
		t.Fatal(err)
	}
	log.Debug("not written")
	log.With("component", "proxy").WithGroup("req").Warn("slow", "ms", 1200, slog.Group("key", "id", "k1"))
	got, first := r.Since(0, 1<<20)
	if first != 1 || len(got) != 1 {
		t.Fatalf("first %d, entries %+v", first, got)
	}
	e := got[0]
	want := []Attr{{"component", "proxy"}, {"req.ms", "1200"}, {"req.key.id", "k1"}}
	if e.Level != "WARN" || e.Msg != "slow" || len(e.Attrs) != len(want) {
		t.Fatalf("entry %+v", e)
	}
	for i := range want {
		if e.Attrs[i] != want[i] {
			t.Fatalf("attr %d: %+v, want %+v", i, e.Attrs[i], want[i])
		}
	}
	if !strings.Contains(out.String(), `"msg":"slow"`) {
		t.Fatalf("not written through: %s", out.String())
	}
}

// The ring is bounded by entries and bytes, a long value is cut, and a
// reader that fell behind learns it from first.
func TestRingBounds(t *testing.T) {
	r := NewRing()
	log, _ := NewWithRing(&bytes.Buffer{}, "info", "text", r)
	for range RingEntries + 10 {
		log.Info("tick", "v", strings.Repeat("x", 1000))
	}
	all, first := r.Since(0, 1<<30)
	if len(all) > RingEntries || first == 1 || all[len(all)-1].Seq != RingEntries+10 {
		t.Fatalf("%d entries from %d, %d bytes", len(all), first, r.bytes)
	}
	if r.bytes > RingBytes {
		t.Fatalf("%d bytes held, bound %d", r.bytes, RingBytes)
	}
	sum := 0
	for i := range r.entries {
		sum += r.entries[i].size()
	}
	if sum != r.bytes {
		t.Fatalf("byte count %d, records hold %d", r.bytes, sum)
	}
	if v := all[0].Attrs[0].Value; len(v) > maxValue || !strings.HasSuffix(v, "…") {
		t.Fatalf("value not cut: %d bytes", len(v))
	}
	// Paged: the next call starts after the last seq seen.
	page, _ := r.Since(0, 4096)
	next, _ := r.Since(page[len(page)-1].Seq, 4096)
	if len(page) == 0 || len(page) == len(all) || next[0].Seq != page[len(page)-1].Seq+1 {
		t.Fatalf("paging: %d then from %d", len(page), next[0].Seq)
	}
	if got, _ := r.Since(all[len(all)-1].Seq, 4096); len(got) != 0 {
		t.Fatalf("records after the newest: %d", len(got))
	}
	r.Disable()
	log.Info("after")
	if got, _ := r.Since(0, 1<<20); len(got) != 0 {
		t.Fatalf("a disabled ring holds %d", len(got))
	}
}

// A flood of access lines does not push out the startup lines and
// warnings, and a reader still pages across the gaps it leaves.
func TestRingKeepsWarningsOverAccessLines(t *testing.T) {
	r := NewRing()
	log, _ := NewWithRing(&bytes.Buffer{}, "info", "json", r)
	log.Info("mellomting ready")
	log.Warn("connector attach refused", "reason", "cap")
	for range 3 * RingEntries {
		log.Info(AccessMsg, "status", 200)
	}
	all, first := r.Since(0, 1<<30)
	if first != 1 || all[0].Msg != "mellomting ready" || all[1].Msg != "connector attach refused" || len(all) > RingEntries || len(all) < RingEntries*15/16 {
		t.Fatalf("first %d, %d entries, starting %q %q", first, len(all), all[0].Msg, all[1].Msg)
	}
	after, _ := r.Since(2, 1<<30)
	if len(after) != len(all)-2 || after[0].Seq <= 2 {
		t.Fatalf("after 2: %d entries from %d", len(after), after[0].Seq)
	}
}
