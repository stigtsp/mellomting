package backendmetrics

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	// MaxBody bounds a /metrics page. vLLM's runs to tens of KiB; the
	// bound leaves room for histograms on many models.
	MaxBody = 1 << 20
	// maxLine skips label-heavy lines rather than buffering them; the
	// allow-listed series are short.
	maxLine = 4 << 10
	// MaxOllamaBody bounds an /api/ps reply.
	MaxOllamaBody = 256 << 10
	// MaxLoaded bounds the loaded models kept from one Ollama server.
	MaxLoaded = 16
	// maxModelName bounds a loaded model's name as displayed.
	maxModelName = 128
)

var errTooLarge = errors.New("metrics page too large")

// gauge kinds the allow-list maps names to.
type kind int

const (
	running kind = iota
	waiting
	cachePrimary  // vLLM's current name; wins when present
	cacheFallback // vLLM's older name
	prompt
	generation
	preemptions
	kvTokens   // KV cache capacity in tokens
	kvInfo     // vLLM's cache_config_info: capacity and dtype in labels
	ttftBucket // one bucket of the time-to-first-token histogram
	// Prefix cache: tokens looked up and found (vLLM), prompt tokens
	// served from the cache, counted apart from the uncached ones
	// (llama.cpp), a recent ratio (SGLang), and tokens restored from
	// the cache while the prompt counter already includes them
	// (TensorFold).
	cacheQueries
	cacheHits
	cachedPrompt
	cacheHitTokens
	cacheRate
)

type metric struct {
	engine string
	kind   kind
}

// allow is every series kept. Anything else is skipped before its
// labels are looked at.
var allow = map[string]metric{
	"vllm:num_requests_running":       {"vllm", running},
	"vllm:num_requests_waiting":       {"vllm", waiting},
	"vllm:kv_cache_usage_perc":        {"vllm", cachePrimary},
	"vllm:gpu_cache_usage_perc":       {"vllm", cacheFallback},
	"vllm:prompt_tokens_total":        {"vllm", prompt},
	"vllm:generation_tokens_total":    {"vllm", generation},
	"vllm:num_preemptions_total":      {"vllm", preemptions},
	"vllm:prefix_cache_queries_total": {"vllm", cacheQueries},
	"vllm:prefix_cache_hits_total":    {"vllm", cacheHits},
	"sglang:cache_hit_rate":           {"sglang", cacheRate},
	"sglang:num_running_reqs":         {"sglang", running},
	"sglang:num_queue_reqs":           {"sglang", waiting},
	"sglang:token_usage":              {"sglang", cachePrimary},
	"sglang:prompt_tokens_total":      {"sglang", prompt},
	"sglang:generation_tokens_total":  {"sglang", generation},
	"sglang:max_total_num_tokens":     {"sglang", kvTokens},
	// llama-server with --metrics. Its prompt counter leaves out tokens
	// reused from the cache, which vLLM's and SGLang's include, so the
	// two are summed.
	"llamacpp:requests_processing":        {"llamacpp", running},
	"llamacpp:requests_deferred":          {"llamacpp", waiting},
	"llamacpp:prompt_tokens_total":        {"llamacpp", prompt},
	"llamacpp:prompt_tokens_cached_total": {"llamacpp", cachedPrompt},
	"llamacpp:tokens_predicted_total":     {"llamacpp", generation},

	// TensorFold. Its prompt counter includes tokens restored from
	// the cache, as vLLM's does, so cached is a hit count only. Its
	// prompt_cache_lookups_total and prompt_cache_lost_tokens_total
	// count requests by reason and tokens lost, not tokens looked up
	// and found, so the hit rate comes from cached over prompt instead.
	"tensorfold:requests_running":                   {"tensorfold", running},
	"tensorfold:requests_waiting":                   {"tensorfold", waiting},
	"tensorfold:kv_cache_usage_ratio":               {"tensorfold", cachePrimary},
	"tensorfold:prompt_tokens_total":                {"tensorfold", prompt},
	"tensorfold:prompt_tokens_cached_total":         {"tensorfold", cacheHitTokens},
	"tensorfold:generation_tokens_total":            {"tensorfold", generation},
	"tensorfold:time_to_first_token_seconds_bucket": {"tensorfold", ttftBucket},

	"vllm:cache_config_info":                    {"vllm", kvInfo},
	"vllm:time_to_first_token_seconds_bucket":   {"vllm", ttftBucket},
	"sglang:time_to_first_token_seconds_bucket": {"sglang", ttftBucket},
}

