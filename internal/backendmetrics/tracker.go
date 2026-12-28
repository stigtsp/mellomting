package backendmetrics

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"slices"
	"sync"
	"time"
)

// Histogram is a cumulative Prometheus histogram: the count of
// observations at or below each bucket bound, +Inf included.
type Histogram map[float64]float64

// TTFTWindow is the span the time-to-first-token quantiles cover: long
// enough to hold a few requests on a quiet server, short enough to show
// a queue building.
const TTFTWindow = time.Minute

// infoEvery is how often a server's version and configuration are read
// again: they change only on a restart.
const infoEvery = time.Minute

// maxInfoBody bounds a version or server-info reply.
const maxInfoBody = 256 << 10

// Tracker reads one server repeatedly and adds what a single page
// cannot give: recent quantiles from successive histograms, and the
// engine's version and configuration, read once a minute.
type Tracker struct {
	mu      sync.Mutex
	samples []ttftSample
	info    Detail
	infoAt  time.Time
	engine  string
}

type ttftSample struct {
	at time.Time
	h  Histogram
}

// Read is backendmetrics.Read with Detail filled in.
func (t *Tracker) Read(ctx context.Context, fetch Fetch) (Reading, bool, error) {
	r, ok, err := Read(ctx, fetch)
	if err != nil || !ok {
		return r, ok, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if r.Engine != t.engine || now.Sub(t.infoAt) >= infoEvery {
		t.engine = r.Engine
		t.info = readInfo(ctx, fetch, r.Engine)
		t.infoAt = now
	}
	d := Detail{}
	if r.Detail != nil {
		d = *r.Detail
	}
	d.Version = t.info.Version
	d.Quantization = t.info.Quantization
	d.MaxRunning = t.info.MaxRunning
	if d.KVTokens == 0 {
		d.KVTokens = t.info.KVTokens
	}
	if d.KVDtype == "" {
		d.KVDtype = t.info.KVDtype
	}
	d.TTFTP50, d.TTFTP95 = t.ttft(now, r.ttft)
	r.Detail = &d
	return r, true, Sanitize(&r)
}

// ttft records h and returns the median and 95th percentile of the
// observations since the oldest sample within TTFTWindow; zero when
// there were none.
func (t *Tracker) ttft(now time.Time, h Histogram) (p50, p95 float64) {
	if h == nil {
		t.samples = nil
		return 0, 0
	}
	t.samples = append(t.samples, ttftSample{now, h})
	// Keep the newest sample at least TTFTWindow old as the baseline.
	for len(t.samples) > 2 && now.Sub(t.samples[1].at) >= TTFTWindow {
		t.samples = t.samples[1:]
	}
	if len(t.samples) < 2 {
		return 0, 0
	}
	base := t.samples[0].h
	delta := Histogram{}
	for le, n := range h {
		d := n - base[le]
		if d < 0 {
			// The server restarted: start over from this page.
			t.samples = t.samples[len(t.samples)-1:]
			return 0, 0
		}
		delta[le] = d
	}
	return Quantile(delta, 0.5), Quantile(delta, 0.95)
}

// Quantile is histogram_quantile's estimate: linear within the bucket
// holding the q-th observation, the largest finite bound when it falls
// in +Inf; 0 for an empty histogram.
func Quantile(h Histogram, q float64) float64 {
	bounds := make([]float64, 0, len(h))
	for le := range h {
		bounds = append(bounds, le)
	}
	slices.Sort(bounds)
	if len(bounds) == 0 {
		return 0
	}
	total := h[bounds[len(bounds)-1]]
	if total <= 0 {
		return 0
	}
	rank := q * total
	prevLE, prevN := 0.0, 0.0
	for _, le := range bounds {
		n := h[le]
		if n >= rank {
			if math.IsInf(le, 1) {
				return prevLE
			}
			if n == prevN {
				return le
			}
			return prevLE + (le-prevLE)*(rank-prevN)/(n-prevN)
		}
		prevLE, prevN = le, n
	}
	return prevLE
}

// MaxConcurrency is the requests the server says it runs at once:
// SGLang's max_running_requests, llama.cpp's slots (--parallel) or
// TensorFold's max_batch_size. 0 when it does not say, as vLLM and
// Ollama do not: no API reports vLLM's --max-num-seqs or
// OLLAMA_NUM_PARALLEL, and a guess would either waste the server or
// queue on it.
func MaxConcurrency(ctx context.Context, fetch Fetch) int {
	engine := "llamacpp" // /props answers without --metrics, which the load report needs
	if r, ok, err := Read(ctx, fetch); err == nil && ok {
		engine = r.Engine
	}
	n := readInfo(ctx, fetch, engine).MaxRunning
	if !(n >= 1) || n > math.MaxInt32 {
		return 0
	}
	return int(n)
}

// readInfo asks the engine its version and configuration. Only the
// named fields are read: SGLang's server info also names model and
// tokenizer paths, host and port, which go nowhere.
func readInfo(ctx context.Context, fetch Fetch, engine string) Detail {
	get := func(path string, v any) bool {
		status, body, err := fetch(ctx, path, maxInfoBody+1)
		if err != nil || status != 200 || len(body) > maxInfoBody {
			return false
		}
		return json.NewDecoder(bytes.NewReader(body)).Decode(v) == nil
	}
	var d Detail
	switch engine {
	case "vllm":
		var v struct {
			Version string `json:"version"`
		}
		if get("/version", &v) {
			d.Version = v.Version
		}
	case "sglang":
		var v struct {
			Version      string   `json:"version"`
			MaxRunning   *float64 `json:"max_running_requests"`
			MaxTokens    *float64 `json:"max_total_num_tokens"`
			Quantization *string  `json:"quantization"`
			KVDtype      *string  `json:"kv_cache_dtype"`
		}
		// Releases before /server_info have only the second, and later ones
		// remove it.
		if get("/server_info", &v) || get("/get_server_info", &v) {
			d.Version = v.Version
			if v.MaxRunning != nil {
				d.MaxRunning = *v.MaxRunning
			}
			if v.MaxTokens != nil {
				d.KVTokens = *v.MaxTokens
			}
			if v.Quantization != nil {
				d.Quantization = *v.Quantization
			}
			if v.KVDtype != nil && *v.KVDtype != "auto" {
				d.KVDtype = *v.KVDtype
			}
		}
	case "llamacpp":
		// /props also carries the model path and chat template; only
		// these two are decoded. total_slots is --parallel.
		var v struct {
			BuildInfo  string   `json:"build_info"`
			TotalSlots *float64 `json:"total_slots"`
		}
		if get("/props", &v) {
			d.Version = v.BuildInfo
			if v.TotalSlots != nil {
				d.MaxRunning = *v.TotalSlots
			}
		}
	case "ollama":
		var v struct {
			Version string `json:"version"`
		}
		if get("/api/version", &v) {
			d.Version = v.Version
		}
	case "tensorfold":
		// The root status, not the Ollama-compat /api/version the
		// server also answers: max_batch_size is the concurrency its
		// lanes run. Only the named fields are decoded; memory and
		// live rates go nowhere.
		var v struct {
			Version      string   `json:"version"`
			MaxBatchSize *float64 `json:"max_batch_size"`
		}
		if get("/", &v) {
			d.Version = v.Version
			if v.MaxBatchSize != nil {
				d.MaxRunning = *v.MaxBatchSize
			}
		}
	}
	return d
}
