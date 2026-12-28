package accounting

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Writer appends accounting records to a JSONL file using one bounded
// queue (PLAN §42). Inference never blocks on the filesystem: Enqueue is
// non-blocking and drops the record (with a rate-limited alert) when the
// queue is full. Fsync policy controls durability.
type Writer struct {
	fh       *os.File
	q        chan Record
	fsync    string
	interval time.Duration
	log      *slog.Logger

	dropped atomic.Int64
	// closing is held for reading across Enqueue's check-and-send and
	// for writing while Close sets closed, so no record is sent after
	// Close has started draining: it is either queued before or counted
	// dropped (T-M11).
	closing sync.RWMutex
	closed  bool

	closeOnce sync.Once
	stop      chan struct{}
	done      chan struct{}
	// finalErr records the last filesystem error (final sync or close)
	// from the consumer goroutine. It is written before done is closed
	// and read by Close after <-done, so the happens-before of the
	// channel close makes the plain field safe (T-M11).
	finalErr  error
	lastAlert atomic.Int64
	// lastSyncAlert is the consumer's own: only it syncs.
	lastSyncAlert time.Time
	// torn, the consumer's own too, is whether the last write left a
	// partial line.
	torn bool
}

// WriterConfig carries the accounting settings (PLAN §42).
type WriterConfig struct {
	Path          string
	QueueSize     int
	FSync         string // "interval", "every", or "never"
	FSyncInterval time.Duration
	// Overflow is the queue-full policy (PLAN §42, T-Q7). "drop-and-alert"
	// is the only supported mode; anything else fails closed.
	Overflow string
	Log      *slog.Logger
}

// NewWriter opens (or creates) the JSONL log in append mode and starts
// the background consumer goroutine. It fails closed on any open error.
func NewWriter(cfg WriterConfig) (*Writer, error) {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 4096
	}
	if cfg.Overflow == "" {
		cfg.Overflow = "drop-and-alert"
	}
	if cfg.Overflow != "drop-and-alert" {
		return nil, fmt.Errorf("unsupported accounting overflow policy %q (only drop-and-alert)", cfg.Overflow)
	}
	fh, err := os.OpenFile(cfg.Path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return nil, fmt.Errorf("open accounting log %q: %w", cfg.Path, err)
	}
	if err := separateTail(fh); err != nil {
		_ = fh.Close()
		return nil, fmt.Errorf("check accounting log tail: %w", err)
	}
	w := &Writer{
		fh:       fh,
		q:        make(chan Record, cfg.QueueSize),
		fsync:    cfg.FSync,
		interval: cfg.FSyncInterval,
		log:      cfg.Log,
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	if w.interval <= 0 {
		w.interval = 5 * time.Second
	}
	go w.run()
	return w, nil
}

// A torn final line must not absorb the first record after restart.
// Close the read handle before confinement so the writer stays append-only.
func separateTail(f *os.File) error {
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
		return err
	}
	r, err := os.Open(f.Name())
	if err != nil {
		return err
	}
	defer r.Close()
	var last [1]byte
	if _, err := r.ReadAt(last[:], st.Size()-1); err != nil {
		return err
	}
	if last[0] != '\n' {
		_, err = f.Write([]byte{'\n'})
	}
	return err
}

// Enqueue submits a record for writing. It never blocks: if the bounded
// queue is full the record is dropped, a counter is incremented, and a
// rate-limited error is logged (PLAN §42). Records submitted after Close()
// has begun are counted as dropped rather than silently vanishing
// (T-M11).
func (w *Writer) Enqueue(r Record) {
	w.closing.RLock()
	queued := false
	if !w.closed {
		select {
		case w.q <- r:
			queued = true
		default:
		}
	}
	closed := w.closed
	w.closing.RUnlock()
	if !queued {
		w.dropped.Add(1)
		if !closed && w.alertDue(time.Now().Unix()) {
			w.log.Error("accounting queue overflow; records dropped",
				"dropped", w.dropped.Load())
		}
	}
}

