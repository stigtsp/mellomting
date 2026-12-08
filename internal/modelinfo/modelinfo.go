// Package modelinfo asks an inference server's own API what its model
// list leaves out: the context window Ollama runs a model with, and the
// capabilities SGLang and Ollama report (MODEL_METADATA_DESIGN §1, §3a).
// The connector uses it for its local server and the edge for configured
// ones; both reach the server through a Request that carries their own
// network policy and credential.
//
// The window reported is the one Ollama runs the model with, never the
// trained maximum in model_info: Ollama silently drops the start of a
// prompt longer than num_ctx, so the larger number would have clients
// lose context without an error, where none only makes them guess.
// Sources, in order: num_ctx in /api/show's parameters, the model's
// configured window; then context_length in /api/ps, the window a loaded
// model runs with, which covers the server default. Either is capped at
// model_info's <architecture>.context_length.
//
// Capabilities come from SGLang's /model_info (the tool-call and
// reasoning parsers it was started with, image and audio input, whether
// it generates) and Ollama's /api/show capabilities list. vLLM's API
// reports neither, so its models carry none.
//
// The server is not trusted: every answer is bounded, strictly decoded
// and reduced to the few values read. A server without a route answers
// 404 or 405, and the lookups for that engine stop at the first.
package modelinfo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"mellomting/internal/discovery"
)

// Request makes one request to the server's own API, with body as JSON
// when not nil, and returns the status and at most limit bytes of body.
// It may return ErrNotJSON instead of reading a reply of another type.
type Request func(ctx context.Context, method, path string, body []byte, limit int64) (status int, data []byte, err error)

// ErrNotJSON is a reply that is not JSON: not the API asked for, such
// as a server that answers every path with its own page or a stream.
// A Request returns it rather than read such a body to the end.
var ErrNotJSON = errors.New("reply is not JSON")

// Bounds on the lookups.
const (
	// maxShowBytes bounds one /api/show answer, which carries the
	// template and the license text.
	maxShowBytes = 4 << 20
	// maxInfoBytes bounds /api/ps and /get_model_info.
	maxInfoBytes = 1 << 20
	// MaxLookups bounds the /api/show calls per check: an Ollama host
	// lists every model it has pulled.
	MaxLookups = 64
)

// Timeout bounds all of one check's requests together. A variable only
// so tests can shorten it.
var Timeout = 10 * time.Second

// Cache is the last window and capabilities found for each model id.
// Every check asks again, since an operator can change a model's num_ctx
// or the server's default at any time; a lookup that fails or finds
// nothing (the model unloaded, the server busy) keeps the last value
// rather than dropping it, so a value only changes when the server
// reports a different one. A nil *Cache keeps nothing.
type Cache struct {
	mu sync.Mutex
	m  map[string]entry
}

type entry struct {
	window int
	caps   discovery.Capabilities
}

// maxCached bounds the cache: ids come from the server.
const maxCached = 1024

func (c *Cache) get(id string) entry {
	if c == nil {
		return entry{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[id]
}

func (c *Cache) put(id string, window int, caps discovery.Capabilities) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[string]entry)
	}
	e, ok := c.m[id]
	if !ok && len(c.m) >= maxCached {
		return
	}
	if window > 0 {
		e.window = window
	}
	if caps.Known {
		e.caps = caps
	}
	c.m[id] = e
}

