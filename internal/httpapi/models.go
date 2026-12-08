package httpapi

import (
	"encoding/json"
	"net/http"

	"mellomting/internal/auth"
	"mellomting/internal/config"
)

// handleModels synthesizes /v1/models filtered by the key's ACL
// (PLAN §14). It returns stable OpenAI-like model objects and never
// exposes backend URLs, backend names, or implementation detail. A key
// without access sees an empty list: /v1/models is the only discovery
// mechanism (PLAN §31).
func (s *Server) handleModels(w http.ResponseWriter, key *auth.Key) {
	select {
	case s.modelRefresh <- struct{}{}:
	default:
	}
	names := s.router.List() // sorted by the router
	data := make([]map[string]any, 0, len(names))
	for _, name := range names {
		if !key.Allows(name) {
			continue
		}
		info := s.router.Info(name)
		m := map[string]any{
			"id":       name,
			"object":   "model",
			"created":  s.startedUnix,
			"owned_by": "mellomting",
		}
		// What the model's servers report, or policy sets, each field
		// omitted when unknown so the list never asserts a limit or a
		// capability it does not know (MODEL_METADATA_DESIGN §3).
		if info.ContextLength > 0 {
			m["context_length"] = info.ContextLength
		}
		// A configured model's declared type, so a client can leave out
		// embedding models and send decision models to /v1/systemone;
		// an attached model has none.
		if info.Type != "" {
			m["type"] = info.Type
		}
		embedding := info.Type == "embedding" || info.Caps.Embedding
		if info.MaxOutputTokens > 0 && !embedding {
			m["max_output_tokens"] = info.MaxOutputTokens
		}
		if info.Caps.Known {
			m["supported_parameters"] = info.Caps.Parameters()
			m["architecture"] = map[string]any{
				"input_modalities":  info.Caps.InputModalities(),
				"output_modalities": info.Caps.OutputModalities(),
			}
		}
		if s.cfg.Server.ModelsCompat == config.ModelsCompatVLLM {
			// opencode's vLLM discovery keeps only vLLM's cards and
			// reads max_model_len from them; an embedding model keeps
			// "mellomting" so it is not taken for a chat model.
			if !embedding && info.Type != "decision" {
				m["owned_by"] = "vllm"
			}
			if info.ContextLength > 0 {
				m["max_model_len"] = info.ContextLength
			}
		}
		data = append(data, m)
	}
	out := map[string]any{"object": "list", "data": data}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	buf, err := json.Marshal(out)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "api_error", "internal", "internal error")
		return
	}
	_, _ = w.Write(buf)
}
