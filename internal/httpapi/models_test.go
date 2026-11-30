package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"

	"mellomting/internal/auth"
	"mellomting/internal/config"
	"mellomting/internal/discovery"
)

func modelCards(t *testing.T, e *env) map[string]map[string]any {
	t.Helper()
	w := e.do(t, http.MethodGet, "/v1/models", "bearer2", "")
	var list struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]any{}
	for _, c := range list.Data {
		out[c["id"].(string)] = c
	}
	return out
}

// Unknown metadata is omitted; what the servers report and policy sets
// is advertised, policy's window winning; nothing about the backend is.
func TestModelsMetadata(t *testing.T) {
	t.Parallel()
	e := buildEnv(t, func(w http.ResponseWriter, r *http.Request) {}, func(c *config.Config) {
		m := c.Models["model-b"]
		m.Policy = config.ModelPolicy{MaxOutputTokens: 8192}
		c.Models["model-b"] = m
	}, auth.KeyLimits{})
	for _, k := range []string{"context_length", "max_output_tokens", "supported_parameters", "architecture", "max_model_len", "root"} {
		if _, ok := modelCards(t, e)["model-a"][k]; ok {
			t.Fatalf("model-a carries %s with nothing known", k)
		}
	}
	e.srv.router.SetReported("b1", discovery.Model{ID: "Up/Model", ContextLength: 131072,
		Caps: discovery.Capabilities{Known: true, Tools: true, Image: true}})
	b := modelCards(t, e)["model-b"]
	if b["context_length"] != float64(131072) || b["max_output_tokens"] != float64(8192) || b["owned_by"] != "mellomting" {
		t.Fatalf("model-b %v", b)
	}
	if p, _ := json.Marshal(b["supported_parameters"]); string(p) != `["tools"]` {
		t.Fatalf("supported_parameters %s", p)
	}
	if a, _ := json.Marshal(b["architecture"]); string(a) != `{"input_modalities":["text","image"],"output_modalities":["text"]}` {
		t.Fatalf("architecture %s", a)
	}
	if _, ok := b["max_model_len"]; ok {
		t.Fatal("max_model_len without models_compat")
	}

	e2 := buildEnv(t, func(w http.ResponseWriter, r *http.Request) {}, func(c *config.Config) {
		m := c.Models["model-a"]
		m.Policy = config.ModelPolicy{ContextLength: 65536}
		c.Models["model-a"] = m
	}, auth.KeyLimits{})
	e2.srv.router.SetReported("b1", discovery.Model{ID: "Up/Model", ContextLength: 131072})
	if got := modelCards(t, e2)["model-a"]["context_length"]; got != float64(65536) {
		t.Fatalf("policy.context_length did not win: %v", got)
	}
}

// models_compat: vllm claims vLLM for generation models only, adds
// max_model_len, and serves /health; without it /health is not a route.
func TestModelsCompatVLLM(t *testing.T) {
	t.Parallel()
	plain := buildEnv(t, func(w http.ResponseWriter, r *http.Request) {}, nil, auth.KeyLimits{})
	if w := plain.do(t, http.MethodGet, "/health", "bearer2", ""); w.Code != http.StatusNotFound {
		t.Fatalf("/health without compat: %d", w.Code)
	}
	e := buildEnv(t, func(w http.ResponseWriter, r *http.Request) {}, func(c *config.Config) {
		c.Server.ModelsCompat = config.ModelsCompatVLLM
		m := c.Models["model-b"]
		m.Type = "embedding"
		c.Models["model-b"] = m
	}, auth.KeyLimits{})
	e.srv.router.SetReported("b1", discovery.Model{ID: "Up/Model", ContextLength: 4096})
	cards := modelCards(t, e)
	if a := cards["model-a"]; a["owned_by"] != "vllm" || a["max_model_len"] != float64(4096) {
		t.Fatalf("model-a %v", a)
	}
	if b := cards["model-b"]; b["owned_by"] != "mellomting" || b["type"] != "embedding" {
		t.Fatalf("embedding model claimed vLLM: %v", b)
	}
	if w := e.do(t, http.MethodGet, "/health", "", ""); w.Code != http.StatusOK {
		t.Fatalf("/health: %d %s", w.Code, w.Body)
	}
	if w := e.do(t, http.MethodPost, "/health", "bearer2", ""); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /health: %d", w.Code)
	}
}
