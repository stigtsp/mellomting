package connector

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"mellomting/internal/backendmetrics"
)

// fakeSMI writes a script standing in for nvidia-smi.
func fakeSMI(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	p := filepath.Join(t.TempDir(), "nvidia-smi")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestGPUWatch(t *testing.T) {
	// Answers the probe once, then loops; rejects the old field name to
	// show the new one is tried first.
	smi := fakeSMI(t, `case "$1" in *clocks_throttle*) exit 2;; esac
line0="0, NVIDIA GB10, 58, 96, 0, [N/A], [N/A], 22.00, [N/A], [N/A], 2190, 3003, P0, 0x0, [N/A], 580.95.05"
line1="1, NVIDIA GB10, 60, 10, 0, [N/A], [N/A], 12.00, [N/A], [N/A], 2190, 3003, P8, 0x1, [N/A], 580.95.05"
echo "$line0"; echo "$line1"
case "$*" in *-lms*) echo garbage; while true; do sleep 1; echo garbage || exit; done;; esac
`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := startGPUWatch(ctx, smi, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if w == nil {
		t.Fatal("no watch")
	}
	var gs []backendmetrics.GPU
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if gs = w.Snapshot(); len(gs) == 2 {
			break
		}
	}
	if len(gs) != 2 || gs[0].Index != 0 || gs[1].Index != 1 || *gs[1].Util != 10 {
		t.Fatalf("%+v", gs)
	}
	// A GPU no longer reported drops out.
	w.now = func() time.Time { return time.Now().Add(gpuStale + time.Second) }
	if gs := w.Snapshot(); len(gs) != 0 {
		t.Fatalf("stale %+v", gs)
	}
}

// A broken nvidia-smi is one warning carrying its own message, and no
// watch.
func TestGPUWatchBroken(t *testing.T) {
	smi := fakeSMI(t, `echo "Failed to initialize NVML: Driver/library version mismatch"; echo "NVML library version: 595.112"; exit 18`)
	var log strings.Builder
	w := startGPUWatch(context.Background(), smi, slog.New(slog.NewTextHandler(&log, nil)))
	if w != nil {
		t.Fatal("watch from a broken nvidia-smi")
	}
	if n := strings.Count(log.String(), "level=WARN"); n != 1 || !strings.Contains(log.String(), "Driver/library version mismatch") {
		t.Fatalf("%d warnings:\n%s", n, log.String())
	}
}

// GPUs go only to an edge that asks with the header beside detail=1;
// an older edge would refuse the field and lose the whole report.
func TestConnectorMetricsGPUs(t *testing.T) {
	fetch := func(context.Context, string, int64) (int, []byte, error) {
		return 200, []byte("vllm:num_requests_running 1\nvllm:num_requests_waiting 0\n"), nil
	}
	gpus := func() []backendmetrics.GPU { return []backendmetrics.GPU{{Index: 0, Name: "NVIDIA GB10"}} }
	h := metricsHandler(true, fetch, gpus)
	get := func(query string, header bool) string {
		r := httptest.NewRequest(http.MethodGet, MetricsPath+query, nil)
		if header {
			r.Header.Set(GPUHeader, "1")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Body.String()
	}
	if b := get("?"+metricsDetailQuery, true); !strings.Contains(b, `"gpus"`) {
		t.Fatalf("asked, not sent: %s", b)
	}
	for _, b := range []string{get("?"+metricsDetailQuery, false), get("", true)} {
		if strings.Contains(b, `"gpus"`) {
			t.Fatalf("sent unasked: %s", b)
		}
	}
	r, err := decodeConnectorMetrics(strings.NewReader(get("?"+metricsDetailQuery, true)))
	if err != nil || len(r.GPUs) != 1 {
		t.Fatalf("edge decode %v %+v", err, r)
	}
}
