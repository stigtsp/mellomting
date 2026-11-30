package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"mellomting/internal/discovery"
)

// Ollama's /v1/models carries no context window, so a client of an
// attached Ollama model would be told none. The agent asks Ollama's own
// API for each model whose card lacks one and serves the edge's
// discovery from that list. It reports the window Ollama runs the model
// with, never the trained maximum in model_info: Ollama silently drops
// the start of a prompt longer than num_ctx, so advertising the larger
// number would have clients lose context without an error, where
// advertising none only makes them guess.
//
// Sources, in order:
//   - num_ctx in /api/show's parameters: the model's configured window;
//   - context_length in /api/ps: the window a loaded model runs with,
//     which covers the server default when the model sets no num_ctx.
//
// Either is capped at model_info's <architecture>.context_length. A
// server without these routes (anything but Ollama) answers 404 or 405,
// and the lookup stops at the first.

// Bounds on the lookups: the local server is not trusted any more than
// the edge trusts the agent.
const (
	// maxShowBytes bounds one /api/show answer, which carries the
	// template and the license text.
	maxShowBytes = 4 << 20
	// maxPSBytes bounds the /api/ps answer.
	maxPSBytes = 1 << 20
	// maxWindowLookups bounds the /api/show calls per attach: an Ollama
	// host lists every model it has pulled.
	maxWindowLookups = 64
)

// windowLookupTimeout bounds all of one attach's lookups together, and
// localTransport reaches the local server for the agent's own probes and
// lookups. Variables only so tests can replace them.
var (
	windowLookupTimeout = 10 * time.Second
	localTransport      = func(o Options) http.RoundTripper { return backendTransport(o) }
)

// windowCache is the last window found for each model id, across
// attachments. Every lookup asks again, since an operator can change a
// model's num_ctx, or the server's default, at any time; a lookup that
// fails or finds nothing (the model unloaded, the server busy) keeps the
// last value rather than dropping it, so only a window that really
// changed reattaches.
type windowCache struct {
	mu sync.Mutex
	m  map[string]int
}

func (c *windowCache) get(id string) int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[id]
}

func (c *windowCache) put(id string, n int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[string]int)
	}
	if len(c.m) < probeMaxModels {
		c.m[id] = n
	}
}

// withWindows returns models with a context window filled in where the
// card had none: what Ollama's API reports now, else the last value it
// reported. The list it is given is not changed: the backend watcher
// compares the server's own lists.
func withWindows(ctx context.Context, o Options, models []discovery.Model, cache *windowCache) []discovery.Model {
	out := make([]discovery.Model, len(models))
	copy(out, models)
	var missing []int
	for i := range out {
		if out[i].ContextLength == 0 {
			missing = append(missing, i)
			out[i].ContextLength = cache.get(out[i].ID)
		}
	}
	if len(missing) == 0 {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, windowLookupTimeout)
	defer cancel()
	l := &windowLookup{o: o, client: &http.Client{Transport: localTransport(o)}}
	loaded, err := l.loaded(ctx)
	if errors.Is(err, errNotOllama) {
		return out
	}
	for n, i := range missing {
		if n == maxWindowLookups || ctx.Err() != nil {
			break
		}
		id := out[i].ID
		w, err := l.window(ctx, id, loaded[id])
		if errors.Is(err, errNotOllama) {
			break
		}
		if w > 0 {
			out[i].ContextLength = w
			cache.put(id, w)
		}
	}
	return out
}

// errNotOllama is a server without Ollama's API.
var errNotOllama = errors.New("not an Ollama server")

type windowLookup struct {
	o      Options
	client *http.Client
}

// loaded is /api/ps: each loaded model's runtime window.
func (l *windowLookup) loaded(ctx context.Context) (map[string]int, error) {
	var ps struct {
		Models []struct {
			Name          string          `json:"name"`
			Model         string          `json:"model"`
			ContextLength json.RawMessage `json:"context_length"`
		} `json:"models"`
	}
	if err := l.call(ctx, http.MethodGet, "/api/ps", nil, maxPSBytes, &ps); err != nil {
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

// window is the model's window from /api/show: num_ctx, else the
// loaded window ps reported, capped at the trained context length.
func (l *windowLookup) window(ctx context.Context, id string, loaded int) (int, error) {
	body, err := json.Marshal(map[string]string{"model": id})
	if err != nil {
		return 0, err
	}
	var show struct {
		Parameters string                     `json:"parameters"`
		ModelInfo  map[string]json.RawMessage `json:"model_info"`
	}
	if err := l.call(ctx, http.MethodPost, "/api/show", body, maxShowBytes, &show); err != nil {
		return 0, err
	}
	n := numCtx(show.Parameters)
	if n == 0 {
		n = loaded
	}
	if trained := trainedContext(show.ModelInfo); trained > 0 && n > trained {
		n = trained
	}
	return n, nil
}

// call makes one bounded request to the local server and decodes its
// JSON answer into v.
func (l *windowLookup) call(ctx context.Context, method, route string, body []byte, maxBytes int64, v any) error {
	u := *l.o.Backend
	u.Path = path.Join("/", l.o.Backend.Path, route)
	u.RawQuery = ""
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if l.o.BackendKey != "" {
		req.Header.Set("Authorization", "Bearer "+l.o.BackendKey)
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed:
		return errNotOllama
	case resp.StatusCode != http.StatusOK:
		return errors.New(route + ": " + resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > maxBytes {
		return errors.New(route + ": answer too large")
	}
	return json.Unmarshal(data, v)
}

// numCtx reads num_ctx from /api/show's parameters, one "name value"
// pair per line; 0 when absent or not a valid window.
func numCtx(parameters string) int {
	for line := range strings.Lines(parameters) {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == "num_ctx" {
			n, ok := windowValue(json.RawMessage(f[1]))
			if ok {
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

// windowValue accepts what the edge accepts from a model card: a JSON
// integer in [1, 2^31). Anything else is no window, never a coerced one,
// so the list the agent serves never fails the edge's discovery.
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

// modelListJSON is the discovery answer the agent serves the edge: the
// same shape the edge parses from any server, with the windows found.
func modelListJSON(models []discovery.Model) ([]byte, error) {
	type card struct {
		ID            string `json:"id"`
		Object        string `json:"object"`
		ContextLength int    `json:"context_length,omitempty"`
	}
	data := make([]card, len(models))
	for i, m := range models {
		data[i] = card{ID: m.ID, Object: "model", ContextLength: m.ContextLength}
	}
	return json.Marshal(map[string]any{"object": "list", "data": data})
}
