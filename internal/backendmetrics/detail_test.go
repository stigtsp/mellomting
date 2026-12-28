package backendmetrics

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func TestParseDetailVLLM(t *testing.T) {
	r, ok, err := Parse(open(t, "vllm_detail.txt"))
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if r.Detail == nil || r.Detail.KVTokens != 959138 || r.Detail.KVDtype != "fp8" {
		t.Fatalf("detail %+v", r.Detail)
	}
	if r.ttft[1] != 46060 || r.ttft[math.Inf(1)] != 156965 || len(r.ttft) != 8 {
		t.Fatalf("ttft %v", r.ttft)
	}
}

// SGLang's streaming and non-streaming histograms are summed per bound.
func TestParseDetailSGLang(t *testing.T) {
	r, ok, err := Parse(open(t, "sglang_detail.txt"))
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if r.Detail == nil || r.Detail.KVTokens != 384896 {
		t.Fatalf("detail %+v", r.Detail)
	}
	if r.ttft[1] != 135+948 || r.ttft[2] != 731+1000 || r.ttft[math.Inf(1)] != 7767+1033 {
		t.Fatalf("ttft %v", r.ttft)
	}
}

func TestLabel(t *testing.T) {
	labels := []byte(`a="1",b="x\"y\\z",le="+Inf", c="new\nline"`)
	for name, want := range map[string]string{"a": "1", "b": `x"y\z`, "le": "+Inf", "c": "new\nline", "d": ""} {
		if got := label(labels, name); got != want {
			t.Errorf("label %s = %q, want %q", name, got, want)
		}
	}
	for _, bad := range []string{`a=1`, `a="unterminated`, `="x"`} {
		if got := label([]byte(bad), "a"); got != "" {
			t.Errorf("%s: %q", bad, got)
		}
	}
}

func TestQuantile(t *testing.T) {
	h := Histogram{0.5: 0, 1: 50, 2: 100, math.Inf(1): 100}
	if q := Quantile(h, 0.5); q != 1 {
		t.Fatalf("p50 %v", q)
	}
	if q := Quantile(h, 0.75); q != 1.5 {
		t.Fatalf("p75 %v", q)
	}
	if q := Quantile(Histogram{1: 0, math.Inf(1): 10}, 0.5); q != 1 {
		t.Fatalf("in +Inf: %v", q)
	}
	if q := Quantile(Histogram{1: 0, math.Inf(1): 0}, 0.5); q != 0 {
		t.Fatalf("empty: %v", q)
	}
}

// Quantiles cover the requests since the window's baseline, not since
// the server started, and a restart starts over.
func TestTrackerTTFT(t *testing.T) {
	var tr Tracker
	t0 := time.Now()
	base := Histogram{1: 1000, 2: 1000, math.Inf(1): 1000} // all old requests under 1s
	if p50, _ := tr.ttft(t0, base); p50 != 0 {
		t.Fatalf("one sample gave %v", p50)
	}
	later := Histogram{1: 1000, 2: 1010, math.Inf(1): 1010} // ten new ones in (1,2]
	if p50, p95 := tr.ttft(t0.Add(5*time.Second), later); p50 != 1.5 || p95 != 1.95 {
		t.Fatalf("p50 %v p95 %v", p50, p95)
	}
	// Past the window, the baseline moves up and the old ten drop out.
	quiet := Histogram{1: 1000, 2: 1010, math.Inf(1): 1010}
	tr.ttft(t0.Add(70*time.Second), quiet)
	if p50, _ := tr.ttft(t0.Add(140*time.Second), quiet); p50 != 0 {
		t.Fatalf("a quiet minute gave %v", p50)
	}
	if p50, _ := tr.ttft(t0.Add(145*time.Second), Histogram{1: 1, math.Inf(1): 1}); p50 != 0 {
		t.Fatalf("after a restart %v", p50)
	}
}

