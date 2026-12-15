package connector

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"mellomting/internal/backendmetrics"
)

// GPU figures come from nvidia-smi, run once as a long-lived child in
// its loop mode. btop reads them through NVML instead, which needs cgo;
// release builds have none. The child is started before the sandbox, so
// neither Landlock nor Seatbelt has to grant running a program, the
// driver's libraries or /dev/nvidia*; the price is that a child that
// exits is not started again until the connector restarts. The child gets a
// fixed argument list, no shell, an empty environment and no stdin, and
// its output is read a bounded line at a time.

const (
	// gpuInterval is how often nvidia-smi samples, as backendmetrics
	// reads the engines.
	gpuInterval = 5 * time.Second
	// gpuStale drops a GPU not reported for this long.
	gpuStale = 3 * gpuInterval
	// gpuProbeTimeout bounds the startup probe.
	gpuProbeTimeout = 5 * time.Second
	// maxGPULine bounds one line of nvidia-smi's output.
	maxGPULine = 4 << 10
)

// GPUWatch holds the latest figures of each GPU of the host.
type GPUWatch struct {
	pid  int
	mu   sync.Mutex
	gpus map[int]gpuSeen
	now  func() time.Time
}

type gpuSeen struct {
	g  backendmetrics.GPU
	at time.Time
}

// PID identifies the only child the connector may need to reap after startup.
func (w *GPUWatch) PID() int { return w.pid }

// Snapshot is every GPU reported in the last gpuStale, by index.
func (w *GPUWatch) Snapshot() []backendmetrics.GPU {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []backendmetrics.GPU
	now := w.now()
	for _, s := range w.gpus {
		if now.Sub(s.at) <= gpuStale {
			out = append(out, s.g)
		}
	}
	slices.SortFunc(out, func(a, b backendmetrics.GPU) int { return a.Index - b.Index })
	return out
}

func (w *GPUWatch) read(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 1024), maxGPULine)
	for sc.Scan() {
		g, err := backendmetrics.ParseNvidiaSMI(sc.Text())
		if err != nil {
			continue
		}
		w.mu.Lock()
		if _, ok := w.gpus[g.Index]; ok || len(w.gpus) < backendmetrics.MaxGPUs {
			w.gpus[g.Index] = gpuSeen{g, w.now()}
		}
		w.mu.Unlock()
	}
}

// StartGPUWatch finds nvidia-smi on PATH and starts it, or returns nil
// when the host has none or it does not work. A broken one is one
// warning at startup, never retried or repeated: a driver upgraded
// without a reboot stays broken until the reboot, which restarts the
// connector too. ctx's end stops the child.
func StartGPUWatch(ctx context.Context, log *slog.Logger) *GPUWatch {
	path, err := exec.LookPath("nvidia-smi")
	if err != nil {
		// Most hosts: nothing worth a line above debug.
		log.Debug("no nvidia-smi on PATH; no GPU figures")
		return nil
	}
	return startGPUWatch(ctx, path, log)
}

func startGPUWatch(ctx context.Context, path string, log *slog.Logger) *GPUWatch {
	// The throttle field was renamed in driver 535; an unknown field
	// fails the whole query, so ask once with each name.
	var fields string
	var perr error
	for _, f := range []string{backendmetrics.NvidiaSMIThrottleField, backendmetrics.NvidiaSMIThrottleFieldOld} {
		if perr = probeGPUs(ctx, path, backendmetrics.NvidiaSMIFields(f)); perr == nil {
			fields = backendmetrics.NvidiaSMIFields(f)
			break
		}
	}
	if fields == "" {
		attrs := []any{"error", perr.Error()}
		if _, err := os.Stat("/dev/nvidiactl"); errors.Is(err, os.ErrNotExist) {
			attrs = append(attrs, "hint", "no /dev/nvidiactl: a unit with PrivateDevices=yes hides the GPUs")
		}
		log.Warn("nvidia-smi does not work; no GPU figures", attrs...)
		return nil
	}
	cmd := gpuCommand(ctx, path, fields, "-lms", strconv.FormatInt(gpuInterval.Milliseconds(), 10))
	out, err := cmd.StdoutPipe()
	if err == nil {
		if runtime.GOOS == "linux" {
			// Landlock signal scoping separates us from the pre-sandbox
			// child. Close the pipe so its next write fails. Pdeathsig
			// covers a stalled helper when the connector exits.
			cmd.Cancel = out.Close
			cmd.WaitDelay = 0
		}
		err = cmd.Start()
	}
	if err != nil {
		log.Warn("nvidia-smi did not start; no GPU figures", "error", err.Error())
		return nil
	}
	w := &GPUWatch{pid: cmd.Process.Pid, gpus: make(map[int]gpuSeen), now: time.Now}
	go func() {
		w.read(out)
		err := cmd.Wait()
		if ctx.Err() == nil {
			attrs := []any{}
			if err != nil {
				attrs = append(attrs, "error", err.Error())
			}
			log.Warn("nvidia-smi exited; no GPU figures until the connector restarts", attrs...)
		}
	}()
	log.Info("reading GPUs from nvidia-smi", "path", path)
	return w
}

// probeGPUs runs one query, to learn whether the fields work.
func probeGPUs(ctx context.Context, path, fields string) error {
	ctx, cancel := context.WithTimeout(ctx, gpuProbeTimeout)
	defer cancel()
	cmd := gpuCommand(ctx, path, fields)
	out, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		return err
	}
	// nvidia-smi reports failure on stdout, such as "Failed to
	// initialize NVML: Driver/library version mismatch" after a driver
	// upgrade without a reboot: its first line is the useful error.
	first, _ := bufio.NewReader(io.LimitReader(out, maxGPULine)).ReadString('\n')
	_, _ = io.Copy(io.Discard, io.LimitReader(out, 64<<10))
	if err := cmd.Wait(); err != nil {
		if msg := printable(strings.TrimSpace(first)); msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	if first == "" {
		return errors.New("no output")
	}
	return nil
}

func gpuCommand(ctx context.Context, path, fields string, extra ...string) *exec.Cmd {
	args := append([]string{"--query-gpu=" + fields, "--format=csv,noheader,nounits"}, extra...)
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = []string{}
	cmd.WaitDelay = time.Second
	setChildDeath(cmd)
	return cmd
}
