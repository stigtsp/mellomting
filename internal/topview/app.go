package topview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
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

// ErrStreamUnavailable selects snapshot polling on a pre-stream daemon.
var ErrStreamUnavailable = errors.New("live stats stream unavailable")

type streamSource interface {
	Stream(context.Context, int64, int64, func(adminapi.Stats)) error
}

const (
	// pollTimeout bounds one read of the daemon, so a hung daemon shows
	// the banner instead of freezing the screen.
	pollTimeout = 3 * time.Second
	// escWait is how long a lone ESC waits for the rest of a sequence.
	escWait = 50 * time.Millisecond
	// usageEvery is how often the accounting log is tailed.
	usageEvery = 10 * time.Second
	// paintEvery is the least time between the frames that daemon updates
	// and resizes ask for, so a slow terminal is not sent frames faster
	// than it can show them.
	paintEvery = 60 * time.Millisecond
)

type result struct {
	st  adminapi.Stats
	err error
}

// Run is the interactive viewer. Keys are read on their own goroutine
// and daemon updates arrive on another, so a key press redraws at once
// whatever the daemon is doing; all state changes and drawing happen
// here, under the session's panic guard.
func Run(ctx context.Context, src Source, sess *term.Session, opt Options) (err error) {
	if opt.Interval <= 0 {
		opt.Interval = time.Second
	}
	m := NewModel(opt.Loc)
	m.activityEnabled = true
	m.SetUsage(opt.Usage, opt.UsageErr)
	ui := NewUI(opt)

	ctx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	input := make(chan []byte, 32)
	var inputErr error
	if opt.In != nil {
		go func() {
			inputErr = readInput(ctx, opt.In, input)
			close(input)
		}()
	}
	var results <-chan result
	resize := make(chan os.Signal, 1)
	term.NotifyResize(resize)
	defer signal.Stop(resize)
	next := time.NewTimer(opt.Interval)
	defer next.Stop()
	usageTick := time.NewTicker(usageEvery)
	defer usageTick.Stop()

	stream, streaming := src.(streamSource)
	streaming = streaming && !opt.PollOnly
	var stopRead context.CancelFunc
	stop := func() {
		if stopRead != nil {
			stopRead()
			stopRead = nil
		}
		results = nil
	}
	defer stop()
	startRead := func() {
		if results != nil || ui.Paused {
			return
		}
		readCtx, cancel := context.WithCancel(ctx)
		stopRead = cancel
		out := make(chan result)
		results = out
		since, logsAfter := m.Since(), m.LogsAfter()
		go func(useStream bool) {
			send := func(r result) {
				select {
				case out <- r:
				case <-readCtx.Done():
				}
			}
			defer func() {
				if p := recover(); p != nil {
					send(result{err: fmt.Errorf("stats: %v", p)})
				}
			}()
			if useStream {
				err := stream.Stream(readCtx, since, logsAfter, func(st adminapi.Stats) { send(result{st: st}) })
				if err == nil {
					err = io.EOF
				}
				send(result{err: err})
				return
			}
			pctx, cancel := context.WithTimeout(readCtx, pollTimeout)
			defer cancel()
			st, err := src.Stats(pctx, since, logsAfter)
			send(result{st: st, err: err})
		}(streaming)
	}
	var paint <-chan time.Time
	drawSoon := func() {
		if paint == nil {
			paint = time.After(paintEvery)
		}
	}
	draw := func() {
		paint = nil
		w, h := sess.Size()
		ui.Height = h
		err = sess.Draw(Frame(m, ui, w, h))
	}
	sess.Guard(func() {
		startRead()
		draw()
		var rest []byte
		var esc <-chan time.Time
		for err == nil {
			select {
			case <-ctx.Done():
				return
			case b, ok := <-input:
				if !ok {
					err = fmt.Errorf("reading terminal input: %w", inputErr)
					return
				}
				buf := append(rest, b...)
				// Take everything already read, so a held key does not
				// queue frames behind it.
				for more := true; more; {
					select {
					case b2, ok2 := <-input:
						if !ok2 {
							more = false
							break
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
				wasPaused := ui.Paused
				for _, k := range keys {
					ui.handle(k, m)
				}
				if ui.Paused != wasPaused {
					if ui.Paused {
						stop()
					} else {
						startRead()
					}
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
				if r.err != nil {
					stop()
					if streaming && errors.Is(r.err, ErrStreamUnavailable) {
						streaming = false
						startRead()
						continue
					}
					m.Fail(r.err)
					next.Reset(opt.Interval)
				} else {
					if !streaming {
						stop()
					}
					if m.Apply(r.st) {
						stop()
						startRead()
					} else if !streaming {
						next.Reset(pollDelay(opt.Interval, r.st.NowMillis))
					}
				}
				// Merge arriving history and log deltas even when the terminal
				// falls behind; only the newest assembled view needs painting.
				drawSoon()
			case <-paint:
				draw()
			case <-next.C:
				startRead()
			case <-resize:
				sess.Redraw()
				drawSoon()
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
	return err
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
func readInput(ctx context.Context, in io.Reader, out chan<- []byte) error {
	buf := make([]byte, 256)
	for {
		n, err := in.Read(buf)
		if n > 0 {
			select {
			case out <- bytes.Clone(buf[:n]):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err != nil && !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}