// Enrich returns models with the window filled in where the card had
// none and the capabilities where it reported none: what the server's
// API reports now, else the last value it reported. The list it is
// given is not changed.
func Enrich(ctx context.Context, do Request, models []discovery.Model, cache *Cache) []discovery.Model {
	out := make([]discovery.Model, len(models))
	copy(out, models)
	var want []int
	for i := range out {
		window, caps := out[i].ContextLength == 0, !out[i].Caps.Known
		if !window && !caps {
			continue
		}
		e := cache.get(out[i].ID)
		if window {
			out[i].ContextLength = e.window
		}
		if caps {
			out[i].Caps = e.caps
		}
		want = append(want, i)
	}
	if len(want) == 0 {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	l := lookup{do: do}
	if err := l.ollama(ctx, models, out, want, cache); !errors.Is(err, errAbsent) {
		return out
	}
	_ = l.sglang(ctx, models, out, want, cache)
	return out
}

// errAbsent is a server without the engine's API.
var errAbsent = errors.New("route absent")

type lookup struct{ do Request }

// ollama fills in from Ollama's API; errAbsent when the server is not
// Ollama.
func (l lookup) ollama(ctx context.Context, orig, out []discovery.Model, want []int, cache *Cache) error {
	loaded, err := l.loaded(ctx)
	if err != nil {
		return err
	}
	for n, i := range want {
		if n == MaxLookups || ctx.Err() != nil {
			break
		}
		id := out[i].ID
		// /api/ps answered, so this is Ollama: a 404 here is a model
		// removed since the list was read, not a missing route.
		window, caps, err := l.show(ctx, id, loaded[id])
		if err != nil {
			continue
		}
		if orig[i].ContextLength > 0 {
			window = 0 // the card's own window stands
		}
		if orig[i].Caps.Known {
			caps = discovery.Capabilities{}
		}
		if window > 0 {
			out[i].ContextLength = window
		}
		if caps.Known {
			out[i].Caps = caps
		}
		cache.put(id, window, caps)
	}
	return nil
}

// loaded is /api/ps: each loaded model's runtime window.
func (l lookup) loaded(ctx context.Context) (map[string]int, error) {
	var ps struct {
		Models []struct {
			Name          string          `json:"name"`
			Model         string          `json:"model"`
			ContextLength json.RawMessage `json:"context_length"`
		} `json:"models"`
	}
	if err := l.call(ctx, "GET", "/api/ps", nil, maxInfoBytes, &ps); err != nil {
		return nil, err
	}
	out := make(map[string]int, len(ps.Models))
	for _, m := range ps.Models {
		n, ok := windowValue(m.ContextLength)
		if !ok {
			continue
		}
		for _, id := range []string{m.Name, m.Model} {
			if id != "" {
				out[id] = n
			}
		}
	}
	return out, nil
}

// show reads one model from /api/show: its window (num_ctx, else the
// loaded window, capped at the trained context length) and its
// capabilities.
func (l lookup) show(ctx context.Context, id string, loaded int) (int, discovery.Capabilities, error) {
	body, err := json.Marshal(map[string]string{"model": id})
	if err != nil {
		return 0, discovery.Capabilities{}, err
	}
	var show struct {
		Parameters   string                     `json:"parameters"`
		ModelInfo    map[string]json.RawMessage `json:"model_info"`
		Capabilities []string                   `json:"capabilities"`
	}
	if err := l.call(ctx, "POST", "/api/show", body, maxShowBytes, &show); err != nil {
		return 0, discovery.Capabilities{}, err
	}
	n := numCtx(show.Parameters)
	if n == 0 {
		n = loaded
	}
	if trained := trainedContext(show.ModelInfo); trained > 0 && n > trained {
		n = trained
	}
	return n, ollamaCaps(show.Capabilities), nil
}

// ollamaCaps maps Ollama's capability names; unknown when it lists none.
func ollamaCaps(list []string) discovery.Capabilities {
	if len(list) == 0 || len(list) > 64 {
		return discovery.Capabilities{}
	}
	has := func(s string) bool { return slices.Contains(list, s) }
	return discovery.Capabilities{
		Known:     true,
		Tools:     has("tools"),
		Reasoning: has("thinking"),
		Image:     has("vision"),
		Audio:     has("audio"),
		Embedding: has("embedding") && !has("completion"),
	}
}

// sglangModelInfo is SGLang's model info answer.
type sglangModelInfo struct {
	Served       string          `json:"served_model_name"`
	IsGeneration *bool           `json:"is_generation"`
	ToolParser   json.RawMessage `json:"tool_call_parser"`
	ReasonParser json.RawMessage `json:"reasoning_parser"`
	ImageInput   bool            `json:"has_image_understanding"`
	AudioInput   bool            `json:"has_audio_understanding"`
}

// sglang fills in the capabilities SGLang's /model_info reports for the
// one model it serves. /get_model_info is the same answer under its older
// name, which current SGLang logs a deprecation warning for on every call;
// it is asked only of a server without /model_info.
func (l lookup) sglang(ctx context.Context, orig, out []discovery.Model, want []int, cache *Cache) error {
	var info sglangModelInfo
	err := l.call(ctx, "GET", "/model_info", nil, maxInfoBytes, &info)
	if errors.Is(err, errAbsent) {
		err = l.call(ctx, "GET", "/get_model_info", nil, maxInfoBytes, &info)
	}
	if err != nil {
		return err
	}
	if info.IsGeneration == nil {
		return errAbsent // not SGLang's answer
	}
	caps := discovery.Capabilities{
		Known:     true,
		Tools:     setString(info.ToolParser),
		Reasoning: setString(info.ReasonParser),
		Image:     info.ImageInput,
		Audio:     info.AudioInput,
		Embedding: !*info.IsGeneration,
	}
	for _, i := range want {
		// One SGLang process serves one model; its served name is the
		// id it lists.
		if out[i].ID != info.Served && len(out) != 1 {
			continue
		}
		if !orig[i].Caps.Known {
			out[i].Caps = caps
			cache.put(out[i].ID, 0, caps)
		}
	}
	return nil
}

// setString reports a JSON string that is set: a parser SGLang was
// started with, rather than null or "".
func setString(raw json.RawMessage) bool {
	var s string
	return json.Unmarshal(raw, &s) == nil && s != "" && s != "null" && s != "none"
}

// call makes one request and decodes its JSON answer into v.
func (l lookup) call(ctx context.Context, method, path string, body []byte, limit int64, v any) error {
	status, data, err := l.do(ctx, method, path, body, limit+1)
	if errors.Is(err, ErrNotJSON) {
		return errAbsent
	}
	if err != nil {
		return err
	}
	switch {
	case status == 404 || status == 405:
		return errAbsent
	case status != 200:
		return errors.New(path + ": status " + strconv.Itoa(status))
	case int64(len(data)) > limit:
		return errors.New(path + ": answer too large")
	}
	return json.Unmarshal(data, v)
}

// numCtx reads num_ctx from /api/show's parameters, one "name value"
// pair per line; 0 when absent or not a valid window.
func numCtx(parameters string) int {
	for line := range strings.Lines(parameters) {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == "num_ctx" {
			if n, ok := windowValue(json.RawMessage(f[1])); ok {
				return n
			}
		}
	}
	return 0
}

// trainedContext is model_info's <general.architecture>.context_length;
// 0 when either is missing or invalid.
func trainedContext(info map[string]json.RawMessage) int {
	var arch string
	if err := json.Unmarshal(info["general.architecture"], &arch); err != nil || arch == "" {
		return 0
	}
	n, _ := windowValue(info[arch+".context_length"])
	return n
}

// windowValue accepts what a model card's window may be: a JSON integer
// in [1, 2^31). Anything else is no window, never a coerced one.
func windowValue(raw json.RawMessage) (int, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || len(raw) > 10 {
		return 0, false
	}
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || n < 1 || n >= 1<<31 {
		return 0, false
	}
	return int(n), true
}
