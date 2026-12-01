package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"path"
	"time"

	"mellomting/internal/discovery"
	"mellomting/internal/modelinfo"
)

// The agent answers the edge's discovery from its own probe of the local
// server, with what the server's own API adds to its model list: the
// context window Ollama runs a model with, and the capabilities SGLang
// and Ollama report (internal/modelinfo). The edge parses these cards
// as it parses any server's, so it needs nothing agent-specific.

// localTransport reaches the local server for the agent's own probes
// and lookups. A variable only so tests can replace it.
var localTransport = func(o Options) http.RoundTripper { return backendTransport(o) }

func localProbeClient(o Options) *http.Client {
	return &http.Client{
		Transport: localTransport(o), Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// withInfo is models with what modelinfo finds filled in. The list it
// is given is not changed: the backend watcher compares the server's own
// lists, and a lookup that fails must not look like a model change.
func withInfo(ctx context.Context, o Options, models []discovery.Model) []discovery.Model {
	return modelinfo.Enrich(ctx, localRequest(o), models, o.info)
}

// localRequest makes modelinfo's requests to the local server, with the
// backend key when one is configured.
func localRequest(o Options) modelinfo.Request {
	client := localProbeClient(o)
	return func(ctx context.Context, method, route string, body []byte, limit int64) (int, []byte, error) {
		u := o.Backend.Clone()
		u.Path = path.Join("/", o.Backend.Path, route)
		u.RawQuery = ""
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
		if err != nil {
			return 0, nil, err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if o.BackendKey != "" {
			req.Header.Set("Authorization", "Bearer "+o.BackendKey)
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		// Lookups run before the edge is answered, so a server that
		// answers an unknown path with a stream must not hold them up.
		if ct := resp.Header.Get("Content-Type"); ct != "" {
			if mt, _, err := mime.ParseMediaType(ct); err != nil || mt != "application/json" {
				return resp.StatusCode, nil, modelinfo.ErrNotJSON
			}
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, limit))
		return resp.StatusCode, data, err
	}
}

// modelListJSON is the discovery answer the agent serves the edge: the
// shape the edge parses from any server, with the windows and
// capabilities found, each omitted when unknown.
func modelListJSON(models []discovery.Model) ([]byte, error) {
	type architecture struct {
		Input  []string `json:"input_modalities"`
		Output []string `json:"output_modalities"`
	}
	type card struct {
		ID            string        `json:"id"`
		Object        string        `json:"object"`
		ContextLength int           `json:"context_length,omitempty"`
		Parameters    []string      `json:"supported_parameters,omitempty"`
		Architecture  *architecture `json:"architecture,omitempty"`
	}
	data := make([]card, len(models))
	for i, m := range models {
		data[i] = card{ID: m.ID, Object: "model", ContextLength: m.ContextLength}
		if m.Caps.Known {
			data[i].Parameters = m.Caps.Parameters()
			if data[i].Parameters == nil {
				data[i].Parameters = []string{}
			}
			data[i].Architecture = &architecture{Input: m.Caps.InputModalities(), Output: m.Caps.OutputModalities()}
		}
	}
	return json.Marshal(map[string]any{"object": "list", "data": data})
}
