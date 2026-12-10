// Package term is the terminal layer under `mellomting top`: raw mode,
// key decoding, cell-width text, a diffing frame buffer and braille
// graphs. It is small on purpose; PLAN §88 rules out a TUI framework.
package term

import (
	"io"
	"os"
	"sync"
)

// tty is the terminal's mode and size; a fake stands in for tests.
type tty interface {
	makeRaw() error
	restore() error
	size() (w, h int, err error)
}

// Session holds the terminal in raw mode on the alternate screen.
type Session struct {
	tty  tty
	out  io.Writer
	once sync.Once
	prev *Screen // the frame on the terminal, for Diff
}

// Draw puts scr on the terminal, writing only what changed since the
// last Draw.
func (s *Session) Draw(scr *Screen) error {
	err := scr.Diff(s.prev, s.out)
	if err != nil {
		s.prev = nil
		return err
	}
	s.prev = scr
	return nil
}

// Redraw makes the next Draw rewrite every cell, after a resize or
// anything else that may have disturbed the terminal.
func (s *Session) Redraw() { s.prev = nil }

// Start puts the terminal on in into raw mode and switches out to the
// alternate screen with the cursor hidden. Restore undoes both; call
// it on every exit path, including a panic (Guard).
func Start(in, out *os.File) (*Session, error) {
	t, err := newTTY(in, out)
	if err != nil {
		return nil, err
	}
	return start(t, out)
}

func start(t tty, out io.Writer) (*Session, error) {
	if err := t.makeRaw(); err != nil {
		return nil, err
	}
	s := &Session{tty: t, out: out}
	// Autowrap goes off: should a terminal draw a character wider than
	// RuneWidth says, the line is cut at the edge rather than wrapping
	// into the next and shifting every row below until a full redraw.
	if _, err := io.WriteString(out, "\x1b[?1049h\x1b[?25l\x1b[?7l\x1b[2J"); err != nil {
		s.Restore()
		return nil, err
	}
	return s, nil
}

// Restore leaves the alternate screen, shows the cursor and restores the
// terminal mode. Only the first call does anything.
func (s *Session) Restore() {
	s.once.Do(func() {
		_, _ = io.WriteString(s.out, "\x1b[?2026l\x1b[0m\x1b[?7h\x1b[?25h\x1b[?1049l")
		_ = s.tty.restore()
	})
}

// Guard runs fn, and on a panic restores the terminal before letting
// the panic continue, so its trace prints on a usable terminal.
func (s *Session) Guard(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			s.Restore()
			panic(r)
		}
	}()
	fn()
}

// Size is the terminal's size in cells, 80×24 when unknown.
func (s *Session) Size() (w, h int) {
	w, h, err := s.tty.size()
	if err != nil || w <= 0 || h <= 0 {
		return 80, 24
	}
	return w, h
}

// FakeSession is a session on no terminal, w×h cells, writing to out:
// for testing code that draws.
func FakeSession(out io.Writer, w, h int) *Session {
	return &Session{tty: fixedTTY{w, h}, out: out}
}

type fixedTTY struct{ w, h int }

func (fixedTTY) makeRaw() error            { return nil }
func (fixedTTY) restore() error            { return nil }
func (t fixedTTY) size() (int, int, error) { return t.w, t.h, nil }

// WithRawInput disables terminal echo and line buffering for fn.
func WithRawInput(in, out *os.File, fn func() error) (err error) {
	t, err := newTTY(in, out)
	if err != nil {
		return err
	}
	if err := t.makeRaw(); err != nil {
		return err
	}
	defer func() {
		if restoreErr := t.restore(); err == nil {
			err = restoreErr
		}
	}()
	return fn()
}
