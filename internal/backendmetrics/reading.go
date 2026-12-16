// Package backendmetrics reads load figures inference servers publish
// about themselves — vLLM, SGLang, llama.cpp and TensorFold on /metrics,
// Ollama on /api/ps — so `mellomting top` can show whether a server is
// running or queueing what the edge sent it (PLAN §43.2).
package backendmetrics

import "time"

// Reading is one server's latest report. Engine is "vllm", "sglang",
// "llamacpp", "tensorfold" or "ollama". HasQueue is false for an engine
// that reports no queue (Ollama), so the view shows its loaded models
// instead of zeros.
type Reading struct {
	Engine    string  `json:"engine"`
	HasQueue  bool    `json:"has_queue,omitempty"`
	Running   float64 `json:"running,omitempty"`
	Waiting   float64 `json:"waiting,omitempty"`
	KVPercent float64 `json:"kv_percent,omitempty"`
	// HasKV tells a KVPercent of 0 from an engine that reports none.
	HasKV bool `json:"has_kv,omitempty"`
	// CacheHits and CacheQueries count prompt tokens looked up in the
	// prefix cache and found there, since the engine started (vLLM,
	// llama.cpp). SGLang reports only a recent ratio, CacheHitRate.
	// HasCache is set when either is reported.
	CacheHits        float64       `json:"cache_hits_total,omitempty"`
	CacheQueries     float64       `json:"cache_queries_total,omitempty"`
	CacheHitRate     float64       `json:"cache_hit_rate,omitempty"`
	HasCache         bool          `json:"has_cache,omitempty"`
	PromptTokens     float64       `json:"prompt_tokens_total,omitempty"`
	GenerationTokens float64       `json:"generation_tokens_total,omitempty"`
	Preemptions      float64       `json:"preemptions_total,omitempty"`
	Loaded           []LoadedModel `json:"loaded,omitempty"`
	At               time.Time     `json:"at"`
	// Detail is what top shows beyond load; nil when none is known. A
	// connector sends it only to an edge that asks (see Basic).
	Detail *Detail `json:"detail,omitempty"`
	// GPUs are the connector's host's, when its operator enabled
	// attach.gpus; a connector sends them only to an edge that asks (see
	// Basic).
	GPUs []GPU `json:"gpus,omitempty"`

	// ttft is the cumulative time-to-first-token histogram of this
	// page; a Tracker turns successive ones into recent quantiles.
	ttft Histogram
}

// Detail is a server's engine version and configuration, and its
// recent time to first token. Each field is zero when unknown.
type Detail struct {
	Version string `json:"version,omitempty"`
	// KVTokens is the KV cache's capacity in tokens.
	KVTokens float64 `json:"kv_tokens,omitempty"`
	// KVDtype is the KV cache's element type when it is not the model's
	// own, such as fp8.
	KVDtype      string `json:"kv_dtype,omitempty"`
	Quantization string `json:"quantization,omitempty"`
	// MaxRunning is the requests the engine runs at once (SGLang's
	// max_running_requests).
	MaxRunning float64 `json:"max_running,omitempty"`
	// TTFTP50 and TTFTP95 are seconds to first token over the last
	// TTFTWindow.
	TTFTP50 float64 `json:"ttft_p50,omitempty"`
	TTFTP95 float64 `json:"ttft_p95,omitempty"`
}

// LoadedModel is a model resident on an Ollama server.
type LoadedModel struct {
	Name      string    `json:"name"`
	VRAMBytes int64     `json:"vram_bytes,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	// ParameterSize ("9.0B") and Quantization ("Q8_0") are Ollama's
	// own descriptions; sent only with Detail.
	ParameterSize string `json:"parameter_size,omitempty"`
	Quantization  string `json:"quantization,omitempty"`
}

func (r *Reading) detail() *Detail {
	if r.Detail == nil {
		r.Detail = &Detail{}
	}
	return r.Detail
}

// Basic is r in the shape edges older than Detail decode: their decoder
// refuses unknown fields, so a connector sends the rest only when asked.
func (r Reading) Basic() Reading {
	r.Detail, r.GPUs = nil, nil
	if r.Loaded != nil {
		loaded := make([]LoadedModel, len(r.Loaded))
		for i, m := range r.Loaded {
			loaded[i] = LoadedModel{Name: m.Name, VRAMBytes: m.VRAMBytes, ExpiresAt: m.ExpiresAt}
		}
		r.Loaded = loaded
	}
	return r
}