// maxBuckets bounds the distinct bucket bounds kept of one histogram.
const maxBuckets = 64

// Parse reads a Prometheus text page from vLLM, SGLang, llama.cpp or
// TensorFold. ok is false when the page has no running or waiting series:
// another Mellomting, a non-inference server, or an engine started
// without metrics. Values that are not finite and non-negative are dropped.
func Parse(r io.Reader) (Reading, bool, error) {
	var out Reading
	br := bufio.NewReaderSize(r, maxLine)
	var total int
	var primary, fallback float64
	var havePrimary, haveFallback bool
	ranks := map[queueSeries]float64{}
	for {
		line, err := br.ReadSlice('\n')
		total += len(line)
		if total > MaxBody {
			return Reading{}, false, errTooLarge
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			// Over maxLine: discard the rest of it.
			for errors.Is(err, bufio.ErrBufferFull) {
				line, err = br.ReadSlice('\n')
				total += len(line)
				if total > MaxBody {
					return Reading{}, false, errTooLarge
				}
			}
			if err != nil && err != io.EOF {
				return Reading{}, false, err
			}
			if err == io.EOF {
				break
			}
			continue
		}
		if len(line) > 0 {
			if m, labels, v, ok := sample(line); ok {
				if out.Engine == "" {
					out.Engine = m.engine
				}
				switch m.kind {
				case running, waiting:
					out.HasQueue = true
					if group, ok := rankGroup(labels); ok {
						k := queueSeries{m.kind, group}
						if v <= ranks[k] {
							break
						}
						v, ranks[k] = v-ranks[k], v
					}
					if m.kind == running {
						out.Running += v
					} else {
						out.Waiting += v
					}
				case cachePrimary:
					primary, havePrimary = max(primary, v), true
				case cacheFallback:
					fallback, haveFallback = max(fallback, v), true
				case prompt:
					out.PromptTokens += v
				case generation:
					out.GenerationTokens += v
				case preemptions:
					out.Preemptions += v
				case cacheQueries:
					out.CacheQueries += v
					out.HasCache = true
				case cacheHits:
					out.CacheHits += v
					out.HasCache = true
				case cachedPrompt:
					out.PromptTokens += v
					out.CacheHits += v
					out.HasCache = true
				case cacheHitTokens:
					out.CacheHits += v
					out.HasCache = true
				case cacheRate:
					// One per tensor-parallel rank, of the one cache.
					out.CacheHitRate = max(out.CacheHitRate, v)
					out.HasCache = true
				case kvTokens:
					// Each tensor-parallel rank reports the one pool.
					out.detail().KVTokens = max(out.detail().KVTokens, v)
				case kvInfo:
					if n, err := strconv.ParseFloat(label(labels, "kv_cache_size_tokens"), 64); err == nil {
						out.detail().KVTokens = max(out.detail().KVTokens, n)
					}
					if dt := label(labels, "cache_dtype"); dt != "" && dt != "auto" {
						out.detail().KVDtype = dt
					}
				case ttftBucket:
					le, err := strconv.ParseFloat(label(labels, "le"), 64)
					if err != nil || math.IsNaN(le) {
						break
					}
					if out.ttft == nil {
						out.ttft = Histogram{}
					}
					// Summed across label sets: per engine, model and,
					// on SGLang, streaming or not.
					if _, ok := out.ttft[le]; ok || len(out.ttft) < maxBuckets {
						out.ttft[le] += v
					}
				}
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return Reading{}, false, err
		}
	}
	if !out.HasQueue {
		return Reading{}, false, nil
	}
	switch {
	case havePrimary:
		out.KVPercent, out.HasKV = min(primary*100, 100), true
	case haveFallback:
		out.KVPercent, out.HasKV = min(fallback*100, 100), true
	}
	if (out.Engine == "llamacpp" || out.Engine == "tensorfold") && out.HasCache {
		// Every prompt token was looked up: PromptTokens holds both kinds.
		out.CacheQueries = out.PromptTokens
	}
	out.CacheHitRate = min(out.CacheHitRate, 1)
	out.At = time.Now()
	return out, true, nil
}

// sample parses one allow-listed series line: name, optional labels
// (returned unparsed, without the braces), value, optional timestamp.
func sample(line []byte) (metric, []byte, float64, bool) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] == '#' {
		return metric{}, nil, 0, false
	}
	end := bytes.IndexAny(line, "{ \t")
	if end < 0 {
		return metric{}, nil, 0, false
	}
	m, ok := allow[string(line[:end])]
	if !ok {
		return metric{}, nil, 0, false
	}
	rest := line[end:]
	var labels []byte
	if rest[0] == '{' {
		close := bytes.LastIndexByte(rest, '}')
		if close < 0 {
			return metric{}, nil, 0, false
		}
		labels = rest[1:close]
		rest = rest[close+1:]
	}
	fields := bytes.Fields(rest)
	if len(fields) == 0 {
		return metric{}, nil, 0, false
	}
	v, err := strconv.ParseFloat(string(fields[0]), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return metric{}, nil, 0, false
	}
	return m, labels, v, true
}

