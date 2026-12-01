package httpapi

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"mellomting/internal/auth"
	"mellomting/internal/config"
)

// BenchmarkChatRelay measures local proxy overhead through authenticated ingress
// and an in-memory HTTP backend, including usage inspection on streamed replies.
func BenchmarkChatRelay(b *testing.B) {
	const delta = "data: " + `{"id":"chatcmpl-1","choices":[{"delta":{"content":"token"}}]}` + "\n\n"
	const usage = `{"prompt_tokens":12,"completion_tokens":100,"total_tokens":112}`
	const done = "data: [DONE]\n\n"
	events := strings.Repeat(delta, 100)
	jsonBody := `{"id":"chatcmpl-1","choices":[{"message":{"content":"ok"}}],"usage":` + usage + "}"
	for _, tc := range []struct{ name, media, request, reply, want string }{
		{"buffered", "application/json", `{"model":"model-a","messages":[]}`, jsonBody, jsonBody},
		{"stream100", "text/event-stream", `{"model":"model-a","stream":true,"messages":[]}`, events + "data: " + `{"choices":[],"usage":` + usage + "}\n\n" + done, events + done},
	} {
		b.Run(tc.name, func(b *testing.B) {
			e := buildEnv(b, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.media)
				io.WriteString(w, tc.reply)
			}, func(cfg *config.Config) {
				cfg.Server.MaxInflightRequests = runtime.GOMAXPROCS(0)
				be := cfg.Backends["b1"]
				be.MaxConcurrency = cfg.Server.MaxInflightRequests
				cfg.Backends["b1"] = be
				m := cfg.Models["model-a"]
				m.Policy.MaxOutputTokens = 512
				cfg.Models["model-a"] = m
				cfg.Limits.GlobalRequestsPerSecond, cfg.Limits.GlobalBurst = 1_000_000, 10_000
				cfg.Limits.PreauthRequestsPerSecond, cfg.Limits.PreauthBurst = 1_000_000, 10_000
				cfg.Accounting.Enabled = true
			}, auth.KeyLimits{ConcurrentRequests: runtime.GOMAXPROCS(0)})
			h := e.srv.Handler()
			want := []byte(tc.want)
			// Each client reuses its capture buffer so its growth is outside the steady-state allocation count.
			relay := func(b *testing.B, body *bytes.Buffer) bool {
				body.Reset()
				req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(tc.request))
				req.Header.Set("Authorization", "Bearer "+e.key)
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				w.Body = body
				h.ServeHTTP(w, req)
				if w.Code != http.StatusOK || !bytes.Equal(body.Bytes(), want) {
					b.Errorf("relay returned status %d, body %q", w.Code, w.Body.Bytes()[:min(w.Body.Len(), 160)])
					return false
				}
				return true
			}
			b.Run("serial", func(b *testing.B) {
				b.ReportAllocs()
				var body bytes.Buffer
				for b.Loop() {
					if !relay(b, &body) {
						return
					}
				}
			})
			b.Run("parallel", func(b *testing.B) {
				b.ReportAllocs()
				b.RunParallel(func(pb *testing.PB) {
					var body bytes.Buffer
					for pb.Next() {
						if !relay(b, &body) {
							return
						}
					}
				})
			})
		})
	}
}
