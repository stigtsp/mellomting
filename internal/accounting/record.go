// Package accounting implements token-usage recording and fixed UTC
// token quotas (PLAN §37-42): a bounded JSONL writer with drop-and-alert
// overflow, backend-reported usage parsing for streaming and non-streaming
// responses, and simple deterministic per-key token windows that can be
// reconstructed by replaying the JSONL log on startup.
//
// Accounting is NOT a tamper-evident audit log (PLAN §41). Prompts,
// responses, tool arguments, and raw backend error bodies are never
// written (PLAN §24, §41, §43).
package accounting

import (
	"encoding/json"
	"time"
)

// UsageStatus classifies how precisely token usage was known (PLAN §38,
// §39).
type UsageStatus string

const (
	// UsageExact means usage came from the backend response.
	UsageExact UsageStatus = "exact"
	// UsageUnknown means no usage was obtained (e.g. a stream ended
	// before usage was emitted); never invent exact counts (PLAN §38).
	UsageUnknown UsageStatus = "unknown"
	// UsageNone means no usage was due: the request was refused or
	// failed before a backend answered it successfully, or the
	// operation (a stored response's retrieval or cancellation)
	// carries none. Keeping it apart from unknown is what lets a
	// reader count the requests whose usage a backend withheld.
	UsageNone UsageStatus = "none"
)

// Record is one JSONL accounting line (PLAN §41). Field names follow the
// documented example exactly so the log is stable and replayable.
type Record struct {
	Time            time.Time   `json:"time"`
	RequestID       string      `json:"request_id"`
	KeyID           string      `json:"key_id"`
	Model           string      `json:"model"`
	Backend         string      `json:"backend"`
	Endpoint        string      `json:"endpoint"`
	Status          int         `json:"status"`
	DurationMS      int64       `json:"duration_ms"`
	InputTokens     int64       `json:"input_tokens"`
	OutputTokens    int64       `json:"output_tokens"`
	TotalTokens     int64       `json:"total_tokens"`
	CachedTokens    int64       `json:"cached_tokens"`
	ReasoningTokens int64       `json:"reasoning_tokens"`
	UsageStatus     UsageStatus `json:"usage_status"`
	Retries         int         `json:"retries"`
	// ChargedTokens is the token count actually settled against quota
	// (PLAN §39): for exact usage it equals total_tokens; for unknown
	// usage it is the configured reservation charged. Replay reconstructs
	// quota from this field so conservatively-charged records survive a
	// restart (PLAN §40).
	ChargedTokens int64 `json:"charged_tokens"`
}

// Usage holds the backend-reported token usage (PLAN §37).
type Usage struct {
	Input     int64
	Output    int64
	Total     int64
	Cached    int64
	Reasoning int64
	Present   bool
}

type inputDetails struct {
	Cached int64 `json:"cached_tokens"`
}
type outputDetails struct {
	Reasoning int64 `json:"reasoning_tokens"`
}

// ParseUsage recognizes both Chat/Completions and Responses usage by field name.
func ParseUsage(body []byte) Usage {
	u, _ := ParseStreamChunk(body)
	return u
}

// ParseStreamChunk also reports a non-null top-level usage field, including
// counts we cannot interpret. Only such a frame can be a synthetic usage chunk.
func ParseStreamChunk(body []byte) (Usage, bool) {
	var top struct {
		Usage    json.RawMessage `json:"usage"`
		Response struct {
			Usage json.RawMessage `json:"usage"`
		} `json:"response"`
	}
	err := json.Unmarshal(body, &top)
	reported := len(top.Usage) > 0 && string(top.Usage) != "null"
	if err == nil {
		for _, raw := range [...]json.RawMessage{top.Usage, top.Response.Usage} {
			if len(raw) > 0 {
				if u := fromUsageJSON(raw); u.Present {
					return u, reported
				}
			}
		}
	}
	return Usage{}, reported
}

// maxUsageTokens bounds a single backend-reported usage value. It is far
// beyond any real model's token count, so a bogus extreme value cannot
// wrap quota counters (PLAN §39).
const maxUsageTokens int64 = 1 << 40

// clampUsage bounds a single usage value to [0, maxUsageTokens] so a
// malformed or malicious backend report cannot inject negatives or values
// that overflow the quota windows (PLAN §39).
func clampUsage(v int64) int64 {
	return min(max(v, 0), maxUsageTokens)
}

func fromUsageJSON(raw json.RawMessage) Usage {
	// A field from the other schema is unknown, even if its type is invalid.
	// Choose the schema before decoding counts; chat takes precedence.
	var shape struct {
		Prompt json.RawMessage `json:"prompt_tokens"`
		Input  json.RawMessage `json:"input_tokens"`
	}
	if json.Unmarshal(raw, &shape) != nil {
		return Usage{}
	}
	switch {
	case len(shape.Prompt) > 0:
		var u struct {
			Input      int64          `json:"prompt_tokens"`
			Output     int64          `json:"completion_tokens"`
			Total      int64          `json:"total_tokens"`
			Prompt     *inputDetails  `json:"prompt_tokens_details"`
			Completion *outputDetails `json:"completion_tokens_details"`
		}
		if json.Unmarshal(raw, &u) == nil {
			return normalizeUsage(u.Input, u.Output, u.Total, u.Prompt, u.Completion)
		}
	case len(shape.Input) > 0:
		var u struct {
			Input      int64          `json:"input_tokens"`
			Output     int64          `json:"output_tokens"`
			Total      int64          `json:"total_tokens"`
			Prompt     *inputDetails  `json:"input_tokens_details"`
			Completion *outputDetails `json:"output_tokens_details"`
		}
		if json.Unmarshal(raw, &u) == nil {
			return normalizeUsage(u.Input, u.Output, u.Total, u.Prompt, u.Completion)
		}
	}
	return Usage{}
}

func normalizeUsage(input, output, total int64, prompt *inputDetails, completion *outputDetails) Usage {
	input, output, total = clampUsage(input), clampUsage(output), clampUsage(total)
	if input == 0 && output == 0 && total == 0 {
		return Usage{}
	}
	u := Usage{Input: input, Output: output, Total: total, Present: true}
	if u.Total == 0 {
		u.Total = satAdd(u.Input, u.Output)
	}
	if prompt != nil {
		u.Cached = clampUsage(prompt.Cached)
	}
	if completion != nil {
		u.Reasoning = clampUsage(completion.Reasoning)
	}
	return u
}

// hourKey is the start of the fixed UTC hour window for a time.
func hourKey(t time.Time) int64 {
	return t.UTC().Unix() - t.UTC().Unix()%3600
}

// dayKey is the start of the fixed UTC day window for a time.
func dayKey(t time.Time) int64 {
	return t.UTC().Unix() - t.UTC().Unix()%86400
}

// StatusOf classifies captured usage. Usage that a backend never
// reported must never be presented as exact (PLAN §38).
func StatusOf(u Usage) UsageStatus {
	if u.Present {
		return UsageExact
	}
	return UsageUnknown
}