// queueSeries is one queue gauge of one group of SGLang ranks.
type queueSeries struct {
	kind  kind
	group string
}

// rankGroup is what an SGLang series' labels say apart from its rank
// within a tensor-parallel group. SGLang can export every rank, each
// reporting its group's requests, so a group counts once, at its highest.
// tp_rank alone does not tell groups apart: under DP attention it is
// numbered across them, and dp_rank names the group.
func rankGroup(labels []byte) (string, bool) {
	tp := label(labels, "tp_rank")
	if tp == "" {
		return "", false
	}
	group := strings.Replace(string(labels), `moe_ep_rank="`+label(labels, "moe_ep_rank")+`"`, "", 1)
	return strings.Replace(group, `tp_rank="`+tp+`"`, "", 1), true
}

// label is the value of one label in a series' label list, "" when
// absent or malformed. Values are Prometheus-escaped strings.
func label(labels []byte, name string) string {
	for len(labels) > 0 {
		eq := bytes.IndexByte(labels, '=')
		if eq < 0 || eq+1 >= len(labels) || labels[eq+1] != '"' {
			return ""
		}
		key := string(bytes.TrimSpace(labels[:eq]))
		var val []byte
		i := eq + 2
		for ; i < len(labels) && labels[i] != '"'; i++ {
			if labels[i] == '\\' && i+1 < len(labels) {
				i++
				switch labels[i] {
				case 'n':
					val = append(val, '\n')
				default:
					val = append(val, labels[i])
				}
				continue
			}
			val = append(val, labels[i])
		}
		if i >= len(labels) {
			return ""
		}
		if key == name {
			return string(val)
		}
		labels = bytes.TrimLeft(labels[i+1:], ", ")
	}
	return ""
}

// ParseOllamaPS reads Ollama's GET /api/ps: the models loaded now. It
// reports no queue: Ollama publishes none.
func ParseOllamaPS(r io.Reader) (Reading, error) {
	body, err := io.ReadAll(io.LimitReader(r, MaxOllamaBody+1))
	if err != nil {
		return Reading{}, err
	}
	if len(body) > MaxOllamaBody {
		return Reading{}, errTooLarge
	}
	var ps struct {
		Models []struct {
			Name      string    `json:"name"`
			SizeVRAM  int64     `json:"size_vram"`
			ExpiresAt time.Time `json:"expires_at"`
			Details   struct {
				ParameterSize string `json:"parameter_size"`
				Quantization  string `json:"quantization_level"`
			} `json:"details"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &ps); err != nil {
		return Reading{}, err
	}
	out := Reading{Engine: "ollama", At: time.Now()}
	for _, m := range ps.Models {
		if len(out.Loaded) == MaxLoaded {
			break
		}
		out.Loaded = append(out.Loaded, LoadedModel{Name: clean(m.Name), VRAMBytes: max(m.SizeVRAM, 0), ExpiresAt: m.ExpiresAt,
			ParameterSize: m.Details.ParameterSize, Quantization: m.Details.Quantization})
	}
	return out, nil
}

// clean drops control characters and bounds the length: a model name
// is the remote server's text and ends up on an operator's terminal.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	return cutBytes(s, maxModelName)
}
