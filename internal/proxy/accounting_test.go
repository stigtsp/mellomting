package proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mellomting/internal/testsupport"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"mellomting/internal/accounting"
	"mellomting/internal/auth"
	"mellomting/internal/backend"
	"mellomting/internal/config"
	"mellomting/internal/routing"
)

// newAccountingProxy builds a proxy with token accounting enabled: a quota
// tracker and an on-disk JSONL writer.
func newAccountingProxy(t *testing.T, f *fakeVLLM, quota *accounting.Quota, writer *accounting.Writer) *Proxy {
	t.Helper()
	return newAccountingProxyLogging(t, f, quota, writer, testsupport.DiscardLogger())
}

// newAccountingProxyLogging is newAccountingProxy with the proxy's own
// logger supplied, for tests that assert on the request log line.
func newAccountingProxyLogging(t *testing.T, f *fakeVLLM, quota *accounting.Quota, writer *accounting.Writer, log *slog.Logger) *Proxy {
	t.Helper()
	cfg := testConfig(f.server.URL)
	cfg.Accounting.Enabled = true
	cfg.Accounting.EnsureStreamUsage = new(true)
	router, err := routing.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	client, err := backend.New(backend.Options{
		Name: "b1",
		Cfg:  cfg.Backends["b1"], Transport: transportFor(cfg.Backends["b1"].BaseURL),
		Network:          backend.Policy{Mode: "loopback-only"},
		MaxResponseBytes: cfg.Server.MaxResponseBytes,
		Log:              testsupport.DiscardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(cfg, router, map[string]*backend.Client{"b1": client}, log, quota, writer, nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// tmpWriter creates a JSONL accounting writer backed by a temp file and
// returns the writer and its path so tests can read records back.
func tmpWriter(t *testing.T) (*accounting.Writer, string) {
	t.Helper()
	path := t.TempDir() + "/usage.jsonl"
	w, err := accounting.NewWriter(accounting.WriterConfig{
		Path:      path,
		QueueSize: 16,
		FSync:     "every",
		Log:       testsupport.DiscardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w, path
}

func usageOnlyJSON(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = w.Write([]byte(
		`data: {"id":"chatcmpl-1","choices":[{"delta":{"content":"Hi"}}]}` + "\n\n" +
			`data: {"id":"chatcmpl-1","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}` + "\n\n" +
			`data: [DONE]` + "\n\n",
	))
}

// streamWithTrailer serves a content event followed by a usage-only chunk
// whose terminator is exactly trailer: the T-X13 shape where the final
// event lacks a terminating blank line.
func streamWithTrailer(trailer string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		content := `data: {"id":"chatcmpl-1","choices":[{"delta":{"content":"Hi"}}]}` + "\n\n"
		usage := `data: {"id":"chatcmpl-1","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`
		_, _ = w.Write([]byte(content + usage + trailer))
	}
}

func usageJSON(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"id":"x","choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`))
}

func TestResponsesReadsDoNotRepeatUsage(t *testing.T) {
	const response = `{"id":"resp_accounted","usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10}}`
	f := newFakeVLLM(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(response))
	})
	quota := accounting.NewQuota()
	writer, path := tmpWriter(t)
	var logBuf bytes.Buffer
	p := newAccountingProxyLogging(t, f, quota, writer, slog.New(slog.NewJSONHandler(&logBuf, nil)))
	key := testKey()
	for _, req := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/responses", `{"model":"gen-1"}`},
		{http.MethodGet, "/v1/responses/resp_accounted", ""},
		{http.MethodGet, "/v1/responses/resp_accounted", ""},
		{http.MethodPost, "/v1/responses/resp_accounted/cancel", ""},
	} {
		w := run(t, p, req.method, req.path, req.body, key)
		if w.Code != http.StatusOK || w.Body.String() != response {
			t.Fatalf("%s %s: status=%d body=%s", req.method, req.path, w.Code, w.Body.String())
		}
	}
	// The request log agrees with the usage record: only the generating
	// request reports the tokens, retrieval and cancellation none.
	var logged []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(logBuf.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err == nil && m["msg"] == "request" {
			logged = append(logged, m)
		}
	}
	if len(logged) != 4 {
		t.Fatalf("got %d request log lines, want 4:\n%s", len(logged), logBuf.String())
	}
	for i, m := range logged {
		wantTotal, wantStatus := float64(0), "none"
		if i == 0 {
			wantTotal, wantStatus = 10, "exact"
		}
		if m["tokens_total"] != wantTotal || m["usage_status"] != wantStatus {
			t.Fatalf("request log %d: tokens_total=%v usage_status=%v, want %v %v", i, m["tokens_total"], m["usage_status"], wantTotal, wantStatus)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) != 4 {
		t.Fatalf("got %d accounting records, want 4", len(lines))
	}
	for i, line := range lines {
		var rec accounting.Record
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatal(err)
		}
		want := int64(0)
		if i == 0 {
			want = 10
		}
		if rec.TotalTokens != want || rec.ChargedTokens != want {
			t.Fatalf("record %d: total=%d counted toward quota=%d, want %d", i, rec.TotalTokens, rec.ChargedTokens, want)
		}
	}
	replayed := accounting.NewQuota()
	if err := replayed.Replay(path, 1<<20); err != nil {
		t.Fatal(err)
	}
	for _, q := range []*accounting.Quota{quota, replayed} {
		if ok, _ := q.Admit(key.ID, accounting.WindowLimit{TokensPerDay: 10}, 0, time.Now()); !ok {
			t.Fatal("retrieval/cancel usage was counted toward quota again")
		}
		if ok, _ := q.Admit(key.ID, accounting.WindowLimit{TokensPerDay: 9}, 0, time.Now()); ok {
			t.Fatal("original generation usage was not counted toward quota")
		}
	}
}

func TestOutputCapRejectsExcess(t *testing.T) {
	f := newFakeVLLM(t, okJSON)
	cfg := testConfig(f.server.URL)
	cfg.Models["gen-1"] = config.Model{
		Type:     "generation",
		Strategy: "single",
		Policy:   config.ModelPolicy{MaxOutputTokens: 100},
		Backends: []config.BackendRef{{Name: "b1"}},
	}
	router, _ := routing.New(cfg, nil)
	client, _ := backend.New(backend.Options{
		Name: "b1", Cfg: cfg.Backends["b1"], Transport: transportFor(cfg.Backends["b1"].BaseURL), Network: backend.Policy{Mode: "loopback-only"},
		MaxResponseBytes: cfg.Server.MaxResponseBytes, Log: testsupport.DiscardLogger(),
	})
	p, _ := New(cfg, router, map[string]*backend.Client{"b1": client}, testsupport.DiscardLogger(), nil, nil, nil)

	w := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","max_completion_tokens":200}`, testKey())
	if w.Code != 400 {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	if !strings.Contains(w.Body.String(), "output_limit_exceeded") {
		t.Fatalf("body = %s", w.Body.String())
	}
	if len(f.lastBody) != 0 {
		t.Fatalf("backend must not be reached on cap rejection, got %s", f.lastBody)
	}
}

func TestOutputCapInjectWhenAbsent(t *testing.T) {
	f := newFakeVLLM(t, okJSON)
	cfg := testConfig(f.server.URL)
	cfg.Models["gen-1"] = config.Model{
		Type: "generation", Strategy: "single",
		Policy:   config.ModelPolicy{MaxOutputTokens: 64},
		Backends: []config.BackendRef{{Name: "b1"}},
	}
	router, _ := routing.New(cfg, nil)
	client, _ := backend.New(backend.Options{
		Name: "b1", Cfg: cfg.Backends["b1"], Transport: transportFor(cfg.Backends["b1"].BaseURL), Network: backend.Policy{Mode: "loopback-only"},
		MaxResponseBytes: cfg.Server.MaxResponseBytes, Log: testsupport.DiscardLogger(),
	})
	p, _ := New(cfg, router, map[string]*backend.Client{"b1": client}, testsupport.DiscardLogger(), nil, nil, nil)

	w := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","messages":[{"role":"user","content":"hi"}]}`, testKey())
	if w.Code != 200 {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	var body struct {
		MaxCompletionTokens int64 `json:"max_completion_tokens"`
	}
	if err := json.Unmarshal(f.lastBody, &body); err != nil {
		t.Fatalf("backend body: %v", err)
	}
	if body.MaxCompletionTokens != 64 {
		t.Fatalf("injected cap = %d, want 64", body.MaxCompletionTokens)
	}
}

func TestStreamUsageInjectedAndSwallowed(t *testing.T) {
	f := newFakeVLLM(t, usageOnlyJSON)
	quota := accounting.NewQuota()
	writer, path := tmpWriter(t)
	p := newAccountingProxy(t, f, quota, writer)

	w := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","stream":true,"messages":[{"role":"user","content":"hi"}]}`, testKey())
	if w.Code != 200 {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	// The synthetic usage-only chunk must NOT reach the client.
	got := w.Body.String()
	if strings.Contains(got, `"total_tokens":15`) {
		t.Fatalf("usage-only chunk leaked to client: %s", got)
	}
	if !strings.Contains(got, "Hi") || !strings.Contains(got, "[DONE]") {
		t.Fatalf("stream content missing: %s", got)
	}
	// The backend must have received stream_options.include_usage=true.
	var body struct {
		StreamOptions struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if err := json.Unmarshal(f.lastBody, &body); err != nil {
		t.Fatalf("backend body: %v", err)
	}
	if !body.StreamOptions.IncludeUsage {
		t.Fatalf("include_usage not injected: %s", f.lastBody)
	}
	// The quota must have been settled with the exact captured usage.
	lim := accounting.WindowLimit{TokensPerHour: 10, TokensPerDay: 100}
	if ok, _ := quota.Admit("K1", lim, 0, time.Now()); ok {
		t.Fatal("expected reject: 15 tokens settled exceeds hour limit 10")
	}
	// A record must have been written with exact usage. Close drains and
	// syncs the async writer so the record is guaranteed on disk.
	_ = writer.Close()
	recs := readRecords(t, path)
	if len(recs) != 1 {
		t.Fatalf("records = %d, want 1", len(recs))
	}
	if recs[0].TotalTokens != 15 || recs[0].UsageStatus != accounting.UsageExact {
		t.Fatalf("record = %+v", recs[0])
	}
}

// FIX-04/N10: with accounting.enabled: false but a token quota on the
// key, streams must settle real usage, not the whole output cap:
// include_usage is injected even when the JSONL is disabled and the
// quota is charged the exact captured usage.
func TestAccountingOffWithQuotaSettlesExactStreamUsage(t *testing.T) {
	f := newFakeVLLM(t, usageOnlyJSON)
	quota := accounting.NewQuota()
	cfg := testConfig(f.server.URL)
	cfg.Accounting.Enabled = false
	cfg.Accounting.EnsureStreamUsage = new(true)
	// A large cap mirrors the review scenario: tiny streams must not
	// exhaust a large hourly budget by charging the whole cap each.
	cfg.Models["gen-1"] = config.Model{
		Type: "generation", Strategy: "single",
		Policy:   config.ModelPolicy{MaxOutputTokens: 100000},
		Backends: []config.BackendRef{{Name: "b1"}},
	}
	router, err := routing.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	client, err := backend.New(backend.Options{
		Name: "b1", Cfg: cfg.Backends["b1"], Transport: transportFor(cfg.Backends["b1"].BaseURL), Network: backend.Policy{Mode: "loopback-only"},
		MaxResponseBytes: cfg.Server.MaxResponseBytes, Log: testsupport.DiscardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(cfg, router, map[string]*backend.Client{"b1": client}, testsupport.DiscardLogger(), quota, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Accounting is off, but this key carries a budget.
	key := testKey()
	key.Limits.TokensPerHour = 100000
	w := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","stream":true,"messages":[{"role":"user","content":"hi"}]}`, key)
	if w.Code != 200 {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	// include_usage must be injected even though accounting is disabled.
	var body struct {
		StreamOptions struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if err := json.Unmarshal(f.lastBody, &body); err != nil {
		t.Fatalf("backend body: %v", err)
	}
	if !body.StreamOptions.IncludeUsage {
		t.Fatalf("include_usage not injected with accounting disabled but quota active: %s", f.lastBody)
	}
	// The quota must be charged the exact 15 captured tokens, not the
	// 100000 output cap: a 15-token window still admits, a 14-token one
	// does not.
	now := time.Now()
	if ok, _ := quota.Admit("K1", accounting.WindowLimit{TokensPerHour: 15, TokensPerDay: 100}, 0, now); !ok {
		t.Fatal("expected admit: exactly 15 tokens settled, not the 100000 output cap")
	}
	if ok, _ := quota.Admit("K1", accounting.WindowLimit{TokensPerHour: 14, TokensPerDay: 100}, 0, now); ok {
		t.Fatal("expected reject: 15 tokens settled already")
	}
}

// FIX-04 (eval): with accounting disabled but a per-key token quota in
// effect and ensure_stream_usage left unset (nil), injection must still
// happen — a quota-only deployment must not burn the whole output cap on
// every stream just because the field was omitted.
func TestQuotaOnlyDefaultsEnsureStreamUsage(t *testing.T) {
	f := newFakeVLLM(t, usageOnlyJSON)
	quota := accounting.NewQuota()
	cfg := testConfig(f.server.URL)
	cfg.Accounting.Enabled = false
	cfg.Models["gen-1"] = config.Model{
		Type: "generation", Strategy: "single",
		Policy:   config.ModelPolicy{MaxOutputTokens: 100000},
		Backends: []config.BackendRef{{Name: "b1"}},
	}
	router, err := routing.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	client, err := backend.New(backend.Options{
		Name: "b1", Cfg: cfg.Backends["b1"], Transport: transportFor(cfg.Backends["b1"].BaseURL), Network: backend.Policy{Mode: "loopback-only"},
		MaxResponseBytes: cfg.Server.MaxResponseBytes, Log: testsupport.DiscardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(cfg, router, map[string]*backend.Client{"b1": client}, testsupport.DiscardLogger(), quota, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	key := testKey()
	key.Limits.TokensPerHour = 100000
	w := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","stream":true,"messages":[{"role":"user","content":"hi"}]}`, key)
	if w.Code != 200 {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	var body struct {
		StreamOptions struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if err := json.Unmarshal(f.lastBody, &body); err != nil {
		t.Fatalf("backend body: %v", err)
	}
	if !body.StreamOptions.IncludeUsage {
		t.Fatalf("include_usage not injected with quota-only and ensure_stream_usage omitted: %s", f.lastBody)
	}
}

// TestProxyQuota429RetryAfter is the T-Q12 check on the token-quota 429:
// it must carry a Retry-After just like the httpapi rate-limit 429s.
func TestProxyQuota429RetryAfter(t *testing.T) {
	f := newFakeVLLM(t, okJSON)
	quota := accounting.NewQuota()
	writer, _ := tmpWriter(t)
	p := newAccountingProxy(t, f, quota, writer)

	key := &auth.Key{
		ID: "K1", Name: "t", Enabled: true, Models: []string{"gen-1"},
		Limits: auth.KeyLimits{TokensPerHour: 10, TokensPerDay: 100},
	}
	quota.Settle("K1", 11, time.Now())

	w := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","messages":[{"role":"user","content":"hi"}]}`, key)
	if w.Code != 429 {
		t.Fatalf("status = %d (want 429)", w.Code)
	}
	if !strings.Contains(w.Body.String(), "token_quota_exceeded") {
		t.Fatalf("body = %s", w.Body.String())
	}
	if ra := w.Header().Get("Retry-After"); ra == "" {
		t.Fatal("quota 429 Retry-After header missing")
	}
}

func TestClientRequestedUsageNotSwallowed(t *testing.T) {
	f := newFakeVLLM(t, usageOnlyJSON)
	quota := accounting.NewQuota()
	writer, _ := tmpWriter(t)
	p := newAccountingProxy(t, f, quota, writer)

	// The client explicitly asked for usage, so the chunk must be relayed.
	w := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`, testKey())
	if w.Code != 200 {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if !strings.Contains(w.Body.String(), `"total_tokens":15`) {
		t.Fatalf("client-requested usage chunk should be relayed: %s", w.Body.String())
	}
}

// FIX-08: an empty-choices frame carrying "usage": null plus provider
// metadata is not a usage-only chunk and must be re-emitted verbatim
// (PLAN §24) even when the proxy injected include_usage; only a real
// injected usage object (no choices) is swallowed.
func TestUsageNullFrameReEmitted(t *testing.T) {
	f := newFakeVLLM(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			`data: {"id":"c","choices":[{"delta":{"content":"Hi"}}]}` + "\n\n" +
				`data: {"id":"c","choices":[],"usage":null,"metadata":{"provider":"upstream"}}` + "\n\n" +
				`data: {"id":"c","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}` + "\n\n" +
				`data: [DONE]` + "\n\n",
		))
	})
	quota := accounting.NewQuota()
	writer, _ := tmpWriter(t)
	p := newAccountingProxy(t, f, quota, writer)

	w := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","stream":true,"messages":[{"role":"user","content":"hi"}]}`, testKey())
	if w.Code != 200 {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	got := w.Body.String()
	if !strings.Contains(got, `"usage":null`) || !strings.Contains(got, `"provider":"upstream"`) {
		t.Fatalf("usage:null frame must be re-emitted verbatim:\n%s", got)
	}
	if strings.Contains(got, `"total_tokens":15`) {
		t.Fatalf("injected usage chunk must be swallowed:\n%s", got)
	}
	if !strings.Contains(got, "Hi") || !strings.Contains(got, "[DONE]") {
		t.Fatalf("stream content missing:\n%s", got)
	}
}

// FIX-09/T-A2: injectedUsage must be true whenever the proxy wrote
// include_usage, so the pump swallows exactly the chunk it caused. An
// explicit include_usage:true is honoured and is not an injection, so a
// usage chunk the client asked for is never swallowed. include_usage:false
// is overridden instead of forwarded: suppressing the usage report would
// let the client pick the unknown-usage reservation over its real usage.
func TestInjectedUsageOnlyWhenAbsent(t *testing.T) {
	prep := func(body string) (string, bool) {
		o := operation{endpoint: "chat.completions", capField: "max_completion_tokens"}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(body), &fields); err != nil {
			t.Fatalf("decode: %v", err)
		}
		_, inj, err := prepareOutbound(fields, o, 100000, true, true, 0)
		if err != nil {
			t.Fatalf("prepareOutbound: %v", err)
		}
		out, err := encodeOutbound(fields, "m")
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		return string(out), inj
	}
	if _, inj := prep(`{"model":"m","stream":true,"messages":[]}`); !inj {
		t.Fatal("omit stream_options: injectedUsage should be true")
	}
	out, inj := prep(`{"model":"m","stream":true,"stream_options":{"include_usage":false},"messages":[]}`)
	if !inj {
		t.Fatal("explicit include_usage:false: injectedUsage should be true (the proxy overrides it)")
	}
	if !strings.Contains(out, `"include_usage":true`) {
		t.Fatalf("include_usage:false must be overridden upstream, got: %s", out)
	}
	if out, inj := prep(`{"model":"m","stream":true,"stream_options":{"include_usage":true},"messages":[]}`); inj {
		t.Fatalf("explicit include_usage:true: injectedUsage should be false, got: %s", out)
	}

	f := newFakeVLLM(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			`data: {"id":"c","choices":[{"delta":{"content":"Hi"}}]}` + "\n\n" +
				`data: {"id":"c","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}` + "\n\n" +
				`data: [DONE]` + "\n\n",
		))
	})
	quota := accounting.NewQuota()
	writer, _ := tmpWriter(t)
	p := newAccountingProxy(t, f, quota, writer)

	w := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","stream":true,"stream_options":{"include_usage":false},"messages":[{"role":"user","content":"hi"}]}`, testKey())
	if w.Code != 200 {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	var upstream struct {
		StreamOptions struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if err := json.Unmarshal(f.lastBody, &upstream); err != nil {
		t.Fatalf("backend body: %v", err)
	}
	if !upstream.StreamOptions.IncludeUsage {
		t.Fatalf("include_usage:false must be overridden upstream: %s", f.lastBody)
	}
	got := w.Body.String()
	if strings.Contains(got, `"total_tokens":15`) {
		t.Fatalf("the overridden usage chunk must be swallowed, leaving the client's stream unchanged:\n%s", got)
	}
	if !strings.Contains(got, "Hi") || !strings.Contains(got, "[DONE]") {
		t.Fatalf("stream content missing:\n%s", got)
	}
	// The point of the override: the request settles its real usage
	// rather than the unknown-usage reservation. Exactly 15 settled.
	if ok, _ := quota.Admit("K1", accounting.WindowLimit{TokensPerHour: 15, TokensPerDay: 100}, 0, time.Now()); !ok {
		t.Fatal("more than 15 tokens settled")
	}
	if ok, _ := quota.Admit("K1", accounting.WindowLimit{TokensPerHour: 14, TokensPerDay: 100}, 0, time.Now()); ok {
		t.Fatal("real usage was not settled; the client suppressed the usage report")
	}
}

// TestStreamFinalEventNoBlankLineDelivered is the T-X13 regression test:
// a stream whose final event lacks a terminating blank line (trailer="",
// "\n" or "\r") must still deliver the final content event to the client
// and settle accounting with the exact usage from the final usage-only
// chunk, not the fallback reservation.
func TestStreamFinalEventNoBlankLineDelivered(t *testing.T) {
	for _, trailer := range []string{"", "\n", "\r"} {
		t.Run(fmt.Sprintf("trailer=%q", trailer), func(t *testing.T) {
			f := newFakeVLLM(t, streamWithTrailer(trailer))
			quota := accounting.NewQuota()
			writer, path := tmpWriter(t)
			p := newAccountingProxy(t, f, quota, writer)

			w := run(t, p, http.MethodPost, "/v1/chat/completions",
				`{"model":"gen-1","stream":true,"messages":[{"role":"user","content":"hi"}]}`, testKey())
			if w.Code != 200 {
				t.Fatalf("status = %d, want 200", w.Code)
			}
			// The final content event must reach the client.
			if !strings.Contains(w.Body.String(), "Hi") {
				t.Fatalf("final content event missing: %s", w.Body.String())
			}
			// The usage-only chunk was injected on the client's behalf, so
			// it must not be relayed, but its usage must settle exactly.
			if strings.Contains(w.Body.String(), `"total_tokens":10`) {
				t.Fatalf("usage-only chunk leaked to client: %s", w.Body.String())
			}
			lim := accounting.WindowLimit{TokensPerHour: 9, TokensPerDay: 100}
			if ok, _ := quota.Admit("K1", lim, 0, time.Now()); ok {
				t.Fatal("expected reject: 10 settled tokens exceed hour limit 9 (usage lost)")
			}
			_ = writer.Close()
			recs := readRecords(t, path)
			if len(recs) != 1 || recs[0].TotalTokens != 10 || recs[0].UsageStatus != accounting.UsageExact {
				t.Fatalf("records = %+v", recs)
			}
		})
	}
}

func TestQuotaAdmissionReject(t *testing.T) {
	f := newFakeVLLM(t, usageJSON)
	quota := accounting.NewQuota()
	// Pre-settle the key to exceed its hourly limit.
	quota.Settle("K1", 120, time.Now())
	writer, _ := tmpWriter(t)
	p := newAccountingProxy(t, f, quota, writer)

	key := testKey()
	key.Limits.TokensPerHour = 100
	w := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","messages":[{"role":"user","content":"hi"}]}`, key)
	if w.Code != 429 {
		t.Fatalf("status = %d, want 429: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "token_quota_exceeded") {
		t.Fatalf("body = %s", w.Body.String())
	}
	if len(f.lastBody) != 0 {
		t.Fatalf("backend must not be reached on quota rejection")
	}
}

// FIX-26: a rejected request that never reaches the success/terminal
// accounting path still emits a minimal zero-usage record, so rejection
// patterns are queryable in usage.jsonl. ChargedTokens stays 0.
func TestRejectedRequestRecordedInAccounting(t *testing.T) {
	f := newFakeVLLM(t, usageJSON)
	quota := accounting.NewQuota()
	writer, path := tmpWriter(t)
	p := newAccountingProxy(t, f, quota, writer)

	w := run(t, p, http.MethodPost, "/v1/chat/completions", `{}`, testKey())
	if w.Code != 400 || !strings.Contains(w.Body.String(), "missing_model") {
		t.Fatalf("status = %d body = %s (want 400 missing_model)", w.Code, w.Body.String())
	}
	if len(f.lastBody) != 0 {
		t.Fatalf("backend must not be reached on missing-model rejection")
	}
	_ = writer.Close()
	recs := readRecords(t, path)
	if len(recs) != 1 {
		t.Fatalf("records = %d, want 1 (the rejected request)", len(recs))
	}
	if recs[0].Status != 400 || recs[0].ChargedTokens != 0 ||
		recs[0].UsageStatus != accounting.UsageNone || recs[0].KeyID != "K1" {
		t.Fatalf("record = %+v", recs[0])
	}
}

func TestRejectedRequestBoundedModelRecord(t *testing.T) {
	f := newFakeVLLM(t, usageJSON)
	quota := accounting.NewQuota()
	writer, path := tmpWriter(t)
	p := newAccountingProxy(t, f, quota, writer)

	// R2 (FIX-26 eval): the client's model string is routed into
	// usage.jsonl untruncated; a 4 MiB model name once wrote a
	// 4,194,612-byte record that the 1 MiB read bound then skipped as
	// unreadable waste. The record model must be bounded so a hostile
	// client cannot journal unbounded data (T-L3) or displace real
	// records from the replay window.
	huge := strings.Repeat("m", 1<<16)
	w := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"`+huge+`","messages":[{"role":"user","content":"hi"}]}`, testKey())
	if w.Code != 404 {
		t.Fatalf("status = %d, want 404 (unknown model)", w.Code)
	}
	_ = writer.Close()
	recs := readRecords(t, path)
	if len(recs) != 1 {
		t.Fatalf("records = %d, want 1 (the rejected request)", len(recs))
	}
	// No route knows it, so the client's string is not recorded at all
	// (SECURITY_REVIEW_2026-12-01 S9).
	if recs[0].Model != "" {
		t.Fatalf("record model = %q (len %d), want none for an unknown model", recs[0].Model[:min(len(recs[0].Model), 40)], len(recs[0].Model))
	}
}

// S9: a refused request for a known model still names it.
func TestRejectedRequestKnownModelRecorded(t *testing.T) {
	f := newFakeVLLM(t, usageJSON)
	writer, path := tmpWriter(t)
	p := newAccountingProxy(t, f, accounting.NewQuota(), writer)
	w := run(t, p, http.MethodPost, "/v1/embeddings", `{"model":"gen-1","input":"x"}`, testKey())
	if w.Code != 400 {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	_ = writer.Close()
	if recs := readRecords(t, path); len(recs) != 1 || recs[0].Model != "gen-1" {
		t.Fatalf("records = %+v, want one naming gen-1", recs)
	}
}

func TestNonStreamAccountingExact(t *testing.T) {
	f := newFakeVLLM(t, usageJSON)
	quota := accounting.NewQuota()
	writer, path := tmpWriter(t)
	p := newAccountingProxy(t, f, quota, writer)

	w := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","messages":[{"role":"user","content":"hi"}]}`, testKey())
	if w.Code != 200 {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	lim := accounting.WindowLimit{TokensPerHour: 5, TokensPerDay: 100}
	if ok, _ := quota.Admit("K1", lim, 0, time.Now()); ok {
		t.Fatal("expected reject: 10 tokens settled exceeds hour limit 5")
	}
	_ = writer.Close()
	recs := readRecords(t, path)
	if len(recs) != 1 || recs[0].TotalTokens != 10 || recs[0].UsageStatus != accounting.UsageExact {
		t.Fatalf("records = %+v", recs)
	}
}

func TestStreamUnknownUsageChargesConfiguredReservation(t *testing.T) {
	// A stream that ends without any usage chunk: quota is charged the
	// configured reservation (PLAN §39). The client's own max_completion_tokens
	// must NOT shrink the charge — here the client asks for 1 token but the
	// model cap (50) is reserved.
	f := newFakeVLLM(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"id":"c","choices":[{"delta":{"content":"x"}}]}` + "\n\n" + `data: [DONE]` + "\n\n"))
	})
	quota := accounting.NewQuota()
	writer, path := tmpWriter(t)
	cfg := testConfig(f.server.URL)
	cfg.Models["gen-1"] = config.Model{
		Type: "generation", Strategy: "single",
		Policy:   config.ModelPolicy{MaxOutputTokens: 50},
		Backends: []config.BackendRef{{Name: "b1"}},
	}
	router, _ := routing.New(cfg, nil)
	client, _ := backend.New(backend.Options{
		Name: "b1", Cfg: cfg.Backends["b1"], Transport: transportFor(cfg.Backends["b1"].BaseURL), Network: backend.Policy{Mode: "loopback-only"},
		MaxResponseBytes: cfg.Server.MaxResponseBytes, Log: testsupport.DiscardLogger(),
	})
	p, _ := New(cfg, router, map[string]*backend.Client{"b1": client}, testsupport.DiscardLogger(), quota, writer, nil)

	w := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","stream":true,"max_completion_tokens":1,"messages":[{"role":"user","content":"hi"}]}`, testKey())
	if w.Code != 200 {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	// The configured cap (50) is reserved, not the client's 1.
	lim := accounting.WindowLimit{TokensPerHour: 40, TokensPerDay: 100}
	if ok, _ := quota.Admit("K1", lim, 0, time.Now()); ok {
		t.Fatal("expected reject: 50 reservation charged exceeds hour limit 40")
	}
	_ = writer.Close()
	recs := readRecords(t, path)
	if len(recs) != 1 {
		t.Fatalf("records = %d, want 1", len(recs))
	}
	if recs[0].UsageStatus != accounting.UsageUnknown {
		t.Fatalf("usage_status = %s, want unknown", recs[0].UsageStatus)
	}
	if recs[0].ChargedTokens != 50 || recs[0].TotalTokens != 0 {
		t.Fatalf("record = %+v: want charged_tokens 50, total_tokens 0", recs[0])
	}
}

func TestStreamUnknownUsageChargesExplicitReservation(t *testing.T) {
	// accounting.unknown_usage_reservation overrides the model cap and
	// covers input and output conservatively. The charge must equal the
	// configured value, not the client's max_completion_tokens.
	f := newFakeVLLM(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"id":"c","choices":[{"delta":{"content":"x"}}]}` + "\n\n" + `data: [DONE]` + "\n\n"))
	})
	quota := accounting.NewQuota()
	writer, path := tmpWriter(t)
	cfg := testConfig(f.server.URL)
	cfg.Accounting.UnknownUsageReservation = 40
	cfg.Models["gen-1"] = config.Model{
		Type: "generation", Strategy: "single",
		Policy:   config.ModelPolicy{MaxOutputTokens: 50},
		Backends: []config.BackendRef{{Name: "b1"}},
	}
	router, _ := routing.New(cfg, nil)
	client, _ := backend.New(backend.Options{
		Name: "b1", Cfg: cfg.Backends["b1"], Transport: transportFor(cfg.Backends["b1"].BaseURL), Network: backend.Policy{Mode: "loopback-only"},
		MaxResponseBytes: cfg.Server.MaxResponseBytes, Log: testsupport.DiscardLogger(),
	})
	p, _ := New(cfg, router, map[string]*backend.Client{"b1": client}, testsupport.DiscardLogger(), quota, writer, nil)

	w := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","stream":true,"max_completion_tokens":1,"messages":[{"role":"user","content":"hi"}]}`, testKey())
	if w.Code != 200 {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	// The configured reservation (40) is charged, not the cap (50) or the
	// client's 1.
	lim := accounting.WindowLimit{TokensPerHour: 39, TokensPerDay: 100}
	if ok, _ := quota.Admit("K1", lim, 0, time.Now()); ok {
		t.Fatal("expected reject: 40 reservation charged exceeds hour limit 39")
	}
	_ = writer.Close()
	recs := readRecords(t, path)
	if len(recs) != 1 {
		t.Fatalf("records = %d, want 1", len(recs))
	}
	if recs[0].ChargedTokens != 40 || recs[0].TotalTokens != 0 {
		t.Fatalf("record = %+v: want charged_tokens 40, total_tokens 0", recs[0])
	}
}

// readRecords parses the JSONL file at path into ordered records. It is
// used after an FSync "every" writer has flushed, so all enqueued records
// are present on disk.
func readRecords(t *testing.T, path string) []accounting.Record {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	var recs []accounting.Record
	for sc.Scan() {
		line := sc.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		r, err := readRecord(line)
		if err != nil {
			t.Fatalf("bad record line: %v: %s", err, line)
		}
		recs = append(recs, r)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return recs
}

// readRecord parses one JSONL accounting line (previously
// accounting.UnmarshalRecord, removed as dead in production).
func readRecord(line []byte) (accounting.Record, error) {
	var r accounting.Record
	if err := json.Unmarshal(line, &r); err != nil {
		return accounting.Record{}, err
	}
	if r.UsageStatus == "" {
		r.UsageStatus = accounting.UsageUnknown
	}
	return r, nil
}

// T-M1: the generative output cap must not be bypassable. Negative,
// malformed (float/exponent/overflow), and over-cap limits are rejected
// fail-closed on both endpoints, an over-cap value in the alternate field
// is caught even when the primary field is present, and an explicit 0 is
// forwarded unchanged rather than silently raised to the cap.
func TestOutputCapCannotBeBypassed(t *testing.T) {
	const cap = 100
	for _, endpoint := range []string{"/v1/chat/completions", "/v1/completions"} {
		f := newFakeVLLM(t, okJSON)
		cfg := testConfig(f.server.URL)
		cfg.Models["gen-1"] = config.Model{
			Type: "generation", Strategy: "single",
			Policy:   config.ModelPolicy{MaxOutputTokens: cap},
			Backends: []config.BackendRef{{Name: "b1"}},
		}
		router, err := routing.New(cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		client, err := backend.New(backend.Options{
			Name: "b1", Cfg: cfg.Backends["b1"], Transport: transportFor(cfg.Backends["b1"].BaseURL), Network: backend.Policy{Mode: "loopback-only"},
			MaxResponseBytes: cfg.Server.MaxResponseBytes, Log: testsupport.DiscardLogger(),
		})
		if err != nil {
			t.Fatal(err)
		}
		p, err := New(cfg, router, map[string]*backend.Client{"b1": client}, testsupport.DiscardLogger(), nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}

		t.Run(endpoint, func(t *testing.T) {
			cases := []struct {
				name string
				body string
				want int
			}{
				{"negative", `{"model":"gen-1","max_tokens":-5}`, 400},
				{"exponent", `{"model":"gen-1","max_tokens":1e9}`, 400},
				{"float", `{"model":"gen-1","max_tokens":1000000.0}`, 400},
				{"over-cap", `{"model":"gen-1","max_tokens":5000}`, 400},
				{"over-cap-alt-with-primary", `{"model":"gen-1","max_completion_tokens":10,"max_tokens":5000}`, 400},
				{"zero-not-raised", `{"model":"gen-1","max_tokens":0}`, 200},
				{"in-cap-forwarded", `{"model":"gen-1","max_tokens":50}`, 200},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					f.mu.Lock()
					f.lastBody = nil
					f.mu.Unlock()
					w := run(t, p, http.MethodPost, endpoint, tc.body, testKey())
					if w.Code != tc.want {
						t.Fatalf("status = %d, want %d (body %s)", w.Code, tc.want, w.Body.String())
					}
					if tc.want == 400 {
						if len(f.lastBody) != 0 {
							t.Fatalf("backend must not be reached on rejection, got %s", f.lastBody)
						}
						return
					}
					var body map[string]json.RawMessage
					if err := json.Unmarshal(f.lastBody, &body); err != nil {
						t.Fatalf("backend body: %v", err)
					}
					assertFieldAtOrBelow(t, body, "max_tokens", cap)
					assertFieldAtOrBelow(t, body, "max_completion_tokens", cap)
				})
			}
		})
	}
}

// assertFieldAtOrBelow fails if body[name] is present and exceeds cap.
func assertFieldAtOrBelow(t *testing.T, body map[string]json.RawMessage, name string, cap int) {
	t.Helper()
	raw, ok := body[name]
	if !ok {
		return
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		t.Fatalf("%s present but not a number: %s", name, raw)
	}
	v, err := n.Int64()
	if err != nil {
		t.Fatalf("%s not an integer: %s", name, raw)
	}
	if v > int64(cap) {
		t.Fatalf("%s = %d exceeds cap %d", name, v, cap)
	}
}

// The retry counter must reach both the request log and the usage record
// on failure paths, not just on success. A single backend that always
// answers 503 is retried in place (503 is retryable and no sibling
// replica is eligible), so the terminal upstream-status path must report
// retry_count 1 rather than 0.
func TestFailedRequestRecordsRetryCount(t *testing.T) {
	f := newFakeVLLM(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(503)
		_, _ = w.Write([]byte(`{"error":"overloaded"}`))
	})
	cfg := testConfig(f.server.URL)
	cfg.Accounting.Enabled = true
	cfg.Retry = config.Retry{
		MaxAttempts:    2,
		InitialBackoff: config.Duration(time.Millisecond),
		MaxBackoff:     config.Duration(2 * time.Millisecond),
		Jitter:         new(false),
	}
	router, err := routing.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	client, err := backend.New(backend.Options{
		Name: "b1", Cfg: cfg.Backends["b1"], Transport: transportFor(cfg.Backends["b1"].BaseURL), Network: backend.Policy{Mode: "loopback-only"},
		MaxResponseBytes: cfg.Server.MaxResponseBytes, Log: testsupport.DiscardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	writer, path := tmpWriter(t)
	p, err := New(cfg, router, map[string]*backend.Client{"b1": client},
		testsupport.DiscardLogger(), accounting.NewQuota(), writer, nil)
	if err != nil {
		t.Fatal(err)
	}

	w := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","messages":[{"role":"user","content":"hi"}]}`, testKey())
	if w.Code != 502 {
		t.Fatalf("status = %d, want 503", w.Code)
	}
	_ = writer.Close()
	recs := readRecords(t, path)
	if len(recs) != 1 {
		t.Fatalf("records = %d, want 1", len(recs))
	}
	if recs[0].Retries != 1 {
		t.Fatalf("record retries = %d, want 1 (the in-place retry was not counted)", recs[0].Retries)
	}
}

// Constraint: exactly one accounting record, and at most one quota
// settle, per request — on every exit path. The outcome now lives in one
// value accounted once in dispatch's defer, so this holds by
// construction rather than by each of the exit paths remembering to set
// a flag.
func TestExactlyOneRecordPerRequest(t *testing.T) {
	for _, tc := range []struct {
		name       string
		handler    http.HandlerFunc
		body       string
		wantStatus int
	}{
		{"success", usageJSON, `{"model":"gen-1","messages":[]}`, 200},
		{"validation reject", usageJSON, `{"messages":[]}`, 400},
		{"model not allowed", usageJSON, `{"model":"nope","messages":[]}`, 404},
		{"upstream failure", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(500)
		}, `{"model":"gen-1","messages":[]}`, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeVLLM(t, tc.handler)
			quota := accounting.NewQuota()
			writer, path := tmpWriter(t)
			p := newAccountingProxy(t, f, quota, writer)

			w := run(t, p, http.MethodPost, "/v1/chat/completions", tc.body, testKey())
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.wantStatus, w.Body.String())
			}
			_ = writer.Close()
			recs := readRecords(t, path)
			if len(recs) != 1 {
				t.Fatalf("records = %d, want exactly 1", len(recs))
			}
			// Only a 2xx may charge the quota; every rejection settles
			// nothing.
			if tc.wantStatus/100 != 2 && recs[0].ChargedTokens != 0 {
				t.Fatalf("rejection charged %d tokens, want 0", recs[0].ChargedTokens)
			}
		})
	}
}

// PLAN §38: when the proxy injected include_usage on the client's
// behalf, the synthetic final usage-only chunk is swallowed so the
// client's stream is unchanged. That must not depend on the usage object
// carrying tokens the parser recognises — a backend reporting zero, or
// fields we do not read, still produced a chunk the client never asked
// for.
func TestUsageOnlyChunkSwallowedRegardlessOfParsedTokens(t *testing.T) {
	for _, usage := range []string{`{}`, `{"total_tokens":0}`, `{"unrelated":1}`} {
		t.Run(usage, func(t *testing.T) {
			f := newFakeVLLM(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(
					`data: {"id":"c","choices":[{"delta":{"content":"Hi"}}]}` + "\n\n" +
						`data: {"id":"c","choices":[],"usage":` + usage + `}` + "\n\n" +
						`data: [DONE]` + "\n\n",
				))
			})
			quota := accounting.NewQuota()
			writer, _ := tmpWriter(t)
			p := newAccountingProxy(t, f, quota, writer)

			w := run(t, p, http.MethodPost, "/v1/chat/completions",
				`{"model":"gen-1","stream":true,"messages":[]}`, testKey())
			if w.Code != 200 {
				t.Fatalf("status = %d", w.Code)
			}
			got := w.Body.String()
			if strings.Contains(got, `"usage"`) {
				t.Fatalf("the injected usage-only chunk reached the client:\n%s", got)
			}
			if !strings.Contains(got, "Hi") || !strings.Contains(got, "[DONE]") {
				t.Fatalf("stream content missing:\n%s", got)
			}
		})
	}
}

// The injection decision is made per request from the key record. A
// budget can arrive on a key through a SIGHUP reload long after startup;
// sampling "some key has a quota" once at construction left such a key
// streaming without usage, settling a zero reservation, and never
// advancing its window — unlimited while the operator believed it was
// capped.
func TestQuotaAddedAfterStartupSettlesStreamUsage(t *testing.T) {
	f := newFakeVLLM(t, usageOnlyJSON)
	quota := accounting.NewQuota()
	cfg := testConfig(f.server.URL)
	cfg.Accounting.Enabled = false
	cfg.Models["gen-1"] = config.Model{
		Type: "generation", Strategy: "single",
		Policy:   config.ModelPolicy{MaxOutputTokens: 100000},
		Backends: []config.BackendRef{{Name: "b1"}},
	}
	router, err := routing.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	client, err := backend.New(backend.Options{
		Name: "b1", Cfg: cfg.Backends["b1"], Transport: transportFor(cfg.Backends["b1"].BaseURL), Network: backend.Policy{Mode: "loopback-only"},
		MaxResponseBytes: cfg.Server.MaxResponseBytes, Log: testsupport.DiscardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(cfg, router, map[string]*backend.Client{"b1": client}, testsupport.DiscardLogger(), quota, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	// The reloaded key record carries one.
	key := testKey()
	key.Limits.TokensPerDay = 100000

	w := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","stream":true,"messages":[{"role":"user","content":"hi"}]}`, key)
	if w.Code != 200 {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	var body struct {
		StreamOptions struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if err := json.Unmarshal(f.lastBody, &body); err != nil {
		t.Fatalf("backend body: %v", err)
	}
	if !body.StreamOptions.IncludeUsage {
		t.Fatalf("include_usage not injected for a key whose quota arrived after startup: %s", f.lastBody)
	}
	// The 15 captured tokens must have been settled against the window.
	now := time.Now()
	if ok, _ := quota.Admit("K1", accounting.WindowLimit{TokensPerHour: 15, TokensPerDay: 100}, 0, now); !ok {
		t.Fatal("expected admit: exactly 15 tokens settled")
	}
	if ok, _ := quota.Admit("K1", accounting.WindowLimit{TokensPerHour: 14, TokensPerDay: 100}, 0, now); ok {
		t.Fatal("expected reject: the stream settled nothing against the quota")
	}
}

// The access log has to carry who the client was and what the request
// cost.
func TestRequestLogCarriesClientAndTokens(t *testing.T) {
	f := newFakeVLLM(t, usageOnlyJSON)
	cfg := testConfig(f.server.URL)
	router, err := routing.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	client, err := backend.New(backend.Options{
		Name: "b1", Cfg: cfg.Backends["b1"], Transport: transportFor(cfg.Backends["b1"].BaseURL), Network: backend.Policy{Mode: "loopback-only"},
		MaxResponseBytes: cfg.Server.MaxResponseBytes, Log: testsupport.DiscardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	p, err := New(cfg, router, map[string]*backend.Client{"b1": client},
		slog.New(slog.NewJSONHandler(&buf, nil)), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gen-1","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("User-Agent", "codex-cli/1.2.3")
	w := httptest.NewRecorder()
	p.ChatCompletions(&Req{W: w, R: r, Key: testKey(), RequestID: "req_ua", Remote: "198.51.100.9"})
	if w.Code != 200 {
		t.Fatalf("status = %d: %s\nlog:\n%s", w.Code, w.Body.String(), buf.String())
	}

	var rec map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err == nil && m["msg"] == "request" {
			rec = m
		}
	}
	if rec == nil {
		t.Fatalf("no request line logged:\n%s", buf.String())
	}
	want := map[string]any{
		"remote":       "198.51.100.9",
		"user_agent":   "codex-cli/1.2.3",
		"key_name":     "t",
		"tokens_in":    float64(10),
		"tokens_out":   float64(5),
		"tokens_total": float64(15),
		"usage_status": "exact",
	}
	for k, v := range want {
		if rec[k] != v {
			t.Fatalf("request log %s = %v, want %v (line: %v)", k, rec[k], v, rec)
		}
	}
}

// The User-Agent is whatever the client chose to send, so the log has
// to bound it and strip control characters: a log read in a terminal
// must not carry an escape sequence that rewrites what an operator
// sees.
func TestUserAgentIsBoundedAndSanitized(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header["User-Agent"] = []string{"curl/8.0\x1b[2Jwiped\x00" + strings.Repeat("A", 400)}
	ua := userAgent(r)
	if strings.ContainsAny(ua, "\x1b\x00") {
		t.Fatalf("control characters survived: %q", ua)
	}
	if len(ua) > maxUserAgentBytes {
		t.Fatalf("user agent not bounded: %d bytes", len(ua))
	}
	if !strings.HasPrefix(ua, "curl/8.0") {
		t.Fatalf("user agent = %q, want the client's value", ua)
	}
	if userAgent(nil) != "" {
		t.Fatal("a request without a header must render empty")
	}
}

// S3 (SECURITY_REVIEW_2026-12-01): a successful request whose usage was
// lost (the client hung up before the final usage chunk) is charged at
// least an estimate of its prompt, not only the output reservation.
func TestChargedLostUsageCountsPrompt(t *testing.T) {
	base := result{status: 200, usageStatus: accounting.UsageUnknown, reservation: 1000}
	small := base
	small.bytesIn = 400
	if got := charged(small); got != 1000 {
		t.Fatalf("small prompt: charged %d, want the reservation 1000", got)
	}
	large := base
	large.bytesIn = 400_000
	if got := charged(large); got != 100_000 {
		t.Fatalf("large prompt: charged %d, want 100000 (bytes_in/4)", got)
	}
	failed := large
	failed.status = 502
	if got := charged(failed); got != 0 {
		t.Fatalf("failed request: charged %d, want 0", got)
	}
	exact := large
	exact.usageStatus, exact.usage = accounting.UsageExact, accounting.Usage{Total: 7, Present: true}
	if got := charged(exact); got != 7 {
		t.Fatalf("reported usage: charged %d, want 7", got)
	}
}

// S7 (SECURITY_REVIEW_2026-12-01): an attached connector chooses its
// response bytes, so the byte bound alone let one padded answer charge up
// to max_response_bytes; connectors.max_quota_tokens caps it.
func TestChargedUntrustedCeiling(t *testing.T) {
	padded := result{status: 200, usageStatus: accounting.UsageExact, untrusted: true, quotaCeiling: 1000,
		bytesIn: 100, bytesOut: 64 << 20, usage: accounting.Usage{Total: 1 << 30, Present: true}}
	if got := charged(padded); got != 1000 {
		t.Fatalf("padded connector response: charged %d, want the ceiling 1000", got)
	}
	honest := padded
	honest.usage.Total, honest.bytesOut = 50, 400
	if got := charged(honest); got != 50 {
		t.Fatalf("honest connector response: charged %d, want 50", got)
	}
	trusted := padded
	trusted.untrusted = false
	if got := charged(trusted); got != 1<<30 {
		t.Fatalf("configured backend: charged %d, want its report", got)
	}
}

// S4 (SECURITY_REVIEW_2026-12-01): n and best_of share the output cap,
// so one request cannot generate n times max_output_tokens.
func TestOutputCapSharedByChoices(t *testing.T) {
	limit := func(fields map[string]json.RawMessage, name string) string { return string(fields[name]) }
	for _, tc := range []struct {
		name string
		op   operation
		body string
		err  error
		want string // injected or kept limit
	}{
		{"chat n within cap", opChat, `{"n":4,"max_tokens":25}`, nil, ""},
		{"chat n over cap", opChat, `{"n":4,"max_tokens":26}`, errCapExceeded, ""},
		{"chat n injects share", opChat, `{"n":4}`, nil, "25"},
		{"chat n null is one", opChat, `{"n":null}`, nil, "100"},
		{"chat null limit injects cap", opChat, `{"max_completion_tokens":null}`, nil, "100"},
		{"chat null legacy limit injects cap", opChat, `{"max_tokens":null}`, nil, "100"},
		{"chat null beside a limit", opChat, `{"max_completion_tokens":null,"max_tokens":101}`, errCapExceeded, ""},
		{"responses null limit injects cap", opResp, `{"max_output_tokens":null}`, nil, "100"},
		{"legacy best_of", opLegacy, `{"n":1,"best_of":5,"max_tokens":21}`, errCapExceeded, ""},
		{"legacy best_of share", opLegacy, `{"best_of":5}`, nil, "20"},
		{"batch strings", opLegacy, `{"prompt":["a,b","c"],"n":2}`, nil, "25"},
		{"batch tokens", opLegacy, `{"prompt":[[1,2],[3]],"best_of":5}`, nil, "10"},
		{"batch explicit limit", opLegacy, `{"prompt":["a","b"],"max_tokens":51}`, errCapExceeded, ""},
		{"single token array", opLegacy, `{"prompt":[1,2,3]}`, nil, "100"},
		{"scalar prompt", opLegacy, `{"prompt":"hello"}`, nil, "100"},
		{"batch exceeds remaining cap", opLegacy, `{"prompt":[[1],[2]],"n":75}`, errCapExceeded, ""},
		{"n above cap", opChat, `{"n":101}`, errCapExceeded, ""},
		{"huge n", opChat, `{"n":99999999999999}`, errCapExceeded, ""},
		{"n zero", opChat, `{"n":0}`, errChoicesInvalid, ""},
		{"n string", opChat, `{"n":"4"}`, errChoicesInvalid, ""},
		{"n float", opChat, `{"n":1.5}`, errChoicesInvalid, ""},
		{"responses ignores n", opResp, `{"n":4}`, nil, ""},
	} {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(tc.body), &fields); err != nil {
			t.Fatal(err)
		}
		_, _, err := prepareOutbound(fields, tc.op, 100, false, false, 0)
		if !errors.Is(err, tc.err) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.err)
			continue
		}
		if tc.want != "" {
			if got := limit(fields, tc.op.capField); got != tc.want {
				t.Errorf("%s: %s = %s, want %s", tc.name, tc.op.capField, got, tc.want)
			}
		}
	}
	// Total output stays within the cap, so the reservation does too.
	fields := map[string]json.RawMessage{"n": json.RawMessage(`3`)}
	if res, _, err := prepareOutbound(fields, opChat, 100, false, false, 0); err != nil || res != 99 {
		t.Fatalf("reservation = %d, %v; want 99 (3 x 33)", res, err)
	}
}

func TestMessagesUsage(t *testing.T) {
	const counts = `"input_tokens":5,"cache_read_input_tokens":7,"cache_creation_input_tokens":3`
	const start = "event: message_start\ndata: " + `{"type":"message_start","message":{"usage":{` + counts + `,"output_tokens":1}}}` + "\n\n"
	const stream = start +
		"event: content_block_delta\ndata: " + `{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{}"}}` + "\n\n" +
		"event: message_delta\ndata: " + `{"type":"message_delta","usage":{"output_tokens":2}}` + "\n\n" +
		"event: message_delta\ndata: " + `{"type":"message_delta","usage":{"output_tokens":4}}` + "\n\n" +
		"event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n"
	for _, tc := range []struct {
		name, path, reply string
		stream            bool
		status            accounting.UsageStatus
		charged           int64
	}{
		{"buffered", "/v1/messages", `{"type":"message","usage":{` + counts + `,"output_tokens":4}}`, false, accounting.UsageExact, 19},
		{"stream", "/v1/messages", stream, true, accounting.UsageExact, 19},
		{"interrupted", "/v1/messages", start, true, accounting.UsageUnknown, 42},
		{"estimate", "/v1/messages/count_tokens", `{"input_tokens":15}`, false, accounting.UsageNone, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeVLLM(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				io.WriteString(w, tc.reply)
			})
			writer, path := tmpWriter(t)
			p := newAccountingProxy(t, f, accounting.NewQuota(), writer)
			p.cfg.Accounting.UnknownUsageReservation = 42
			key := testKey()
			if tc.status == accounting.UsageNone {
				key.Limits.TokensPerDay = 1
			}
			w := run(t, p, "POST", tc.path, fmt.Sprintf(`{"model":"gen-1","stream":%t}`, tc.stream), key)
			p.CloseAccounting()
			if w.Code != 200 || w.Body.String() != tc.reply {
				t.Fatalf("reply %d %s", w.Code, w.Body.String())
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if bytes.Contains(f.lastBody, []byte("stream_options")) {
				t.Error("injected OpenAI stream options")
			}
			recs := readRecords(t, path)
			if len(recs) != 1 || recs[0].UsageStatus != tc.status || recs[0].ChargedTokens != tc.charged {
				t.Fatalf("records %+v", recs)
			}
			if r := recs[0]; tc.status == accounting.UsageExact && (r.InputTokens != 15 || r.CachedTokens != 7 || r.OutputTokens != 4) {
				t.Fatalf("usage %+v", r)
			}
		})
	}
}
