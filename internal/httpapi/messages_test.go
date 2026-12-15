package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"mellomting/internal/auth"
	"mellomting/internal/config"
)

func TestMessagesIngress(t *testing.T) {
	const tools = `[{"name":"read","input_schema":{"type":"object"}}]`
	const reply = `{"type":"message","content":[{"type":"tool_use","id":"t","name":"read","input":{}}],"stop_reason":"tool_use","usage":{"input_tokens":4,"output_tokens":3}}`
	var calls atomic.Int32
	e := buildEnv(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "" || r.Header.Get("Proxy-Authorization") != "" || r.Header.Get("Anthropic-Workspace-Id") != "" {
			t.Error("forwarded client credentials or identity")
		}
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if string(body["model"]) != `"Up/Model"` {
			t.Error("model was not rewritten")
		}
		switch r.URL.Path {
		case "/v1/messages":
			if r.URL.RawQuery != "beta=true" || r.Header.Get("Anthropic-Version") != "2023-06-01" || r.Header.Get("Anthropic-Beta") != "tools-test" {
				t.Error("missing Messages protocol parameters")
			}
			if string(body["tools"]) != tools || string(body["max_tokens"]) != "32" || body["stream_options"] != nil {
				t.Error("unexpected tool or limit fields")
			}
			io.WriteString(w, reply)
		case "/v1/messages/count_tokens":
			if r.URL.RawQuery != "" || body["max_tokens"] != nil {
				t.Error("forwarded unrelated query or injected a generation cap")
			}
			io.WriteString(w, `{"input_tokens":7}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}, func(c *config.Config) {
		m := c.Models["model-a"]
		m.Policy.MaxOutputTokens = 32
		c.Models["model-a"] = m
	}, auth.KeyLimits{})
	r := httptest.NewRequest("POST", "/v1/messages?beta=true", strings.NewReader(`{"model":"model-a","messages":[],"tools":`+tools+`}`))
	r.Header.Set("X-Api-Key", e.key)
	r.Header.Set("Proxy-Authorization", "Bearer unused")
	r.Header.Set("Anthropic-Workspace-Id", "unused")
	r.Header.Set("Anthropic-Version", "2023-06-01")
	r.Header.Set("Anthropic-Beta", "tools-test")
	w := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(w, r)
	if w.Code != 200 || w.Body.String() != reply {
		t.Fatalf("reply %d %s", w.Code, w.Body.String())
	}
	count := e.do(t, "POST", "/v1/messages/count_tokens?key=unused", "bearer", `{"model":"model-a"}`)
	if count.Code != 200 || count.Body.String() != `{"input_tokens":7}` {
		t.Fatalf("count %d %s", count.Code, count.Body.String())
	}
	for _, tc := range []struct {
		method, path, key, body string
		status                  int
	}{
		{"POST", "/v1/messages", "", `{"model":"model-a"}`, 401},
		{"POST", "/v1/messages", "bearer", `{"model":"model-b"}`, 404},
		{"POST", "/v1/messages", "bearer", `{"model":"model-a","max_tokens":33}`, 400},
		{"POST", "/v1/messages/count_tokens", "bearer", `{"model":"model-b"}`, 404},
		{"POST", "/v1/messages/count_tokens", "bearer", `{"model":"model-a","stream":true}`, 400},
		{"GET", "/v1/messages", "bearer", "", 405},
		{"POST", "/v1/messages/batches", "bearer", "{}", 404},
	} {
		if got := e.do(t, tc.method, tc.path, tc.key, tc.body); got.Code != tc.status {
			t.Errorf("%s %s got %d want %d", tc.method, tc.path, got.Code, tc.status)
		}
	}
	if calls.Load() != 2 {
		t.Errorf("backend calls = %d", calls.Load())
	}
}
