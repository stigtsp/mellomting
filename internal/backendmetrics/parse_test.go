package backendmetrics

import (
	"context"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"
)

func open(t *testing.T, name string) *os.File {
	t.Helper()
	f, err := os.Open("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestParseVLLM(t *testing.T) {
	r, ok, err := Parse(open(t, "vllm.txt"))
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if r.Engine != "vllm" || !r.HasQueue || r.Running != 6 || r.Waiting != 18 {
		t.Fatalf("reading %+v", r)
	}
	if r.KVPercent != 94 {
		t.Fatalf("kv %v: kv_cache_usage_perc must win over gpu_cache_usage_perc", r.KVPercent)
	}
	if r.PromptTokens != 1234500 || r.GenerationTokens != 54321 || r.Preemptions != 3 {
		t.Fatalf("counters %+v", r)
	}
	if !r.HasKV || !r.HasCache || r.CacheQueries != 1.2e6 || r.CacheHits != 888000 {
		t.Fatalf("cache %+v", r)
	}
}

func TestParseVLLMOldCacheName(t *testing.T) {
	r, _, _ := Parse(strings.NewReader("vllm:num_requests_running 1\nvllm:gpu_cache_usage_perc{a=\"b\"} 0.25\n"))
	if r.KVPercent != 25 {
		t.Fatalf("kv %v", r.KVPercent)
	}
}

func TestParseSGLang(t *testing.T) {
	r, ok, err := Parse(open(t, "sglang.txt"))
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if r.Engine != "sglang" || !r.HasQueue || r.Running != 6 || r.Waiting != 18 || r.KVPercent != 50 ||
		r.PromptTokens != 8.6e6 || r.GenerationTokens != 1.1e6 {
		t.Fatalf("reading %+v", r)
	}
	if !r.HasCache || r.CacheHitRate != 0.62 || r.CacheQueries != 0 {
		t.Fatalf("cache %+v", r)
	}
}

// llama-server's page, as to_metrics renders it: the prompt counter
// counts cached tokens too, as vLLM's and SGLang's do.
func TestParseLlamaCpp(t *testing.T) {
	r, ok, err := Parse(open(t, "llamacpp.txt"))
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if r.Engine != "llamacpp" || !r.HasQueue || r.Running != 3 || r.Waiting != 2 ||
		r.PromptTokens != 41200+8800 || r.GenerationTokens != 9100 || r.KVPercent != 0 || r.HasKV {
		t.Fatalf("reading %+v", r)
	}
	if !r.HasCache || r.CacheHits != 8800 || r.CacheQueries != 41200+8800 {
		t.Fatalf("cache %+v", r)
	}
	if err := Sanitize(&r); err != nil {
		t.Fatal(err)
	}
}

// TensorFold's page, trimmed from a live server. The by-reason and
// lookups series are not allow-listed: waiting is 5, not 5+5, and
// cache queries are the prompt tokens, not the lookups.
func TestParseTensorFold(t *testing.T) {
	r, ok, err := Parse(open(t, "tensorfold.txt"))
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if r.Engine != "tensorfold" || !r.HasQueue || r.Running != 2 || r.Waiting != 5 {
		t.Fatalf("reading %+v", r)
	}
	if r.KVPercent != 42 || !r.HasKV {
		t.Fatalf("kv %+v: the fullest pool must win", r)
	}
	if r.PromptTokens != 41200 || r.GenerationTokens != 9100 {
		t.Fatalf("counters %+v", r)
	}
	if !r.HasCache || r.CacheHits != 8800 || r.CacheQueries != 41200 {
		t.Fatalf("cache %+v", r)
	}
	if r.ttft[1] != 8 || r.ttft[math.Inf(1)] != 10 || len(r.ttft) != 3 {
		t.Fatalf("ttft %v", r.ttft)
	}
	if err := Sanitize(&r); err != nil {
		t.Fatal(err)
	}
}

// Without --metrics llama-server answers 501 with a JSON error, and the
// server is not taken for one that reports.
func TestReadLlamaCppWithoutMetrics(t *testing.T) {
	fetch := func(_ context.Context, path string, _ int64) (int, []byte, error) {
		if path == "/metrics" {
			return 501, []byte(`{"error":{"code":501,"message":"This server does not support metrics endpoint. Start it with ` + "`--metrics`" + `","type":"not_supported_error"}}`), nil
		}
		return 404, []byte(`{"error":{"code":404,"message":"File Not Found","type":"not_found_error"}}`), nil
	}
	if _, ok, err := Read(context.Background(), fetch); ok || err != nil {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

func TestParseIgnoresOthers(t *testing.T) {
	for _, body := range []string{
		`{"error":{"message":"not found","type":"invalid_request_error"}}`, // another Mellomting
		"go_goroutines 12\nprocess_cpu_seconds_total 3\n",
		"",
	} {
		if _, ok, err := Parse(strings.NewReader(body)); ok || err != nil {
			t.Errorf("%q: ok=%v err=%v", body, ok, err)
		}
	}
}

func TestParseBounds(t *testing.T) {
	big := strings.Repeat("# padding padding padding padding padding\n", MaxBody/40+10)
	if _, _, err := Parse(strings.NewReader(big)); err == nil {
		t.Fatal("body over the bound accepted")
	}
	long := "vllm:num_requests_running{x=\"" + strings.Repeat("a", 5000) + "\"} 99\nvllm:num_requests_waiting 2\n"
	r, ok, err := Parse(strings.NewReader(long))
	if err != nil || !ok || r.Running != 0 || r.Waiting != 2 {
		t.Fatalf("long line: %+v ok=%v err=%v", r, ok, err)
	}
	for _, v := range []string{"NaN", "+Inf", "-Inf", "-3", "1e400"} {
		r, _, _ := Parse(strings.NewReader(fmt.Sprintf("vllm:num_requests_waiting 1\nvllm:num_requests_running %s\n", v)))
		if r.Running != 0 {
			t.Errorf("%s accepted as %v", v, r.Running)
		}
	}
}

func TestParseOllamaPS(t *testing.T) {
	r, err := ParseOllamaPS(open(t, "ollama_ps.json"))
	if err != nil {
		t.Fatal(err)
	}
	if r.Engine != "ollama" || r.HasQueue || len(r.Loaded) != 2 {
		t.Fatalf("reading %+v", r)
	}
	m := r.Loaded[0]
	if m.Name != "local-30b" || m.VRAMBytes != 19e9 || !m.ExpiresAt.Equal(time.Date(2026, 11, 18, 14, 0, 0, 0, time.UTC)) {
		t.Fatalf("model %+v", m)
	}
}

func TestParseOllamaPSBounds(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"models":[`)
	for i := range 17 {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"name":"m%d","size_vram":1}`, i)
	}
	b.WriteString("]}")
	r, err := ParseOllamaPS(strings.NewReader(b.String()))
	if err != nil || len(r.Loaded) != MaxLoaded {
		t.Fatalf("loaded %d err %v", len(r.Loaded), err)
	}
	if _, err := ParseOllamaPS(strings.NewReader(`{"models":[{"name":"` + strings.Repeat("x", MaxOllamaBody) + `"}]}`)); err == nil {
		t.Fatal("oversized /api/ps accepted")
	}
	if _, err := ParseOllamaPS(strings.NewReader(`not json`)); err == nil {
		t.Fatal("garbage accepted")
	}
	r, _ = ParseOllamaPS(strings.NewReader(`{"models":[{"name":"\u001b[31mevil","size_vram":-5}]}`))
	if strings.ContainsRune(r.Loaded[0].Name, 0x1b) || r.Loaded[0].VRAMBytes != 0 {
		t.Fatalf("unsanitized %+v", r.Loaded[0])
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte("vllm:num_requests_running{a=\"b\"} 3\n"))
	f.Add([]byte("sglang:token_usage 0.5\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		r, _, _ := Parse(strings.NewReader(string(b)))
		if r.Running < 0 || r.Waiting < 0 || r.KVPercent < 0 || r.KVPercent > 100 {
			t.Fatalf("out of range %+v", r)
		}
	})
}

func FuzzParseOllamaPS(f *testing.F) {
	f.Add([]byte(`{"models":[{"name":"a","size_vram":1}]}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		r, _ := ParseOllamaPS(strings.NewReader(string(b)))
		if len(r.Loaded) > MaxLoaded {
			t.Fatal("unbounded")
		}
	})
}