// The tracker adds each engine's version and configuration, reading only
// the named fields: SGLang's paths, host and port go nowhere.
func TestTrackerInfo(t *testing.T) {
	for _, c := range []struct {
		name   string
		server fakeServer
		want   Detail
	}{
		{"vllm", fakeServer{"/metrics": {200, "vllm_detail.txt"}, "/version": {200, "vllm_version.json"}},
			Detail{Version: "0.1.dev21830+g8244d1c44.d20261101", KVTokens: 959138, KVDtype: "fp8"}},
		{"sglang", fakeServer{"/metrics": {200, "sglang_detail.txt"}, "/get_server_info": {200, "sglang_server_info.json"}},
			Detail{Version: "0.5.21", KVTokens: 384896, MaxRunning: 8}},
		{"sglang without get_server_info", fakeServer{"/metrics": {200, "sglang_detail.txt"}, "/server_info": {200, "sglang_server_info.json"}},
			Detail{Version: "0.5.21", KVTokens: 384896, MaxRunning: 8}},
		{"llamacpp", fakeServer{"/metrics": {200, "llamacpp.txt"}, "/props": {200, "llamacpp_props.json"}},
			Detail{Version: "b7311-2ed8d09", MaxRunning: 4}},
		{"ollama", fakeServer{"/api/ps": {200, "ollama_ps_details.json"}, "/api/version": {200, "ollama_version.json"}},
			Detail{Version: "0.40.16"}},
		{"tensorfold", fakeServer{"/metrics": {200, "tensorfold.txt"}, "/": {200, "tensorfold_root.json"}},
			Detail{Version: "1.4.2", MaxRunning: 6}},
	} {
		var tr Tracker
		r, ok, err := tr.Read(context.Background(), c.server.fetch(t))
		if err != nil || !ok || r.Detail == nil || *r.Detail != c.want {
			t.Errorf("%s: %+v %v %v", c.name, r.Detail, ok, err)
		}
		b, _ := json.Marshal(r)
		for _, private := range []string{"/home/robot", "0.0.0.0", "8000", "random_seed"} {
			if strings.Contains(string(b), private) {
				t.Errorf("%s: %s leaked: %s", c.name, private, b)
			}
		}
	}
}

func TestOllamaDetails(t *testing.T) {
	r, err := ParseOllamaPS(open(t, "ollama_ps_details.json"))
	if err != nil || len(r.Loaded) != 1 || r.Loaded[0].ParameterSize != "9.0B" || r.Loaded[0].Quantization != "Q8_0" {
		t.Fatalf("%+v %v", r.Loaded, err)
	}
}

// Basic is the shape an older edge's strict decoder accepts: no Detail
// and no fields added to loaded models.
func TestBasicDropsDetail(t *testing.T) {
	r := Reading{Engine: "ollama", Detail: &Detail{Version: "1"},
		Loaded: []LoadedModel{{Name: "m", ParameterSize: "9.0B", Quantization: "Q8_0"}}}
	b, _ := json.Marshal(r.Basic())
	for _, f := range []string{"detail", "parameter_size", "quantization"} {
		if strings.Contains(string(b), f) {
			t.Fatalf("%s in %s", f, b)
		}
	}
	if r.Loaded[0].ParameterSize != "9.0B" {
		t.Fatal("Basic changed the reading it was given")
	}
}

// Strings from a server or a connector are cleaned and bounded, figures
// clamped, and an empty Detail dropped.
func TestSanitizeDetail(t *testing.T) {
	r := Reading{Engine: "vllm", Detail: &Detail{Version: "1.0\x1b[31m" + strings.Repeat("x", 100), KVTokens: math.NaN(), TTFTP95: 1e20}}
	if err := Sanitize(&r); err != nil {
		t.Fatal(err)
	}
	if d := r.Detail; strings.ContainsRune(d.Version, 0x1b) || len(d.Version) > maxShort || d.KVTokens != 0 || d.TTFTP95 != MaxValue {
		t.Fatalf("%+v", d)
	}
	r = Reading{Engine: "vllm", Detail: &Detail{KVTokens: -1}}
	_ = Sanitize(&r)
	if r.Detail != nil {
		t.Fatalf("empty detail kept: %+v", r.Detail)
	}
}

// Tensor-parallel ranks run the same requests; data-parallel groups do not.
func TestQueueCountedOncePerTensorParallelGroup(t *testing.T) {
	for name, c := range map[string]struct {
		tpRank func(dp, tp int) int
		ranks  int // exporting in each group
	}{
		"each group from 0":           {func(_, tp int) int { return tp }, 4},
		"across groups":               {func(dp, tp int) int { return 4*dp + tp }, 4},
		"across groups, one exporter": {func(dp, _ int) int { return 4 * dp }, 1},
	} {
		var page strings.Builder
		for dp := range 2 {
			for tp := range c.ranks {
				rank := c.tpRank(dp, tp)
				l := fmt.Sprintf(`{dp_rank="%d",moe_ep_rank="%d",pp_rank="0",tp_rank="%d"}`, dp, rank, rank)
				fmt.Fprintf(&page, "sglang:num_running_reqs%s %d\nsglang:num_queue_reqs%s %d\n", l, 2+dp, l, 3+dp)
			}
		}
		r, ok, err := Parse(strings.NewReader(page.String()))
		if err != nil || !ok || r.Running != 5 || r.Waiting != 7 {
			t.Errorf("%s: running %v waiting %v (%v, %v), want 5 and 7", name, r.Running, r.Waiting, ok, err)
		}
	}
}
