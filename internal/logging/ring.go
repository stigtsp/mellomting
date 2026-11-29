package logging

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// The ring keeps the daemon's recent log records for `mellomting top`
// (PLAN §43), so an operator reads them where the rest of the live view
// is, without root to read the journal. It holds the same records the
// logger writes, at the same level: nothing the log would not show.
const (
	// RingEntries and RingBytes bound the ring; the oldest records go
	// first when either is reached.
	RingEntries = 2000
	RingBytes   = 2 << 20
	// The bounds on one record keep a single long value from evicting
	// the rest. A cut value ends in "…".
	maxMsg   = 256
	maxValue = 256
	maxAttrs = 24
	// entryOverhead is a record's cost beyond its strings, for the byte
	// bound.
	entryOverhead = 64
)

// Entry is one log record as top shows it.
type Entry struct {
	Seq        uint64 `json:"seq"`
	TimeMillis int64  `json:"time_ms"`
	Level      string `json:"level"` // DEBUG, INFO, WARN or ERROR
	Msg        string `json:"msg"`
	Attrs      []Attr `json:"attrs,omitempty"`
}

// Attr is one field, its value as text. Groups flatten into dotted
// keys.
type Attr struct {
	Key   string `json:"k"`
	Value string `json:"v"`
}

func (e *Entry) size() int {
	n := entryOverhead + len(e.Msg)
	for _, a := range e.Attrs {
		n += len(a.Key) + len(a.Value) + 8
	}
	return n
}

// Ring is the bounded store of recent records. The zero value is not
// usable; a nil *Ring stores nothing.
type Ring struct {
	mu      sync.Mutex
	entries []Entry // oldest first
	bytes   int
	next    uint64 // the sequence number of the next record, from 1
	off     bool
}

// NewRing is an empty ring.
func NewRing() *Ring { return &Ring{next: 1} }

// Disable drops what the ring holds and stops it storing: for a daemon
// whose admin socket is off, where nothing would ever read it.
func (r *Ring) Disable() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.off, r.entries, r.bytes = true, nil, 0
}

func (r *Ring) add(e Entry) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.off {
		return
	}
	e.Seq = r.next
	r.next++
	r.entries = append(r.entries, e)
	r.bytes += e.size()
	drop := 0
	for len(r.entries)-drop > RingEntries || (r.bytes > RingBytes && len(r.entries)-drop > 1) {
		r.bytes -= r.entries[drop].size()
		drop++
	}
	if drop > 0 {
		// Copy down rather than reslice, so the backing array does not
		// grow without bound.
		r.entries = append(r.entries[:0], r.entries[drop:]...)
	}
}

// Since returns the records after seq, oldest first, as many as fit in
// maxBytes of JSON (at least one), and the sequence number of the oldest
// record held: a reader whose seq is below it has missed records.
func (r *Ring) Since(seq uint64, maxBytes int) (out []Entry, first uint64) {
	if r == nil {
		return nil, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.entries) == 0 {
		return nil, r.next
	}
	first = r.entries[0].Seq
	i := 0
	if seq >= first {
		i = int(seq - first + 1)
	}
	used := 0
	for ; i < len(r.entries); i++ {
		e := r.entries[i]
		b, _ := json.Marshal(e)
		if len(out) > 0 && used+len(b) > maxBytes {
			break
		}
		used += len(b)
		e.Attrs = append([]Attr(nil), e.Attrs...)
		out = append(out, e)
	}
	return out, first
}

// tee writes each record to next and copies it into the ring.
type tee struct {
	next   slog.Handler
	ring   *Ring
	attrs  []Attr // from WithAttrs, prefixed
	prefix string // open groups, "a.b."
}

func (t *tee) Enabled(ctx context.Context, l slog.Level) bool { return t.next.Enabled(ctx, l) }

func (t *tee) Handle(ctx context.Context, rec slog.Record) error {
	e := Entry{TimeMillis: rec.Time.UnixMilli(), Level: rec.Level.String(), Msg: cut(rec.Message, maxMsg)}
	if rec.Time.IsZero() {
		e.TimeMillis = time.Now().UnixMilli()
	}
	e.Attrs = append(e.Attrs, t.attrs...)
	rec.Attrs(func(a slog.Attr) bool {
		e.Attrs = flatten(e.Attrs, t.prefix, a)
		return len(e.Attrs) < maxAttrs
	})
	if len(e.Attrs) > maxAttrs {
		e.Attrs = e.Attrs[:maxAttrs]
	}
	t.ring.add(e)
	return t.next.Handle(ctx, rec)
}

func (t *tee) WithAttrs(as []slog.Attr) slog.Handler {
	n := &tee{next: t.next.WithAttrs(as), ring: t.ring, prefix: t.prefix}
	n.attrs = append([]Attr(nil), t.attrs...)
	for _, a := range as {
		n.attrs = flatten(n.attrs, t.prefix, a)
	}
	return n
}

func (t *tee) WithGroup(name string) slog.Handler {
	if name == "" {
		return t
	}
	return &tee{next: t.next.WithGroup(name), ring: t.ring, attrs: t.attrs, prefix: t.prefix + name + "."}
}

// flatten appends a, a group's members under dotted keys, as slog's
// text handler writes them.
func flatten(dst []Attr, prefix string, a slog.Attr) []Attr {
	v := a.Value.Resolve()
	if v.Kind() == slog.KindGroup {
		p := prefix
		if a.Key != "" {
			p += a.Key + "."
		}
		for _, m := range v.Group() {
			dst = flatten(dst, p, m)
		}
		return dst
	}
	if a.Key == "" && v.Any() == nil {
		return dst
	}
	var s string
	switch v.Kind() {
	case slog.KindTime:
		s = v.Time().Format(time.RFC3339Nano)
	default:
		s = v.String()
	}
	return append(dst, Attr{Key: cut(prefix+a.Key, maxValue), Value: cut(s, maxValue)})
}

// cut bounds s to n bytes on a rune boundary.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n-len("…")]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return strings.TrimRight(s, " ") + "…"
}
