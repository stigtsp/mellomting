package backendmetrics

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"
)

type fakeServer map[string]struct {
	status int
	file   string
}

func (f fakeServer) fetch(t *testing.T) Fetch {
	return func(_ context.Context, path string, limit int64) (int, []byte, error) {
		r, ok := f[path]
		if !ok {
			return 404, nil, nil
		}
		if r.status == 0 {
			return 0, nil, errors.New("connection refused")
		}
		b, err := os.ReadFile("testdata/" + r.file)
		if err != nil {
			t.Fatal(err)
		}
		return r.status, b, nil
	}
}

func TestPollVLLM(t *testing.T) {
	p := NewPoller(map[string]Fetch{"gpu1": fakeServer{"/metrics": {200, "vllm.txt"}}.fetch(t)}, nil)
	if next := p.pollOne(context.Background(), "gpu1"); next != Interval {
		t.Fatalf("next poll in %v, want %v", next, Interval)
	}
	if r, ok := p.Latest()["gpu1"]; !ok || r.Engine != "vllm" || r.Waiting != 18 {
		t.Fatalf("latest %+v", p.Latest())
	}
}

// TensorFold answers the Ollama probe endpoints too; its own /metrics
// series must win over the /api/ps shim.
func TestPollerPrefersTensorFoldMetrics(t *testing.T) {
	p := NewPoller(map[string]Fetch{"tf1": fakeServer{
		"/metrics": {200, "tensorfold.txt"},
		"/api/ps":  {200, "ollama_ps.json"},
	}.fetch(t)}, nil)
	if next := p.pollOne(context.Background(), "tf1"); next != Interval {
		t.Fatalf("next %v", next)
	}
	if r := p.Latest()["tf1"]; r.Engine != "tensorfold" || !r.HasQueue || r.Running != 2 || r.Waiting != 5 {
		t.Fatalf("latest %+v", p.Latest())
	}
}

func TestPollerFallsBackToOllama(t *testing.T) {
	p := NewPoller(map[string]Fetch{"ol": fakeServer{"/api/ps": {200, "ollama_ps.json"}}.fetch(t)}, nil)
	if next := p.pollOne(context.Background(), "ol"); next != Interval {
		t.Fatalf("next %v", next)
	}
	if r := p.Latest()["ol"]; r.Engine != "ollama" || len(r.Loaded) != 2 {
		t.Fatalf("latest %+v", r)
	}
}

// Another Mellomting answers 404 on both paths: no metrics, and the
// poller backs off instead of asking every five seconds.
func TestPollerBacksOffWithoutMetrics(t *testing.T) {
	p := NewPoller(map[string]Fetch{"edge2": fakeServer{}.fetch(t)}, nil)
	if next := p.pollOne(context.Background(), "edge2"); next != Absent {
		t.Fatalf("next %v, want %v", next, Absent)
	}
	if _, ok := p.Latest()["edge2"]; ok {
		t.Fatal("a server without metrics has a reading")
	}
}

func TestPollerDropsReadingWhenServerFails(t *testing.T) {
	srv := fakeServer{"/metrics": {200, "vllm.txt"}}
	p := NewPoller(map[string]Fetch{"gpu1": srv.fetch(t)}, nil)
	p.pollOne(context.Background(), "gpu1")
	srv["/metrics"] = struct {
		status int
		file   string
	}{0, ""}
	if next := p.pollOne(context.Background(), "gpu1"); next != Retry {
		t.Fatalf("next %v, want %v", next, Retry)
	}
	if _, ok := p.Latest()["gpu1"]; ok {
		t.Fatal("stale reading kept after failure")
	}
}

func TestLatestDropsStale(t *testing.T) {
	p := NewPoller(map[string]Fetch{"gpu1": fakeServer{"/metrics": {200, "vllm.txt"}}.fetch(t)}, nil)
	p.pollOne(context.Background(), "gpu1")
	p.mu.Lock()
	r := p.latest["gpu1"]
	r.At = time.Now().Add(-Stale - time.Second)
	p.latest["gpu1"] = r
	p.mu.Unlock()
	if _, ok := p.Latest()["gpu1"]; ok {
		t.Fatal("stale reading returned")
	}
}

// Huge series sum to +Inf, which JSON cannot carry: a server's own page
// must not be able to make /stats fail, so every reading is clamped.
func TestReadClampsServerValues(t *testing.T) {
	page := "vllm:num_requests_running{a=\"1\"} 1e308\nvllm:num_requests_running{a=\"2\"} 1e308\nvllm:kv_cache_usage_perc 7\n"
	r, ok, err := Read(context.Background(), func(_ context.Context, path string, _ int64) (int, []byte, error) {
		return 200, []byte(page), nil
	})
	if err != nil || !ok {
		t.Fatalf("ok %v err %v", ok, err)
	}
	if _, err := json.Marshal(r); err != nil || r.Running != MaxValue || r.KVPercent > 100 {
		t.Fatalf("reading %+v, marshal %v", r, err)
	}
}

// A server's concurrency is taken only from what it reports: SGLang's
// max_running_requests, llama.cpp's slots even without --metrics,
// TensorFold's max_batch_size, and nothing from vLLM or Ollama, which do
// not report one.
func TestMaxConcurrency(t *testing.T) {
	for name, c := range map[string]struct {
		srv  fakeServer
		want int
	}{
		"sglang":                {fakeServer{"/metrics": {200, "sglang.txt"}, "/get_server_info": {200, "sglang_server_info.json"}}, 8},
		"llamacpp":              {fakeServer{"/metrics": {200, "llamacpp.txt"}, "/props": {200, "llamacpp_props.json"}}, 4},
		"llamacpp, metrics off": {fakeServer{"/props": {200, "llamacpp_props.json"}}, 4},
		"vllm":                  {fakeServer{"/metrics": {200, "vllm.txt"}, "/version": {200, "vllm_version.json"}}, 0},
		"ollama":                {fakeServer{"/api/ps": {200, "ollama_ps.json"}, "/api/version": {200, "ollama_version.json"}}, 0},
		"tensorfold":            {fakeServer{"/metrics": {200, "tensorfold.txt"}, "/": {200, "tensorfold_root.json"}}, 6},
		"down":                  {fakeServer{"/metrics": {0, ""}}, 0},
	} {
		if got := MaxConcurrency(context.Background(), c.srv.fetch(t)); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}
}
