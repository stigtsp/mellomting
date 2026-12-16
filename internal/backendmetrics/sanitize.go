package backendmetrics

import (
	"errors"
	"math"
	"unicode/utf8"
)

// MaxValue caps every figure taken from a server's or a connector's
// report, so neither can draw absurd graphs or produce an +Inf that
// /stats cannot encode.
const MaxValue = 1e12

// Sanitize checks a reading, from a server or a connector: a known engine,
// every figure finite and within [0, MaxValue], cache use at most
// 100 %, at most MaxLoaded models with clean names.
func Sanitize(r *Reading) error {
	switch r.Engine {
	case "vllm", "sglang", "llamacpp", "ollama", "tensorfold":
	default:
		return errors.New("unknown engine")
	}
	clamp(&r.Running, &r.Waiting, &r.KVPercent, &r.PromptTokens, &r.GenerationTokens, &r.Preemptions,
		&r.CacheHits, &r.CacheQueries, &r.CacheHitRate)
	r.KVPercent = min(r.KVPercent, 100)
	r.CacheHitRate = min(r.CacheHitRate, 1)
	r.CacheHits = min(r.CacheHits, r.CacheQueries)
	if len(r.Loaded) > MaxLoaded {
		r.Loaded = r.Loaded[:MaxLoaded]
	}
	for i := range r.Loaded {
		r.Loaded[i].Name = clean(r.Loaded[i].Name)
		r.Loaded[i].VRAMBytes = max(r.Loaded[i].VRAMBytes, 0)
		r.Loaded[i].ParameterSize = cleanShort(r.Loaded[i].ParameterSize)
		r.Loaded[i].Quantization = cleanShort(r.Loaded[i].Quantization)
	}
	r.GPUs = sanitizeGPUs(r.GPUs)
	if d := r.Detail; d != nil {
		clamp(&d.KVTokens, &d.MaxRunning, &d.TTFTP50, &d.TTFTP95)
		d.Version = cleanShort(d.Version)
		d.KVDtype = cleanShort(d.KVDtype)
		d.Quantization = cleanShort(d.Quantization)
		if *d == (Detail{}) {
			r.Detail = nil
		}
	}
	return nil
}

// clamp brings each figure into [0, MaxValue]; NaN becomes 0.
func clamp(vs ...*float64) {
	for _, v := range vs {
		switch {
		case math.IsNaN(*v) || *v < 0:
			*v = 0
		case *v > MaxValue:
			*v = MaxValue
		}
	}
}

// maxShort bounds a version or type name as displayed.
const maxShort = 48

// cleanShort is clean with the tighter bound of a short label.
func cleanShort(s string) string { return cutBytes(clean(s), maxShort) }

// cutBytes cuts s to at most n bytes, on a rune boundary.
func cutBytes(s string, n int) string {
	if len(s) > n {
		s = s[:n]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return s
}