// alertCadence is the minimum gap between overflow alerts, in seconds
// (PLAN §42).
const alertCadence = 30

// alertDue reports whether an overflow alert is due at Unix time now
// and, if so, claims the next alert window. lastAlert starts at 0, so
// the first drop alerts at once; afterwards at most one alert fires per
// alertCadence. The CompareAndSwap must expect the loaded value, not
// now, or the first alert never matches the initial 0 (T-M6).
func (w *Writer) alertDue(now int64) bool {
	prev := w.lastAlert.Load()
	if now < prev {
		return false
	}
	return w.lastAlert.CompareAndSwap(prev, now+alertCadence)
}

// Dropped returns the cumulative number of dropped records.
func (w *Writer) Dropped() int64 { return w.dropped.Load() }

// run consumes the queue, appends JSONL lines, and applies the fsync
// policy. It stops when the stop channel is closed and the queue drains.
func (w *Writer) run() {
	defer close(w.done)
	var lastFsync time.Time
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		select {
		case r := <-w.q:
			if err := w.writeRecord(r); err != nil {
				w.log.Error("accounting write failed", "error_class", "accounting_write")
				w.dropped.Add(1)
			}
			if w.fsync == "every" {
				w.sync()
			} else if w.fsync == "interval" && time.Since(lastFsync) >= w.interval {
				w.sync()
				lastFsync = time.Now()
			}
		case <-w.stop:
			for {
				select {
				case r := <-w.q:
					if err := w.writeRecord(r); err != nil {
						w.log.Error("accounting write failed", "error_class", "accounting_write")
						w.dropped.Add(1)
					}
				default:
					// Surface a final-sync (e.g. ENOSPC) or close error
					// through Close() instead of discarding it (T-M11).
					if w.finalErr == nil {
						w.finalErr = w.fh.Sync()
					}
					if w.finalErr == nil {
						w.finalErr = w.fh.Close()
					} else {
						_ = w.fh.Close()
					}
					return
				}
			}
		case <-ticker.C:
			if w.fsync == "interval" && time.Since(lastFsync) >= w.interval {
				w.sync()
				lastFsync = time.Now()
			}
		}
	}
}

// sync flushes the log, and reports a failure (a full disk, an I/O
// error) at most once per alertCadence: quota replay at the next start
// reads this file, so a silent failure would lose quota state.
func (w *Writer) sync() {
	err := w.fh.Sync()
	if err == nil {
		return
	}
	if now := time.Now(); now.Sub(w.lastSyncAlert) >= alertCadence*time.Second {
		w.lastSyncAlert = now
		cause := err
		if pe, ok := errors.AsType[*os.PathError](err); ok {
			cause = pe.Err
		}
		w.log.Error("accounting fsync failed", "error_class", "accounting_sync", "cause", cause.Error())
	}
}

// writeRecord appends one JSONL line. After a write cut short, by a full
// disk say, it ends that line first: the fragment would otherwise take
// this record with it.
func (w *Writer) writeRecord(r Record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if w.torn {
		b = append([]byte{'\n'}, b...)
	}
	n, err := w.fh.Write(b)
	if n > 0 {
		w.torn = n < len(b)
	}
	return err
}

// Close stops the consumer, drains the queue, syncs, and closes the file.
// It returns the final-sync or close error (T-M11), so an ENOSPC on the
// last flush is visible to the caller. Records enqueued once Close has
// begun are counted as dropped. Close is idempotent.
func (w *Writer) Close() error {
	w.closeOnce.Do(func() {
		// Every record queued before closed is set is in w.q before stop
		// closes, so the consumer's drain writes it.
		w.closing.Lock()
		w.closed = true
		w.closing.Unlock()
		close(w.stop)
		<-w.done
	})
	return w.finalErr
}
