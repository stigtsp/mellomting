package topview

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"mellomting/internal/adminapi"
	"mellomting/internal/topview/term"
)

// Source is where top reads the daemon: the admin socket, or the
// simulator.
type Source interface {
	// logsAfter is the last log record read; < 0 asks for none.
	Stats(ctx context.Context, since, logsAfter int64) (adminapi.Stats, error)
}

const (
	// pollTimeout bounds one read of the daemon, so a hung daemon shows
	// the banner instead of freezing the screen.
	pollTimeout = 3 * time.Second
	// escWait is how long a lone ESC waits for the rest of a sequence.
	escWait = 50 * time.Millisecond
	// usageEvery is how often the accounting log is tailed.
	usageEvery = 10 * time.Second
)

type result struct {
	st  adminapi.Stats
	err error
}

// Run is the interactive viewer. Keys are read on their own goroutine
// and the daemon is polled on another, so a key press redraws at once
// whatever the daemon is doing; all state changes and drawing happen
// here, under the session's panic guard.
func Run(ctx context.Context, src Source, sess *term.Session, opt Options) (err error) {
	if opt.Interval <= 0 {
		opt.Interval = time.Second
	}
	m := NewModel(opt.Loc)
	m.SetUsage(opt.Usage, opt.UsageErr)
	ui := NewUI(opt)

	input := make(chan []byte, 32)
	go readInput(opt.In, input)
	results := make(chan result, 1)
	resize := make(chan os.Signal, 1)
	term.NotifyResize(resize)
	next := time.NewTimer(opt.Interval)
	defer next.Stop()
	usageTick := time.NewTicker(usageEvery)
	defer usageTick.Stop()

	polling := false
	startPoll := func() {
		if polling {
			return
		}
		polling = true
		since, logsAfter := m.Since(), m.LogsAfter()
		go func() {
			var r result
			defer func() {
				if p := recover(); p != nil {
					r = result{err: fmt.Errorf("poll: %v", p)}
				}
				results <- r
			}()
			pctx, cancel := context.WithTimeout(ctx, pollTimeout)
			defer cancel()
			r.st, r.err = src.Stats(pctx, since, logsAfter)
		}()
	}
	draw := func() {
		w, h := sess.Size()
		ui.Height = h
		_ = sess.Draw(Frame(m, ui, w, h))
	}

	sess.Guard(func() {
		startPoll()
		draw()
		var rest []byte
		var esc <-chan time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case b, ok := <-input:
				if !ok {
					return // the terminal went away
				}
				buf := append(rest, b...)
				// Take everything already read, so a held key does not
				// queue frames behind it.
				for more := true; more; {
					select {
					case b2, ok2 := <-input:
						if !ok2 {
							return
						}
						buf = append(buf, b2...)
					default:
						more = false
					}
				}
				var keys []term.Key
				keys, rest = term.Decode(buf)
				esc = nil
				if len(rest) > 0 {
					esc = time.After(escWait)
				}
				for _, k := range keys {
					ui.handle(k, m)
				}
				if ui.Quit {
					return
				}
				draw()
			case <-esc:
				for _, k := range term.Flush(rest) {
					ui.handle(k, m)
				}
				rest, esc = nil, nil
				draw()
			case r := <-results:
				polling = false
				if ui.Paused {
					break
				}
				if r.err != nil {
					m.Fail(r.err)
					next.Reset(opt.Interval)
				} else if m.Apply(r.st) {
					startPoll() // the daemon restarted: fetch its whole window
				} else {
					next.Reset(pollDelay(opt.Interval, r.st.NowMillis))
				}
				draw()
			case <-next.C:
				next.Reset(opt.Interval) // a poll still out, or paused
				if !ui.Paused {
					startPoll()
				}
			case <-resize:
				sess.Redraw()
				draw()
			case <-usageTick.C:
				if m.usage != nil && !ui.Paused {
					// A failed read is tried again next tick: a rotation
					// caught half-way should not end Usage for the session.
					if err := m.usage.Refresh(time.Now()); err != nil {
						m.usageErr = "cannot read the accounting log: " + describeFile(err) + "; retrying"
					} else {
						m.usageErr = ""
						m.learnUsage()
					}
					draw()
				}
			}
		}
	})
	return nil
}

// pollDelay is when to poll next after a reply sent at the daemon's
// nowMillis. Once a second, polls fall just after the daemon completes a
// second, so each brings exactly one new one; a free-running ticker
// drifted against the daemon's clock and now and then brought none, then
// two, and the graphs stalled and jumped. Any other interval is kept.
func pollDelay(interval time.Duration, nowMillis int64) time.Duration {
	if interval != time.Second || nowMillis <= 0 {
		return interval
	}
	return time.Duration(1000-nowMillis%1000)*time.Millisecond + pollMargin
}

// pollMargin is how long after the daemon's second boundary to poll:
// past it by more than the clock's jitter and the reply's travel.
const pollMargin = 100 * time.Millisecond

func describeFile(err error) string {
	switch {
	case os.IsPermission(err):
		return "permission denied"
	case os.IsNotExist(err):
		return "it is gone"
	}
	return "read failed"
}

// readInput passes terminal input to Run until it fails.
func readInput(in io.Reader, out chan<- []byte) {
	if in == nil {
		return // no terminal input: run until ctx ends
	}
	defer close(out)
	buf := make([]byte, 256)
	for {
		n, err := in.Read(buf)
		if n > 0 {
			out <- bytes.Clone(buf[:n])
		}
		if err != nil {
			return
		}
	}
}
