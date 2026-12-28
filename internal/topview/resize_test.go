//go:build linux || darwin

package topview

import (
	"context"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"mellomting/internal/adminapi"
	"mellomting/internal/topview/term"
)

type quietSource struct{}

func (quietSource) Stats(context.Context, int64, int64) (adminapi.Stats, error) {
	return adminapi.Stats{}, nil
}

type paintLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (p *paintLog) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.b.Write(b)
}

// repaints counts the frames that rewrote the whole screen.
func (p *paintLog) repaints() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Count(p.b.String(), "\x1b[2J")
}

// A drag resizes the terminal at every step. Repainting at each queued
// frames in ssh and tmux, which then played out one by one.
func TestResizeRepaintsAreBounded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &paintLog{}
	done := make(chan error, 1)
	go func() { done <- Run(ctx, quietSource{}, term.FakeSession(out, 90, 24), Options{Interval: time.Hour}) }()
	waitFor := func(n int) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); out.repaints() < n; {
			if time.Now().After(deadline) {
				t.Fatalf("%d full repaints, want %d", out.repaints(), n)
			}
			time.Sleep(time.Millisecond)
		}
	}
	waitFor(1)
	start := time.Now()
	const steps = 60
	for range steps {
		if err := syscall.Kill(syscall.Getpid(), syscall.SIGWINCH); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Millisecond)
	}
	waitFor(2) // the new size does get painted
	time.Sleep(2 * paintEvery)
	most := 3 + int(time.Since(start)/paintEvery)
	if n := out.repaints(); n > most {
		t.Fatalf("%d full repaints for %d resizes, want at most %d", n, steps, most)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
