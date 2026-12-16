package topview

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// num prints a count or rate compactly: 0.4, 42, 3.1k, 12M.
func num(v float64) string {
	switch a := math.Abs(v); {
	case v == 0:
		return "0"
	case a < 10:
		return trimZero(fmt.Sprintf("%.1f", v))
	case a < 1000:
		return fmt.Sprintf("%.0f", v)
	case a < 1e6:
		return trimZero(fmt.Sprintf("%.1f", v/1e3)) + "k"
	case a < 1e9:
		return trimZero(fmt.Sprintf("%.1f", v/1e6)) + "M"
	}
	return trimZero(fmt.Sprintf("%.1f", v/1e9)) + "G"
}

// rateNum prints a rate for a column or a figure that updates every
// second: one decimal below 10 and on the k and M scales, kept when it
// is 0, so 1.0 becoming 0.1 or 1.5k becoming 1.0k does not change the
// width. A count is num's: "5 in 5m", not "5.0".
func rateNum(v float64) string {
	// Each scale is chosen by the value as it would print, so 9.96 is
	// 10, not 10.0.
	r1 := func(x float64) float64 { return math.Abs(math.Round(x*10) / 10) }
	switch {
	case v == 0:
		return "0"
	case r1(v) == 0:
		return "<0.1"
	case r1(v) < 10:
		return fmt.Sprintf("%.1f", v)
	case math.Abs(math.Round(v)) < 1000:
		return fmt.Sprintf("%.0f", v)
	case r1(v/1e3) < 1000:
		return fmt.Sprintf("%.1fk", v/1e3)
	case r1(v/1e6) < 1000:
		return fmt.Sprintf("%.1fM", v/1e6)
	}
	return fmt.Sprintf("%.1fG", v/1e9)
}

// wholeRate prints a rate where a fraction says nothing, tokens or
// bytes a second: whole numbers, <1 for a trickle, and rateNum's fixed
// decimal on the k and M scales.
func wholeRate(v float64) string {
	switch a := math.Abs(v); {
	case v == 0:
		return "0"
	case math.Round(a) == 0:
		return "<1"
	case math.Round(a) < 1000:
		return fmt.Sprintf("%.0f", v)
	}
	return rateNum(v)
}

func trimZero(s string) string { return strings.TrimSuffix(s, ".0") }

// Keep BYTES OUT steady as a stream crosses whole unit boundaries.
// Promote after rounding so the counter never shows 1000 KB.
func requestBytes(n int64) string {
	units := [...]string{"B", "KB", "MB", "GB", "TB", "PB", "EB"}
	scale, value := int64(1), n
	i := 0
	for value >= 1000 {
		i++
		scale *= 1000
		value = n/scale + (n%scale+scale/2)/scale
	}
	return fmt.Sprintf("%d %s", value, units[i])
}

// size prints bytes: 512 B, 12 KB, 3.4 MB.
func size(v float64) string {
	switch {
	case v < 1000:
		return fmt.Sprintf("%.0f B", v)
	case v < 1e6:
		return trimZero(fmt.Sprintf("%.1f", v/1e3)) + " KB"
	case v < 1e9:
		return trimZero(fmt.Sprintf("%.1f", v/1e6)) + " MB"
	}
	return trimZero(fmt.Sprintf("%.1f", v/1e9)) + " GB"
}

// sizeShort is size without the space, for a graph's scale: 1.5MB.
func sizeShort(v float64) string { return strings.Replace(size(v), " ", "", 1) }

// elapsed keeps ticking counters steady between whole seconds.
func elapsed(d time.Duration) string { return dur(d.Truncate(time.Second)) }

// dur prints a duration in its two largest units: 850ms, 41s, 2m31s,
// 17h09m.
func dur(d time.Duration) string {
	switch {
	case d <= 0:
		return "0s"
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%ds", int64(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd%02dh", int(d.Hours())/24, int(d.Hours())%24)
}

func ms(n int64) time.Duration { return time.Duration(n) * time.Millisecond }

// limitName is the configuration key behind a refusal reason, as an
// operator would look it up.
func limitName(reason string) string {
	switch reason {
	case "key_concurrency":
		return "concurrent_requests"
	case "key_rate":
		return "requests_per_second"
	case "global_inflight":
		return "max_inflight_requests"
	case "global_rate":
		return "global rate limit"
	case "source_rate":
		return "per-source rate limit"
	case "quota":
		return "token quota"
	case "backend_queue":
		return "backend queue"
	case "auth":
		return "authentication"
	case "body_budget":
		return "request memory budget"
	case "draining":
		return "daemon shutting down"
	}
	return reason
}

// engineName is how a backend engine is written.
func engineName(e string) string {
	switch e {
	case "vllm":
		return "vLLM"
	case "sglang":
		return "SGLang"
	case "llamacpp":
		return "llama.cpp"
	case "ollama":
		return "Ollama"
	case "tensorfold":
		return "TensorFold"
	}
	return e
}
