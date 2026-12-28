package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mellomting/internal/testsupport"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"mellomting/internal/accounting"
	"mellomting/internal/auth"
	"mellomting/internal/backend"
	"mellomting/internal/config"
	"mellomting/internal/routing"
)

// fakeVLLM is a minimal OpenAI-shaped backend (PLAN §84 patterns).
//
// The last* fields record the most recent request. mu orders the
// handler's writes against each other for tests that drive several
// requests at once; reading them is safe once every request a test
// issued has returned, which is when tests read them.
type fakeVLLM struct {
	server    *testsupport.PipeServer
	mu        sync.Mutex
	lastModel string
	lastPath  string
	lastBody  []byte
	behaviour http.HandlerFunc
}

func newFakeVLLM(t *testing.T, behaviour http.HandlerFunc) *fakeVLLM {
	t.Helper()
	f := &fakeVLLM{behaviour: behaviour}
	// Served in memory, so these tests run where loopback ports cannot
	// be bound; the client reaches it through transportFor.
	f.server = testsupport.NewPipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var env struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &env)
		f.mu.Lock()
		f.lastBody, f.lastPath, f.lastModel = body, r.URL.Path, env.Model
		f.mu.Unlock()
		behaviour(w, r)
	}))
	pipeTransports.Store(f.server.URL, f.server.Transport)
	return f
}

func okJSON(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion"}`))
}

func chatSSE(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = w.Write([]byte(
		`data: {"id":"chatcmpl-1","choices":[{"delta":{"content":"Hel"}}]}` + "\n\n" +
			`event: custom.field` + "\n" +
			`data: {"weird":"passthru"}` + "\n\n" +
			`data: [DONE]` + "\n\n",
	))
}

func responsesJSON(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"id":"resp_123","object":"response","status":"completed"}`))
}

func responsesSSE(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = w.Write([]byte(
		`event: response.created` + "\n" +
			`data: {"type":"response.created","response":{"id":"resp_abc","status":"in_progress"}}` + "\n\n" +
			`data: {"type":"response.output_text.delta","delta":"hi"}` + "\n\n" +
			`data: {"type":"response.completed","response":{"id":"resp_abc","status":"completed"}}` + "\n\n",
	))
}

func upstream500(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(500)
	_, _ = w.Write([]byte(`{"error":{"message":"secret backend detail"}}`))
}

func upstream429(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(429)
	_, _ = w.Write([]byte(`{"error":{"message":"slow down"}}`))
}

// bigSSEEvent writes many short data lines whose aggregate exceeds
// maxSSEEvent.
func bigSSEEvent(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	const line = 64 * 1024
	for range 20 {
		_, _ = w.Write([]byte("data: "))
		_, _ = w.Write(make([]byte, line))
		_, _ = w.Write([]byte("\n"))
	}
	_, _ = w.Write([]byte("\n"))
}

func testConfig(serverURL string) *config.Config {
	return &config.Config{
		Server: config.Server{
			MaxBodyBytes:            1 << 20,
			MaxResponseBytes:        1 << 20,
			MaxInflightRequests:     8,
			MaxBufferedRequestBytes: 1 << 20,
			StreamIdleTimeout:       config.Duration(2 * time.Second),
			StreamWriteTimeout:      config.Duration(2 * time.Second),
		},
		Responses: config.Responses{
			AffinityTTL:        config.Duration(time.Hour),
			MaxAffinityEntries: 100,
		},
		Retry: config.Retry{
			MaxAttempts:    1,
			InitialBackoff: config.Duration(5 * time.Millisecond),
			MaxBackoff:     config.Duration(10 * time.Millisecond),
			Jitter:         new(false),
		},
		Backends: map[string]config.Backend{
			"b1": {
				BaseURL:           serverURL,
				UpstreamModel:     "Upstream/Model",
				MaxConcurrency:    4,
				QueueSize:         4,
				QueueTimeout:      config.Duration(500 * time.Millisecond),
				ConnectTimeout:    config.Duration(time.Second),
				HeaderTimeout:     config.Duration(2 * time.Second),
				RequestTimeout:    config.Duration(5 * time.Second),
				StreamIdleTimeout: config.Duration(2 * time.Second),
			},
		},
		Models: map[string]config.Model{
			"gen-1": {
				Type:     "generation",
				Strategy: "single",
				Backends: []config.BackendRef{{Name: "b1"}},
			},
		},
	}
}

func newProxy(t *testing.T, f *fakeVLLM) *Proxy {
	t.Helper()
	cfg := testConfig(f.server.URL)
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
	p, err := New(cfg, router, map[string]*backend.Client{"b1": client}, testsupport.DiscardLogger(), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// newProxyCfg builds a single-backend proxy from an explicit config, for
// tests that need to vary timeouts.
// pipeTransports maps an in-memory fake backend's base URL to the
// transport that reaches it, so the helpers below wire it into the
// backend client without each test passing it along.
var pipeTransports sync.Map

// pipeBackend serves h in memory and returns its base URL. Tests built
// on it run where loopback ports cannot be bound.
func pipeBackend(t *testing.T, h http.Handler) string {
	t.Helper()
	s := testsupport.NewPipeServer(t, h)
	pipeTransports.Store(s.URL, s.Transport)
	return s.URL
}

// transportFor returns the in-memory transport for baseURL, or nil
// (an untyped nil, so the client dials) for a real server.
func transportFor(baseURL string) http.RoundTripper {
	if v, ok := pipeTransports.Load(baseURL); ok {
		return v.(*http.Transport)
	}
	return nil
}

func newProxyCfg(t *testing.T, cfg *config.Config) *Proxy {
	t.Helper()
	router, err := routing.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	client, err := backend.New(backend.Options{
		Name: "b1", Cfg: cfg.Backends["b1"], Network: backend.Policy{Mode: "loopback-only"},
		MaxResponseBytes: cfg.Server.MaxResponseBytes, Log: testsupport.DiscardLogger(),
		Transport: transportFor(cfg.Backends["b1"].BaseURL),
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(cfg, router, map[string]*backend.Client{"b1": client}, testsupport.DiscardLogger(), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func testKey(models ...string) *auth.Key {
	if len(models) == 0 {
		models = []string{"gen-1"}
	}
	return &auth.Key{ID: "K1", Name: "t", Enabled: true, Models: models}
}

// run dispatches to the proxy method for an allow-listed path.
func run(t *testing.T, p *Proxy, method, path, body string, key *auth.Key) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	q := &Req{W: w, R: r, Key: key, RequestID: "req_test", Remote: "127.0.0.1"}
	switch {
	case method == http.MethodPost && path == "/v1/messages":
		p.Messages(q)
	case method == http.MethodPost && path == "/v1/messages/count_tokens":
		p.CountMessageTokens(q)
	case method == http.MethodPost && path == "/v1/chat/completions":
		p.ChatCompletions(q)
	case method == http.MethodPost && path == "/v1/completions":
		p.Completions(q)
	case method == http.MethodPost && path == "/v1/embeddings":
		p.Embeddings(q)
	case method == http.MethodPost && path == "/v1/systemone":
		p.Decide(q)
	case method == http.MethodPost && path == "/v1/responses":
		p.ResponsesCreate(q)
	case path == "/v1/responses": // GET
		p.ResponsesRetrieve(q, "")
	default:
		id := strings.TrimPrefix(path, "/v1/responses/")
		id = strings.TrimSuffix(id, "/cancel")
		if strings.HasSuffix(path, "/cancel") {
			p.ResponsesCancel(q, id)
		} else {
			p.ResponsesRetrieve(q, id)
		}
	}
	return w
}

// TestModelLoggedTruncated verifies a hostile client cannot journal an
// unbounded model string (T-L3): the logged public_model is bounded even
// when the client sends a 16 KiB model name.
func TestModelLoggedTruncated(t *testing.T) {
	t.Parallel()
	f := newFakeVLLM(t, okJSON)
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	cfg := testConfig(f.server.URL)
	router, err := routing.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	client, err := backend.New(backend.Options{
		Name: "b1", Cfg: cfg.Backends["b1"], Transport: transportFor(cfg.Backends["b1"].BaseURL), Network: backend.Policy{Mode: "loopback-only"},
		MaxResponseBytes: cfg.Server.MaxResponseBytes, Log: log,
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(cfg, router, map[string]*backend.Client{"b1": client}, log, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	longModel := strings.Repeat("m", 16*1024)
	w := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"`+longModel+`"}`, testKey(longModel))
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d (want 404)", w.Code)
	}
	var rec struct {
		PublicModel string `json:"public_model"`
	}
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("log is not a single JSON record: %v (%q)", err, buf.String())
	}
	if len(rec.PublicModel) > maxLoggedModelLen {
		t.Fatalf("logged model length = %d, exceeds bound %d", len(rec.PublicModel), maxLoggedModelLen)
	}
	if rec.PublicModel != longModel[:maxLoggedModelLen] {
		t.Fatalf("logged model = %q", rec.PublicModel)
	}
}

// TestClientDisconnectClassified verifies that a client that disconnects
// while the backend is still processing is logged as client cancellation
// (status 499, error_class client_canceled), not a server-side internal
// error. The class must not read as a 500 in operational logs (PLAN §43).
func TestClientDisconnectClassified(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	f := newFakeVLLM(t, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	})
	var buf bytes.Buffer
	pLog := slog.New(slog.NewJSONHandler(&buf, nil))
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
	p, err := New(cfg, router, map[string]*backend.Client{"b1": client}, pLog, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gen-1","messages":[{"role":"user","content":"hi"}]}`))
	r = r.WithContext(ctx)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	q := &Req{W: w, R: r, Key: testKey(), RequestID: "req_test", Remote: "127.0.0.1"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.ChatCompletions(q)
	}()
	<-started
	cancel() // the client goes away mid-request
	<-done

	var rec struct {
		Status int    `json:"status"`
		Class  string `json:"error_class"`
	}
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("log is not a single JSON record: %v (%q)", err, buf.String())
	}
	if rec.Status != 499 {
		t.Fatalf("status = %d, want 499", rec.Status)
	}
	if rec.Class != "client_canceled" {
		t.Fatalf("error_class = %q, want client_canceled", rec.Class)
	}
}

// --- SSE parser --------------------------------------------------------

func TestSSEParserEventsAndBounds(t *testing.T) {
	t.Parallel()
	stream := strings.Join([]string{
		`event: response.created`,
		`data: {"type":"response.created","response":{"id":"resp_1"}}`,
		``,
		`data: line-one`,
		`data: line-two`,
		``,
		`data: [DONE]`,
		``,
	}, "\n") + "\n"

	p := newSSEParser(strings.NewReader(stream))
	var got []string
	for {
		ev, err := p.nextEvent()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("nextEvent: %v", err)
		}
		got = append(got, string(ev))
	}
	if len(got) != 3 {
		t.Fatalf("events = %d, want 3: %#v", len(got), got)
	}
	if !strings.Contains(got[0], "response.created") {
		t.Fatalf("event 0 = %q", got[0])
	}
	if !strings.Contains(got[0], `data: {"type":"response.created"`) {
		t.Fatalf("raw data line lost: %q", got[0])
	}
	data := dataField([]byte(got[1]))
	if string(data) != "line-one\nline-two" {
		t.Fatalf("data field = %q", data)
	}
	data3 := dataField([]byte(got[2]))
	if string(data3) != "[DONE]" {
		t.Fatalf("done field = %q", data3)
	}

	// Unknown fields must be re-emitted verbatim.
	p3 := newSSEParser(strings.NewReader("ext: mystery\n\ncustom: x\n\n"))
	ev, _ := p3.nextEvent()
	if string(ev) != "ext: mystery\n\n" {
		t.Fatalf("unknown field not verbatim: %q", ev)
	}
}

// --- pipeline ----------------------------------------------------------

// N12 + SYSTEMONE_PLAN §D2: the endpoint and the model type must agree,
// as an allow-list — each operation serves exactly one model type, and
// every other pairing is a 400 model_type_mismatch. A type added later
// is refused everywhere until an operation names it, which fails closed.
func TestEndpointModelTypeAgreement(t *testing.T) {
	t.Parallel()
	f := newFakeVLLM(t, okJSON)
	cfg := testConfig(f.server.URL)
	cfg.Models["emb-1"] = config.Model{
		Type:     "embedding",
		Strategy: "single",
		Backends: []config.BackendRef{{Name: "b1"}},
	}
	cfg.Models["dec-1"] = config.Model{
		Type:     "decision",
		Strategy: "single",
		Backends: []config.BackendRef{{Name: "b1"}},
	}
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
	p, err := New(cfg, router, map[string]*backend.Client{"b1": client}, testsupport.DiscardLogger(), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	key := testKey("gen-1", "emb-1", "dec-1")
	for _, tc := range []struct {
		name, path, model string
		want              int
	}{
		{"chat serves generation", "/v1/chat/completions", "gen-1", 200},
		{"chat refuses embedding", "/v1/chat/completions", "emb-1", 400},
		{"chat refuses decision", "/v1/chat/completions", "dec-1", 400},
		{"completions serves generation", "/v1/completions", "gen-1", 200},
		{"completions refuses embedding", "/v1/completions", "emb-1", 400},
		{"completions refuses decision", "/v1/completions", "dec-1", 400},
		{"embeddings serves embedding", "/v1/embeddings", "emb-1", 200},
		{"embeddings refuses generation", "/v1/embeddings", "gen-1", 400},
		{"embeddings refuses decision", "/v1/embeddings", "dec-1", 400},
		{"responses serves generation", "/v1/responses", "gen-1", 200},
		{"responses refuses embedding", "/v1/responses", "emb-1", 400},
		{"responses refuses decision", "/v1/responses", "dec-1", 400},
		{"systemone serves decision", "/v1/systemone", "dec-1", 200},
		{"systemone refuses generation", "/v1/systemone", "gen-1", 400},
		{"systemone refuses embedding", "/v1/systemone", "emb-1", 400},
	} {
		rec := run(t, p, http.MethodPost, tc.path, `{"model":"`+tc.model+`"}`, key)
		if rec.Code != tc.want {
			t.Fatalf("%s: status = %d (want %d) body = %s", tc.name, rec.Code, tc.want, rec.Body.String())
		}
		if tc.want == 400 && !strings.Contains(rec.Body.String(), "model_type_mismatch") {
			t.Fatalf("%s: body = %s (want model_type_mismatch)", tc.name, rec.Body.String())
		}
	}
}

// TestResolveTargetModelTypeAllowList exercises the type-gating
// allow-list directly, without a backend: every model-routing operation
// × model type pair. The serving pairs pass; every other pair is a 400
// model_type_mismatch. (The end-to-end twin, TestEndpointModelTypeAgreement,
// drives the same matrix through dispatch.)
func TestResolveTargetModelTypeAllowList(t *testing.T) {
	t.Parallel()
	cfg := testConfig("http://127.0.0.1:1") // never dialed
	cfg.Models["emb-1"] = config.Model{
		Type:     "embedding",
		Strategy: "single",
		Backends: []config.BackendRef{{Name: "b1"}},
	}
	cfg.Models["dec-1"] = config.Model{
		Type:     "decision",
		Strategy: "single",
		Backends: []config.BackendRef{{Name: "b1"}},
	}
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
	p, err := New(cfg, router, map[string]*backend.Client{"b1": client}, testsupport.DiscardLogger(), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	key := testKey("gen-1", "emb-1", "dec-1")
	ops := []struct {
		name string
		op   operation
	}{
		{"chat", opChat},
		{"messages", opMessages},
		{"count_tokens", opCountTokens},
		{"completions", opLegacy},
		{"embeddings", opEmbed},
		{"responses", opResp},
		{"systemone", opDecide},
	}
	for _, o := range ops {
		for _, model := range []string{"gen-1", "emb-1", "dec-1"} {
			q := &Req{Key: key, RequestID: "req_test"}
			_, apiErr := p.resolveTarget(q, o.op, []byte(`{"model":"`+model+`"}`))
			wantServed := (o.op.modelType == "generation" && model == "gen-1") ||
				(o.op.modelType == "embedding" && model == "emb-1") ||
				(o.op.modelType == "decision" && model == "dec-1")
			switch {
			case wantServed && apiErr != nil:
				t.Fatalf("%s serving %s: err = %v, want nil", o.name, model, apiErr)
			case !wantServed && (apiErr == nil || apiErr.status != 400 || apiErr.code != "model_type_mismatch"):
				t.Fatalf("%s refusing %s: err = %v, want 400 model_type_mismatch", o.name, model, apiErr)
			}
		}
	}

	// A stream request on the non-generative decision operation is
	// refused before anything is forwarded (§D1).
	q := &Req{Key: key, RequestID: "req_test"}
	_, apiErr := p.resolveTarget(q, opDecide, []byte(`{"model":"dec-1","stream":true}`))
	if apiErr == nil || apiErr.status != 400 || apiErr.code != "stream_not_supported" {
		t.Fatalf("systemone stream:true: err = %v, want 400 stream_not_supported", apiErr)
	}
}

func TestChatCompletionNonStreamAndRewrite(t *testing.T) {
	t.Parallel()
	f := newFakeVLLM(t, okJSON)
	p := newProxy(t, f)
	rec := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","messages":[{"role":"user","content":"hi"}],"custom_ext_field":{"a":[1,2]}}`,
		testKey())
	if rec.Code != 200 {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "chatcmpl-1") {
		t.Fatalf("body = %q", rec.Body.String())
	}
	// Model rewritten, unknown fields preserved (PLAN §12, §13).
	if !strings.Contains(string(f.lastBody), "Upstream/Model") {
		t.Fatalf("outbound model not rewritten: %s", f.lastBody)
	}
	if !strings.Contains(string(f.lastBody), "custom_ext_field") {
		t.Fatalf("unknown field dropped: %s", f.lastBody)
	}
	if strings.Contains(string(f.lastBody), "gen-1") {
		t.Fatalf("public model leaked outbound: %s", f.lastBody)
	}
}

func TestChatStreamPassthrough(t *testing.T) {
	t.Parallel()
	f := newFakeVLLM(t, chatSSE)
	p := newProxy(t, f)
	rec := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","stream":true}`, testKey())
	if rec.Code != 200 {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	ctype := rec.Header().Get("Content-Type")
	if !strings.HasPrefix(ctype, "text/event-stream") {
		t.Fatalf("content-type = %q", ctype)
	}
	body := rec.Body.String()
	for _, want := range []string{`"content":"Hel"`, "event: custom.field", `"weird":"passthru"`, "[DONE]"} {
		if !strings.Contains(body, want) {
			t.Fatalf("stream missing %q: %s", want, body)
		}
	}
}

// FIX-03/N3: "stream": true on /v1/embeddings must not bypass token
// accounting. The backend answers with a plain application/json body that
// reports 1000 total tokens. A stream-flagged embeddings request is
// rejected 400 (OpenAI never streams embeddings), and the non-stream
// request is buffered (never fed to the SSE pump) and its usage is
// accounted.
func TestEmbeddingsStreamDoesNotBypassAccounting(t *testing.T) {
	t.Parallel()
	embJSON := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"index":0,"embedding":[0.1]}],"usage":{"prompt_tokens":5,"total_tokens":1000}}`))
	}
	f := newFakeVLLM(t, embJSON)

	accPath := filepath.Join(t.TempDir(), "usage.jsonl")
	acc, err := accounting.NewWriter(accounting.WriterConfig{Path: accPath, FSync: "never", Log: testsupport.DiscardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = acc.Close() })

	cfg := testConfig(f.server.URL)
	cfg.Models["emb-1"] = config.Model{
		Type:     "embedding",
		Strategy: "single",
		Backends: []config.BackendRef{{Name: "b1"}},
	}
	router, err := routing.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	client, err := backend.New(backend.Options{
		Name: "b1", Cfg: cfg.Backends["b1"], Transport: transportFor(cfg.Backends["b1"].BaseURL),
		Network:          backend.Policy{Mode: "loopback-only"},
		MaxResponseBytes: cfg.Server.MaxResponseBytes,
		Log:              testsupport.DiscardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(cfg, router, map[string]*backend.Client{"b1": client}, testsupport.DiscardLogger(), nil, acc, nil)
	if err != nil {
		t.Fatal(err)
	}

	// stream=true is rejected outright: streaming is only valid for
	// generative endpoints, and accepting it here would let an
	// SSE-misrouted response charge zero tokens.
	rec := run(t, p, http.MethodPost, "/v1/embeddings",
		`{"model":"emb-1","input":"hi","stream":true}`, testKey("emb-1"))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "stream_not_supported") {
		t.Fatalf("stream embeddings: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// stream=false is buffered and accounted: application/json (never
	// text/event-stream), and the backend's reported usage is charged.
	rec = run(t, p, http.MethodPost, "/v1/embeddings",
		`{"model":"emb-1","input":"hi"}`, testKey("emb-1"))
	if rec.Code != 200 {
		t.Fatalf("embeddings: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("embeddings content-type = %q, want application/json (never text/event-stream)", ct)
	}
	if err := acc.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(accPath)
	if err != nil {
		t.Fatal(err)
	}
	var recs []accounting.Record
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var r accounting.Record
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("bad accounting line: %v: %s", err, line)
		}
		recs = append(recs, r)
	}
	if len(recs) != 2 {
		t.Fatalf("accounting records = %d, want 2: %s", len(recs), string(data))
	}
	// The rejected stream=true attempt is recorded with zero usage
	// (FIX-26); the accepted request is charged its reported usage.
	if recs[0].Status != 400 || recs[0].ChargedTokens != 0 || recs[0].Endpoint != "embeddings" {
		t.Fatalf("rejected record = %+v", recs[0])
	}
	if recs[1].TotalTokens != 1000 || recs[1].ChargedTokens != 1000 {
		t.Fatalf("usage = %+v, want total/charged 1000", recs[1])
	}
	if recs[0].Endpoint != "embeddings" {
		t.Fatalf("endpoint = %q", recs[0].Endpoint)
	}
}

func TestModelACL404(t *testing.T) {
	t.Parallel()
	f := newFakeVLLM(t, okJSON)
	p := newProxy(t, f)

	// Not allowed -> 404 model_not_found_or_not_allowed.
	rec := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1"}`, testKey("other-model"))
	if rec.Code != 404 {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "model_not_found_or_not_allowed") {
		t.Fatalf("body = %s", rec.Body.String())
	}
	// Unknown model -> identical response (PLAN §31).
	rec = run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"nope"}`, testKey())
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), "model_not_found_or_not_allowed") {
		t.Fatalf("unknown model: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestUpstreamErrorsAreSanitized(t *testing.T) {
	t.Parallel()
	f := newFakeVLLM(t, upstream500)
	p := newProxy(t, f)
	rec := run(t, p, http.MethodPost, "/v1/chat/completions", `{"model":"gen-1"}`, testKey())
	if rec.Code != 502 {
		t.Fatalf("status = %d (want 502)", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "secret backend detail") {
		t.Fatalf("backend body leaked: %s", rec.Body.String())
	}
	// The body must be exactly ONE valid JSON error object (X7: two
	// concatenated objects was invalid JSON that OpenAI-compatible SDKs
	// fail to parse).
	decodeErr(t, rec.Body.String(), 502)

	f2 := newFakeVLLM(t, upstream429)
	p2 := newProxy(t, f2)
	rec = run(t, p2, http.MethodPost, "/v1/chat/completions", `{"model":"gen-1"}`, testKey())
	if rec.Code != 429 {
		t.Fatalf("429 mapping: status = %d", rec.Code)
	}
	decodeErr(t, rec.Body.String(), 429)
	// Every proxy 429 carries Retry-After (T-Q12); this upstream sent
	// none, so the conservative default applies.
	if ra := rec.Header().Get("Retry-After"); ra == "" {
		t.Fatal("429 Retry-After header missing")
	}

	// An upstream that sends its own Retry-After has it forwarded on the
	// proxy 429 (T-Q12).
	f4 := newFakeVLLM(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "17")
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":{"message":"slow down"}}`))
	})
	p4 := newProxy(t, f4)
	rec = run(t, p4, http.MethodPost, "/v1/chat/completions", `{"model":"gen-1"}`, testKey())
	if rec.Code != 429 {
		t.Fatalf("429 forwarding: status = %d", rec.Code)
	}
	if ra := rec.Header().Get("Retry-After"); ra != "17" {
		t.Fatalf("Retry-After = %q (want upstream value 17)", ra)
	}

	// A backend 400 (not 429, not >=500) maps to a client 400.
	f3 := newFakeVLLM(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"error":{"message":"bad"}}`))
	})
	p3 := newProxy(t, f3)
	rec = run(t, p3, http.MethodPost, "/v1/chat/completions", `{"model":"gen-1"}`, testKey())
	if rec.Code != 400 {
		t.Fatalf("400 mapping: status = %d", rec.Code)
	}
	decodeErr(t, rec.Body.String(), 400)
}

// TestUpstream502And503Sanitized (PLAN §84): upstream 502 and 503 both
// map to a sanitized proxy 502, never relaying the backend body. Both
// are on the PLAN §23 retry list, so they exercise the retry/fallback
// decision path as well as the sanitization path.
func TestUpstream502And503Sanitized(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		fn   http.HandlerFunc
	}{
		{"502", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(502)
			_, _ = w.Write([]byte(`{"error":{"message":"secret 502 detail"}}`))
		}},
		{"503", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(503)
			_, _ = w.Write([]byte(`{"error":{"message":"secret 503 detail"}}`))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeVLLM(t, tc.fn)
			p := newProxy(t, f)
			rec := run(t, p, http.MethodPost, "/v1/chat/completions", `{"model":"gen-1"}`, testKey())
			if rec.Code != 502 {
				t.Fatalf("status = %d (want 502)", rec.Code)
			}
			if strings.Contains(rec.Body.String(), "secret") {
				t.Fatalf("backend body leaked: %s", rec.Body.String())
			}
			decodeErr(t, rec.Body.String(), 502)
		})
	}
}

// TestMalformedJSONRelayed (PLAN §84): a backend 200 whose body is not
// valid JSON is relayed verbatim — the proxy is a shallow passthrough —
// and the usage parser tolerates the malformed payload without erroring
// or panicking.
func TestMalformedJSONRelayed(t *testing.T) {
	t.Parallel()
	const malformed = `{"id":`
	f := newFakeVLLM(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(malformed))
	})
	p := newProxy(t, f)
	rec := run(t, p, http.MethodPost, "/v1/chat/completions", `{"model":"gen-1"}`, testKey())
	if rec.Code != 200 {
		t.Fatalf("status = %d (want 200)", rec.Code)
	}
	if rec.Body.String() != malformed {
		t.Fatalf("body = %q, want verbatim %q", rec.Body.String(), malformed)
	}
}

// TestMalformedSSERelayed (PLAN §84): a backend stream whose bytes are
// not valid SSE framing must not crash the pump; the client still
// receives the raw bytes and the stream classifies as ok.
func TestMalformedSSERelayed(t *testing.T) {
	t.Parallel()
	const garbage = "this is not sse at all\nneither is this\n"
	f := newFakeVLLM(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(garbage))
	})
	p := newProxy(t, f)
	rec := run(t, p, http.MethodPost, "/v1/chat/completions", `{"model":"gen-1","stream":true}`, testKey())
	if rec.Code != 200 {
		t.Fatalf("status = %d (want 200)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "this is not sse") {
		t.Fatalf("malformed SSE bytes not relayed: %q", rec.Body.String())
	}
}

// TestPassthroughHeadersStripsSensitiveHeaders is the T-T1 regression
// test for the PLAN §18 allow-list: only User-Agent and Accept are
// end-to-end headers. Client auth/identity headers (Authorization,
// X-Api-Key, Proxy-Authorization, Forwarded/X-Forwarded-*, X-Real-IP)
// must be stripped at the proxy layer — backend.Forward is a pass-through
// by contract, so the proxy is the only enforcement point.
func TestPassthroughHeadersStripsSensitiveHeaders(t *testing.T) {
	t.Parallel()
	var got http.Header
	f := newFakeVLLM(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1"}`))
	})
	p := newProxy(t, f)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gen-1","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "mellomting-client")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer client-secret")
	req.Header.Set("X-Api-Key", "client-key")
	req.Header.Set("Proxy-Authorization", "Basic dXNlcjpwYXNz")
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	req.Header.Set("Forwarded", "for=1.2.3.4")
	req.Header.Set("X-Real-IP", "1.2.3.4")
	w := httptest.NewRecorder()
	p.ChatCompletions(&Req{W: w, R: req, Key: testKey(), RequestID: "req_test", Remote: "127.0.0.1"})

	if w.Code != 200 {
		t.Fatalf("status = %d", w.Code)
	}
	// Both allow-list arms pass through.
	if got.Get("User-Agent") != "mellomting-client" {
		t.Errorf("User-Agent = %q, want pass-through", got.Get("User-Agent"))
	}
	if got.Get("Accept") != "application/json" {
		t.Errorf("Accept = %q, want pass-through", got.Get("Accept"))
	}
	// Sensitive headers must never reach the backend.
	for _, h := range []string{"Authorization", "X-Api-Key", "Proxy-Authorization", "X-Forwarded-For", "Forwarded", "X-Real-IP"} {
		if v := got.Get(h); v != "" {
			t.Errorf("sensitive header %s leaked to backend: %q", h, v)
		}
	}
}

// TestRedirectNotRelayed is the X3 proxy-level check: a backend 3xx
// must surface as a sanitized OpenAI error (never the redirect body),
// and the redirect must not be followed toward /metrics or elsewhere.
func TestRedirectNotRelayed(t *testing.T) {
	t.Parallel()
	f := newFakeVLLM(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/metrics")
		w.WriteHeader(http.StatusFound)
		_, _ = w.Write([]byte(`<html><body>redirect target content</body></html>`))
	})
	p := newProxy(t, f)
	rec := run(t, p, http.MethodPost, "/v1/chat/completions", `{"model":"gen-1"}`, testKey())
	// 3xx maps to a sanitized client error; the redirect body must not
	// reach the client and no second hop may be attempted.
	if rec.Code != 400 {
		t.Fatalf("status = %d, want 400 (3xx surfaced as sanitized error)", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "redirect target content") {
		t.Fatalf("redirect body relayed to client: %s", rec.Body.String())
	}
	decodeErr(t, rec.Body.String(), 400)
	if f.lastPath == "/metrics" {
		t.Fatalf("redirect was followed to %q", f.lastPath)
	}
}

// TestRetryAndHealthClassification is the X6 amplifier check: a header
// timeout is a latency/capacity signal, so it must neither poison the
// passive-health state (which is keyed by backend name and would
// cascade a cooldown across every model/key on that backend) nor be
// blindly retried (re-issuing a full generation that cannot succeed
// within the header bound). Connection failures remain both retryable
// and health-poisoning.
func TestRetryAndHealthClassification(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err    error
		retry  bool
		poison bool
		status int
		class  string
	}{
		{backend.ErrConnect, true, true, 502, "backend_connect"},
		{backend.ErrDialTimeout, true, true, 504, "backend_dial_timeout"},
		{backend.ErrHeaderTimeout, false, false, 504, "backend_header_timeout"},
		{backend.ErrTimeout, false, false, 504, "backend_timeout"},
		{backend.ErrQueueFull, true, false, 503, "queue_full"},
		{backend.ErrQueueTimeout, true, false, 503, "queue_timeout"},
		{backend.ErrTooLarge, false, false, 502, "backend_5xx"},
		{backend.ErrPolicy, false, false, 500, "policy"},
		{&backend.Upstream{Status: 429}, true, false, 429, "backend_429"},
		{&backend.Upstream{Status: 503}, true, false, 502, "backend_5xx"},
		{&backend.Upstream{Status: 500}, false, false, 502, "backend_5xx"},
		{&backend.Upstream{Status: 404}, false, false, 400, "backend_4xx"},
		{&backend.Upstream{Status: 302}, false, false, 400, "backend_4xx"},
	}
	for _, tc := range cases {
		f := classifyBackendError(tc.err)
		if f.retryable != tc.retry {
			t.Errorf("classify(%v).retryable = %v, want %v", tc.err, f.retryable, tc.retry)
		}
		if f.poisonsHealth != tc.poison {
			t.Errorf("classify(%v).poisonsHealth = %v, want %v", tc.err, f.poisonsHealth, tc.poison)
		}
		if f.resp.status != tc.status {
			t.Errorf("classify(%v).status = %d, want %d", tc.err, f.resp.status, tc.status)
		}
		if f.resp.class != tc.class {
			t.Errorf("classify(%v).class = %q, want %q", tc.err, f.resp.class, tc.class)
		}
	}
}

// decodeErr asserts the response body is exactly one valid OpenAI-shaped
// JSON error object carrying the given HTTP status.
func decodeErr(t *testing.T, body string, status int) {
	t.Helper()
	if err := json.Unmarshal([]byte(body), &struct {
		Error struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}{}); err != nil {
		t.Fatalf("error body is not a single valid JSON object (status %d): %q: %v", status, body, err)
	}
	// Assert the whole body was consumed by one object (no trailing
	// concatenated object) via a strict decode.
	dec := json.NewDecoder(strings.NewReader(body))
	var first struct {
		Error json.RawMessage `json:"error"`
	}
	if err := dec.Decode(&first); err != nil {
		t.Fatalf("decode: %v (body=%q)", err, body)
	}
	if first.Error == nil {
		t.Fatalf("body carries no error field: %q", body)
	}
	if dec.More() {
		t.Fatalf("body carries more than one JSON object: %q", body)
	}
	if _, err := dec.Token(); err != io.EOF {
		t.Fatalf("trailing content after error object: %v (body=%q)", err, body)
	}
}

func TestResponsesAffinityLifecycle(t *testing.T) {
	t.Parallel()
	f := newFakeVLLM(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			responsesJSON(w, r)
			return
		}
		responsesJSON(w, r)
	})
	p := newProxy(t, f)
	key := testKey()

	// Non-stream create: ID recorded.
	rec := run(t, p, http.MethodPost, "/v1/responses", `{"model":"gen-1","input":"hi"}`, key)
	if rec.Code != 200 {
		t.Fatalf("create status = %d", rec.Code)
	}
	if b, _, ok := p.affinity.Get(key.ID, "resp_123"); !ok || b != "b1" {
		t.Fatalf("affinity not recorded: ok=%v b=%q", ok, b)
	}

	// Retrieve routes to the owning backend.
	rec = run(t, p, http.MethodGet, "/v1/responses/resp_123", "", key)
	if rec.Code != 200 || f.lastPath != "/v1/responses/resp_123" {
		t.Fatalf("retrieve: status=%d path=%q", rec.Code, f.lastPath)
	}

	// A different key with no affinity must NOT reach the backend: a
	// response is bound to the key that created it, so a foreign key
	// gets 404 even when it knows the ID and only one backend is
	// possible (PLAN §21.1).
	other := &auth.Key{ID: "K2", Name: "o", Enabled: true, Models: []string{"gen-1"}}
	rec = run(t, p, http.MethodGet, "/v1/responses/resp_123", "", other)
	if rec.Code != 404 {
		t.Fatalf("foreign-key retrieve: status = %d, want 404", rec.Code)
	}
	// And it must not be able to cancel key K1's response either.
	rec = run(t, p, http.MethodPost, "/v1/responses/resp_123/cancel", "", other)
	if rec.Code != 404 {
		t.Fatalf("foreign-key cancel: status = %d, want 404", rec.Code)
	}

	// Cancel routes the same way.
	rec = run(t, p, http.MethodPost, "/v1/responses/resp_123/cancel", "", key)
	if rec.Code != 200 || !strings.HasSuffix(f.lastPath, "/cancel") {
		t.Fatalf("cancel: status=%d path=%q", rec.Code, f.lastPath)
	}
}

// TestResponsesAffinityOversizedIDSkipped verifies a backend-supplied
// response id that is unbounded is not stored in the affinity table and
// cannot evict a legitimate record (T-L5).
func TestResponsesAffinityOversizedIDSkipped(t *testing.T) {
	t.Parallel()
	bigID := "resp_" + strings.Repeat("x", 900*1024)
	creates := 0
	f := newFakeVLLM(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			responsesJSON(w, r)
			return
		}
		creates++
		if creates == 1 {
			_, _ = w.Write([]byte(`{"id":"` + bigID + `","object":"response","status":"completed"}`))
			return
		}
		responsesJSON(w, r)
	})
	p := newProxy(t, f)
	key := testKey()

	// First create returns an oversized id: it must not be stored.
	rec := run(t, p, http.MethodPost, "/v1/responses", `{"model":"gen-1","input":"hi"}`, key)
	if rec.Code != 200 {
		t.Fatalf("create status = %d", rec.Code)
	}
	if _, _, ok := p.affinity.Get(key.ID, bigID); ok {
		t.Fatalf("oversized id was stored in the affinity table")
	}

	// A legitimate subsequent create still records normally (the
	// oversized id did not evict or corrupt anything).
	rec = run(t, p, http.MethodPost, "/v1/responses", `{"model":"gen-1","input":"hi"}`, key)
	if rec.Code != 200 {
		t.Fatalf("second create status = %d", rec.Code)
	}
	if b, _, ok := p.affinity.Get(key.ID, "resp_123"); !ok || b != "b1" {
		t.Fatalf("legitimate affinity lost after oversized id: ok=%v b=%q", ok, b)
	}
}

// T-T9: the affinity table's bounded-evil eviction (PLAN §21.4) must
// actually evict: a full table evicts the entry with the oldest expiry,
// expired records drop on access, and expired records are swept before a
// Put adds to an at-capacity table.
func TestAffinityEviction(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	a := newAffinity(time.Second, 2)
	a.now = func() time.Time { return now }

	// A third Put past the bound evicts the oldest (resp_1).
	a.Put("K1", "resp_1", "b1", "gen-1")
	now = now.Add(100 * time.Millisecond)
	a.Put("K1", "resp_2", "b2", "gen-1")
	now = now.Add(100 * time.Millisecond)
	a.Put("K1", "resp_3", "b1", "gen-1")
	if _, _, ok := a.Get("K1", "resp_1"); ok {
		t.Fatal("resp_1 was not evicted when the table exceeded its bound")
	}
	if _, _, ok := a.Get("K1", "resp_2"); !ok {
		t.Fatal("resp_2 was wrongly evicted")
	}

	// TTL expiry on access: after the TTL passes, a record is not found.
	now = now.Add(2 * time.Second)
	if _, _, ok := a.Get("K1", "resp_2"); ok {
		t.Fatal("resp_2 still present after TTL expiry")
	}
	if _, _, ok := a.Get("K1", "resp_3"); ok {
		t.Fatal("resp_3 still present after TTL expiry")
	}

	// Sweep-on-Put: fill the table again, let both records expire, then
	// Put — the expired entries are swept before the new record lands.
	a.Put("K1", "resp_4", "b1", "gen-1")
	now = now.Add(100 * time.Millisecond)
	a.Put("K1", "resp_5", "b2", "gen-1")
	now = now.Add(2 * time.Second)
	a.Put("K1", "resp_6", "b1", "gen-1")
	if _, _, ok := a.Get("K1", "resp_4"); ok {
		t.Fatal("expired resp_4 not swept on Put")
	}
	if _, _, ok := a.Get("K1", "resp_5"); ok {
		t.Fatal("expired resp_5 not swept on Put")
	}
	if b, _, ok := a.Get("K1", "resp_6"); !ok || b != "b1" {
		t.Fatalf("fresh Put after sweep: ok=%v b=%q", ok, b)
	}
}

// TestNullBodyNoNilMapPanic covers the T-L6 hardening: a JSON `null`
// body must never reach a nil-map write, and the dispatch must return a
// clean 400 rather than crash the process.
func TestNullBodyNoNilMapPanic(t *testing.T) {
	t.Parallel()
	f := newFakeVLLM(t, okJSON)
	p := newProxy(t, f)

	// Dispatch-level: `null` is not a JSON object; shallow-parse rejects
	// it with missing_model (400), never a nil-map panic.
	rec := run(t, p, http.MethodPost, "/v1/chat/completions", `null`, testKey())
	if rec.Code != 400 {
		t.Fatalf("null body: status = %d (want 400)", rec.Code)
	}

	// Unit-level: the body is decoded once, so the nil-map guard lives
	// in shallowParse — every later stage writes to that map, and
	// writing to a nil map panics (T-L6).
	if _, _, _, err := shallowParse([]byte("null")); !errors.Is(err, errJSON) {
		t.Fatalf("shallowParse(null): err = %v (want errJSON)", err)
	}
}

func TestResponsesStreamCapture(t *testing.T) {
	t.Parallel()
	f := newFakeVLLM(t, responsesSSE)
	p := newProxy(t, f)
	rec := run(t, p, http.MethodPost, "/v1/responses",
		`{"model":"gen-1","stream":true,"input":"hi"}`, testKey())
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	if b, _, ok := p.affinity.Get("K1", "resp_abc"); !ok || b != "b1" {
		t.Fatalf("stream capture failed: ok=%v b=%q", ok, b)
	}
}

func TestHugeSSEEventBounded(t *testing.T) {
	t.Parallel()
	f := newFakeVLLM(t, bigSSEEvent)
	p := newProxy(t, f)
	rec := run(t, p, http.MethodPost, "/v1/responses",
		`{"model":"gen-1","stream":true}`, testKey())
	// 200 is committed before the oversized event is seen; the stream is
	// truncated rather than buffered unboundedly. The fixture's many short
	// lines aggregate past maxSSEEvent, so the event bound (not the line
	// bound) is what truncates the stream (T-T7).
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	if rec.Body.Len() > maxSSEEvent+64 {
		t.Fatalf("oversized event passed through (%d bytes)", rec.Body.Len())
	}
}

// TestStreamRequestNon200StreamResponse is the X4 regression test: a
// stream:true request answered with a 2xx other than 200 must not be
// read as a stream (the body was buffered and res.Body is nil). Before
// the fix the proxy read a nil body in a spawned goroutine and killed
// the process.
func TestStreamRequestNon200StreamResponse(t *testing.T) {
	t.Parallel()
	f := newFakeVLLM(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(201)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-created","object":"chat.completion"}`))
	})
	p := newProxy(t, f)
	rec := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","stream":true,"messages":[]}`, testKey())
	if rec.Code != 201 {
		t.Fatalf("status = %d, want 201", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "chatcmpl-created") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

// panickingReader is an io.Reader whose Read always panics, used to
// prove the pump's spawned-goroutine recover containment.
type panickingReader struct{}

func (panickingReader) Read([]byte) (int, error) { panic("synthetic parser panic") }

// TestStreamIdleUsesPerBackendBound is the T-M3 regression test: the
// pump's upstream read-idle bound must come from the per-backend
// stream_idle_timeout, not the server-level default. A backend that
// sends one chunk then stalls must be terminated at the per-backend
// bound (well below the server-level value).
func TestStreamIdleUsesPerBackendBound(t *testing.T) {
	t.Parallel()
	f := newFakeVLLM(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"id":"chatcmpl-1","choices":[{"delta":{"content":"H"}}]}` + "\n\n"))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	})
	cfg := testConfig(f.server.URL)
	// Server-level bound is large; the per-backend value must govern.
	cfg.Server.StreamIdleTimeout = config.Duration(5 * time.Second)
	b := cfg.Backends["b1"]
	b.StreamIdleTimeout = config.Duration(200 * time.Millisecond)
	cfg.Backends["b1"] = b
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
	p, err := New(cfg, router, map[string]*backend.Client{"b1": client}, testsupport.DiscardLogger(), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	rec := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","stream":true,"messages":[]}`, testKey())
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("stalled stream not terminated at per-backend stream_idle_timeout: elapsed = %v (server default was 5s)", elapsed)
	}
}

// A panicking response body must produce the same sanitized streaming error as a failed read.
func TestPumpPanicContained(t *testing.T) {
	p := newProxy(t, newFakeVLLM(t, okJSON))
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gen-1","stream":true}`))
	w := httptest.NewRecorder()
	q := &Req{W: w, R: r, Key: testKey(), RequestID: "req_test", Remote: "127.0.0.1"}
	res := &backend.Result{Status: http.StatusOK, Body: io.NopCloser(panickingReader{})}
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	status, _, cls := p.pump(q, res, opChat, cancel, "b1", "gen-1", &accounting.Usage{}, false, nil)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if cls != "backend_stream_error" {
		t.Fatalf("class = %q, want backend_stream_error", cls)
	}
}

// slowStreamWriter spends longer writing each event than the upstream has
// to produce it. Only time spent reading belongs to the upstream deadline.
type slowStreamWriter struct{ *httptest.ResponseRecorder }

func (w slowStreamWriter) Write(data []byte) (int, error) {
	time.Sleep(time.Minute)
	return w.ResponseRecorder.Write(data)
}

func TestStreamReadDeadline(t *testing.T) {
	const idle = 3 * time.Second
	const event = "data: first\n\n"
	synctest.Test(t, func(t *testing.T) {
		var workers sync.WaitGroup
		defer workers.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		pr, pw := io.Pipe()
		defer pw.Close()
		workers.Go(func() {
			// HTTP transports interrupt blocked response reads on cancellation.
			<-ctx.Done()
			pw.CloseWithError(ctx.Err())
		})
		workers.Go(func() {
			io.WriteString(pw, event)
			// Partial lines must not reset the event deadline.
			for {
				time.Sleep(time.Second)
				if _, err := io.WriteString(pw, "."); err != nil {
					return
				}
			}
		})
		p := &Proxy{cfg: &config.Config{Server: config.Server{StreamIdleTimeout: config.Duration(idle)}}}
		w := slowStreamWriter{httptest.NewRecorder()}
		q := &Req{W: w, R: httptest.NewRequest(http.MethodPost, "/", nil)}
		start := time.Now()
		_, _, class := p.pump(q, &backend.Result{Body: pr}, opChat, cancel, "", "", &accounting.Usage{}, false, nil)
		if class != "backend_stream_error" || w.Body.String() != event+string(streamErrorEvent(opChat, 1)) || time.Since(start) != 2*time.Minute+idle {
			t.Fatalf("stream ended after %v with class %q and body %q", time.Since(start), class, w.Body)
		}
	})
}

// FIX-12: a live SSE stream is bounded by a cumulative emitted-byte cap
// (server.max_response_bytes, the same bound as the buffered path), so a
// backend emitting small events forever cannot stream unbounded data. On
// breach the stream terminates with backend_stream_error and only a
// bounded prefix reaches the client.
func TestStreamCumulativeBound(t *testing.T) {
	event := `data: {"id":"c","choices":[{"delta":{"content":"x"}}]}` + "\n\n"

	// Over the cap: the stream is cut off; the reader is never drained.
	pr, pw := io.Pipe()
	var sent atomic.Int64
	go func() {
		defer pw.Close()
		for range 10000 {
			sent.Add(1)
			if _, err := io.WriteString(pw, event); err != nil {
				return
			}
		}
	}()
	p := newProxy(t, newFakeVLLM(t, okJSON))
	p.cfg.Server.MaxResponseBytes = 2000
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gen-1","stream":true}`))
	w := httptest.NewRecorder()
	q := &Req{W: w, R: r, Key: testKey(), RequestID: "req_budget", Remote: "127.0.0.1"}
	res := &backend.Result{Status: http.StatusOK, Body: pr}
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	status, bytesOut, cls := p.pump(q, res, opChat, cancel, "b1", "gen-1", &accounting.Usage{}, false, nil)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if cls != "backend_stream_error" {
		t.Fatalf("class = %q, want backend_stream_error", cls)
	}
	if bytesOut > 2000 {
		t.Fatalf("emitted %d bytes, want <= 2000", bytesOut)
	}
	if sent.Load() >= 10000 {
		t.Fatalf("stream drained to completion (%d events); budget never applied", sent.Load())
	}

	// Under the cap: an ordinary stream is unaffected.
	pr2, pw2 := io.Pipe()
	go func() {
		defer pw2.Close()
		for range 3 {
			_, _ = io.WriteString(pw2, event)
		}
		_, _ = io.WriteString(pw2, `data: [DONE]`+"\n\n")
	}()
	p2 := newProxy(t, newFakeVLLM(t, okJSON))
	r2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gen-1","stream":true}`))
	w2 := httptest.NewRecorder()
	q2 := &Req{W: w2, R: r2, Key: testKey(), RequestID: "req_budget2", Remote: "127.0.0.1"}
	res2 := &backend.Result{Status: http.StatusOK, Body: pr2}
	_, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	status2, _, cls2 := p2.pump(q2, res2, opChat, cancel2, "b1", "gen-1", &accounting.Usage{}, false, nil)
	if status2 != http.StatusOK || cls2 != "ok" {
		t.Fatalf("under-cap stream: status=%d class=%q, want 200/ok", status2, cls2)
	}
}

// A stream that breaks after its headers ends in an error its endpoint's
// clients recognise, never in what reads as a complete answer; one that
// ends, or whose client left, gets nothing added.
func TestBrokenStreamTellsClient(t *testing.T) {
	const first = "data: {\"a\":1}\n\n"
	const msg = `"the response was cut off before it was complete"`
	died := errors.New("connection reset")
	for _, tc := range []struct {
		name  string
		op    operation
		err   error
		gone  bool
		want  string
		class string
	}{
		{"chat", opChat, died, false, `data: {"error":{"code":"upstream_stream_error","message":` + msg + `,"param":null,"type":"api_error"}}`, "backend_stream_error"},
		{"legacy", opLegacy, died, false, `data: {"error":{"code":"upstream_stream_error","message":` + msg + `,"param":null,"type":"api_error"}}`, "backend_stream_error"},
		{"messages", opMessages, died, false, "event: error\n" + `data: {"error":{"message":` + msg + `,"type":"api_error"},"type":"error"}`, "backend_stream_error"},
		{"responses", opResp, died, false, "event: error\n" + `data: {"code":"upstream_stream_error","error":{"code":"upstream_stream_error","message":` + msg + `,"param":null,"type":"api_error"},"message":` + msg + `,"param":null,"sequence_number":1,"type":"error"}`, "backend_stream_error"},
		{"complete", opChat, io.EOF, false, "", "ok"},
		{"client gone", opChat, context.Canceled, true, "", "client_canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newProxy(t, newFakeVLLM(t, okJSON))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			end := readerFunc(func([]byte) (int, error) {
				if tc.gone {
					cancel()
				}
				return 0, tc.err
			})
			w := httptest.NewRecorder()
			q := &Req{W: w, R: httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx), Key: testKey()}
			res := &backend.Result{Body: io.NopCloser(io.MultiReader(strings.NewReader(first), end))}
			_, n, class := p.pump(q, res, tc.op, func() {}, "b1", "gen-1", &accounting.Usage{}, false, nil)
			want := first
			if tc.want != "" {
				want += tc.want + "\n\n"
			}
			if class != tc.class || n != len(first) || w.Body.String() != want {
				t.Fatalf("class %q, %d bytes, body:\n%s\nwant:\n%s", class, n, w.Body, want)
			}
		})
	}
}

// A connection lost after the event that ends the stream took nothing from
// the answer, so the client is told of no failure.
func TestFinishedStreamThatBreaksIsWhole(t *testing.T) {
	for name, tc := range map[string]struct {
		op   operation
		last string
	}{
		"chat":       {opChat, "data: [DONE]\n\n"},
		"messages":   {opMessages, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"},
		"responses":  {opResp, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{}}\n\n"},
		"incomplete": {opResp, "data: {\"type\":\"response.incomplete\"}\n\n"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newProxy(t, newFakeVLLM(t, okJSON))
			w := httptest.NewRecorder()
			q := &Req{W: w, R: httptest.NewRequest(http.MethodPost, "/", nil), Key: testKey()}
			end := readerFunc(func([]byte) (int, error) { return 0, errors.New("connection reset") })
			res := &backend.Result{Body: io.NopCloser(io.MultiReader(strings.NewReader(tc.last), end))}
			_, _, class := p.pump(q, res, tc.op, func() {}, "b1", "gen-1", &accounting.Usage{}, false, nil)
			if w.Body.String() != tc.last || class != "backend_stream_error" {
				t.Fatalf("class %q, body:\n%s", class, w.Body)
			}
		})
	}
	// Text that names the event does not end the stream.
	if lastEvent([]byte(`{"type":"response.output_text.delta","delta":"\"response.completed\""}`)) ||
		lastEvent([]byte(`{"type":"content_block_delta","x":"message_stop"}`)) {
		t.Fatal("a delta read as the last event")
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(b []byte) (int, error) { return f(b) }

func TestStreamSuppressedUsageBudget(t *testing.T) {
	const visible = "data: answer\n\n"
	const usage = `data: {"choices":[],"usage":{"prompt_tokens":5,"total_tokens":5}}` + "\n\n"
	// An SSE comment pads each event without changing its usage data.
	padded := ":" + strings.Repeat(" ", 128*1024) + "\n" + usage
	for _, test := range []struct {
		name, stream, class string
	}{
		{"full answer and final usage", visible + usage, "ok"},
		{"excess suppressed bytes", visible + strings.Repeat(padded, maxSSEEvent/len(padded)+1), "backend_stream_error"},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := newProxy(t, newFakeVLLM(t, okJSON))
			p.cfg.Server.MaxResponseBytes = len(visible)
			w := httptest.NewRecorder()
			q := &Req{W: w, R: httptest.NewRequest(http.MethodPost, "/", nil)}
			res := &backend.Result{Body: io.NopCloser(strings.NewReader(test.stream))}
			_, cancel := context.WithCancel(t.Context())
			defer cancel()
			var got accounting.Usage
			_, n, class := p.pump(q, res, opChat, cancel, "b1", "gen-1", &got, true, nil)
			want := visible
			if test.class != "ok" {
				want += string(streamErrorEvent(opChat, 1))
			}
			if class != test.class || n != len(visible) || w.Body.String() != want || got.Total != 5 {
				t.Fatalf("class=%s bytes=%d body=%q usage=%+v", class, n, w.Body, got)
			}
		})
	}
}

// errWriteTimeout is the synthetic write error a stalled client socket
// yields once the conn write deadline fires.
var errWriteTimeout = errors.New("write tcp: i/o timeout")

// stallWriter simulates a client whose socket accepts `limit` writes and
// then fills: further writes block until the armed conn write deadline
// (stream_write_timeout) fires, then fail. When no deadline is armed the
// write blocks unboundedly (the bug the deadline exists to prevent).
type stallWriter struct {
	hdr      http.Header
	code     int
	mu       sync.Mutex
	deadline time.Time
	writes   int
	limit    int
}

func (s *stallWriter) Header() http.Header { return s.hdr }
func (s *stallWriter) WriteHeader(c int)   { s.code = c }

func (s *stallWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	if s.writes < s.limit {
		s.writes++
		s.mu.Unlock()
		return len(p), nil
	}
	dl := s.deadline
	s.mu.Unlock()
	if dl.IsZero() {
		time.Sleep(10 * time.Second) // no deadline armed: the write is unbounded
		return 0, errWriteTimeout
	}
	time.Sleep(time.Until(dl) + 10*time.Millisecond)
	return 0, errWriteTimeout
}

func (s *stallWriter) Flush() {}

// SetWriteDeadline is found by http.ResponseController via Unwrap and
// records the conn write deadline the pump arms before each event write.
func (s *stallWriter) SetWriteDeadline(t time.Time) error {
	s.mu.Lock()
	s.deadline = t
	s.mu.Unlock()
	return nil
}

func (s *stallWriter) Unwrap() http.ResponseWriter { return s }

// TestPumpClientWriteDeadlineBounded is the streaming half of T-X9 at the
// pump level: once a stalled client's socket fills, the next event write
// must block at most stream_write_timeout and then fail, which the pump
// must treat as terminal (client_write_error) while cancelling the
// upstream (PLAN §9.1, §24). It is deterministic: the stalled socket is
// a controllable writer, not kernel buffer timing.
func TestPumpClientWriteDeadlineBounded(t *testing.T) {
	t.Parallel()
	p := newProxy(t, newFakeVLLM(t, okJSON))
	p.cfg.Server.StreamWriteTimeout = config.Duration(100 * time.Millisecond)

	pr, pw := io.Pipe()
	defer pr.Close()
	go func() {
		ev := "data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"delta\":{\"content\":\"c\"}}]}\n\n"
		for range 5 {
			if _, err := pw.Write([]byte(ev)); err != nil {
				return
			}
		}
		_ = pw.Close()
	}()

	sw := &stallWriter{hdr: http.Header{}, limit: 1} // first event fits, then the socket fills
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gen-1","stream":true}`))
	q := &Req{W: sw, R: r, Key: testKey(), RequestID: "req_test", Remote: "127.0.0.1"}
	res := &backend.Result{Status: http.StatusOK, Body: pr}
	cancelled := false
	cancel := func() { cancelled = true }

	start := time.Now()
	status, bytesOut, cls := p.pump(q, res, opChat, cancel, "b1", "gen-1", &accounting.Usage{}, false, nil)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if cls != "client_write_error" {
		t.Fatalf("class = %q, want client_write_error", cls)
	}
	if !cancelled {
		t.Fatal("upstream was not cancelled after the stalled client write")
	}
	if bytesOut == 0 {
		t.Fatal("expected at least the first event to reach the client")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("stalled client write was not bounded by stream_write_timeout: elapsed = %v", elapsed)
	}
}

// slowChunk is the delivery quantum for slowWriter: perWrite is the time
// the simulated client takes to read one slowChunk of the response.
const slowChunk = 32 << 10

// slowWriter simulates a client that reads the response at a fixed rate:
// delivering a write of n bytes takes perWrite per slowChunk, and the
// write fails if the armed conn deadline has passed by delivery time (a
// fully stalled reader). FIX-19/N5: with per-chunk deadline resets, a
// slow-but-steady client completes a large body, while a fully stalled
// client is still cut off.
type slowWriter struct {
	hdr      http.Header
	code     int
	perWrite time.Duration
	mu       sync.Mutex
	body     []byte
	deadline time.Time
}

func (s *slowWriter) Header() http.Header { return s.hdr }
func (s *slowWriter) WriteHeader(c int)   { s.code = c }

func (s *slowWriter) Write(p []byte) (int, error) {
	time.Sleep(time.Duration((len(p)+slowChunk-1)/slowChunk) * s.perWrite)
	s.mu.Lock()
	dl := s.deadline
	s.mu.Unlock()
	if !dl.IsZero() && time.Now().After(dl) {
		return 0, errWriteTimeout
	}
	s.mu.Lock()
	s.body = append(s.body, p...)
	s.mu.Unlock()
	return len(p), nil
}

// SetWriteDeadline is found by http.ResponseController and records the
// conn write deadline armed before each non-stream chunk write.
func (s *slowWriter) SetWriteDeadline(t time.Time) error {
	s.mu.Lock()
	s.deadline = t
	s.mu.Unlock()
	return nil
}

// FIX-19/N5: the non-streaming client write deadline is an idle bound.
// A 256 KiB body written at 20 ms per 32 KiB chunk takes ~160 ms total —
// past a 50 ms single deadline — but must complete because the deadline
// resets per chunk; a client that takes longer than the timeout on a
// single chunk must still be cut off.
func TestNonStreamWriteDeadlineResets(t *testing.T) {
	t.Parallel()
	big := bytes.Repeat([]byte("x"), 256<<10)
	f := newFakeVLLM(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(big)
	})
	p := newProxy(t, f)
	p.cfg.Server.StreamWriteTimeout = config.Duration(50 * time.Millisecond)

	post := func(sw *slowWriter) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"gen-1","messages":[{"role":"user","content":"hi"}]}`))
		p.ChatCompletions(&Req{W: sw, R: r, Key: testKey(), RequestID: "req_t", Remote: "x"})
	}
	received := func(sw *slowWriter) int {
		t.Helper()
		sw.mu.Lock()
		defer sw.mu.Unlock()
		return len(sw.body)
	}

	t.Run("slow but steady completes", func(t *testing.T) {
		sw := &slowWriter{hdr: http.Header{}, perWrite: 20 * time.Millisecond}
		post(sw)
		if got := received(sw); got != len(big) {
			t.Fatalf("slow-but-steady client received %d of %d bytes (deadline must reset per chunk)", got, len(big))
		}
	})

	t.Run("stalled client cut off", func(t *testing.T) {
		sw := &slowWriter{hdr: http.Header{}, perWrite: 80 * time.Millisecond}
		post(sw)
		if got := received(sw); got == len(big) {
			t.Fatalf("stalled client received the full %d-byte body (write was not cut off)", len(big))
		}
	})
}

func TestBodyLimitsAndEncoding(t *testing.T) {
	t.Parallel()
	f := newFakeVLLM(t, okJSON)
	p := newProxy(t, f)

	// A normal-size body succeeds on the default-limit proxy.
	big := `{"model":"gen-1","x":"` + strings.Repeat("a", 512) + `"}`
	rec := run(t, p, http.MethodPost, "/v1/chat/completions", big, testKey())
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}

	// A tiny body limit forces 413.
	f3 := newFakeVLLM(t, okJSON)
	cfg3 := testConfig(f3.server.URL)
	cfg3.Server.MaxBodyBytes = 64
	router3, _ := routing.New(cfg3, nil)
	cl3, err := backend.New(backend.Options{
		Name: "b1", Cfg: cfg3.Backends["b1"], Transport: transportFor(cfg3.Backends["b1"].BaseURL), Network: backend.Policy{Mode: "loopback-only"},
		MaxResponseBytes: cfg3.Server.MaxResponseBytes, Log: testsupport.DiscardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	p3, _ := New(cfg3, router3, map[string]*backend.Client{"b1": cl3}, testsupport.DiscardLogger(), nil, nil, nil)
	rec = run(t, p3, http.MethodPost, "/v1/chat/completions", big, testKey())
	if rec.Code != 413 {
		t.Fatalf("oversized body: status = %d", rec.Code)
	}

	// Non-identity encoding: 415.
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gen-1"}`))
	r.Header.Set("Content-Encoding", "gzip")
	w := httptest.NewRecorder()
	p.ChatCompletions(&Req{W: w, R: r, Key: testKey(), RequestID: "req_t", Remote: "x"})
	if w.Code != 415 {
		t.Fatalf("encoding: status = %d", w.Code)
	}

	// Missing model / invalid JSON: 400.
	rec = run(t, p, http.MethodPost, "/v1/chat/completions", `{}`, testKey())
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "missing_model") {
		t.Fatalf("missing model: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = run(t, p, http.MethodPost, "/v1/chat/completions", `not-json`, testKey())
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "invalid_json") {
		t.Fatalf("bad json: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestDrainingRejectsNewInference(t *testing.T) {
	t.Parallel()
	f := newFakeVLLM(t, okJSON)
	p := newProxy(t, f)
	p.BeginDraining()
	rec := run(t, p, http.MethodPost, "/v1/chat/completions", `{"model":"gen-1"}`, testKey())
	if rec.Code != 503 {
		t.Fatalf("draining: status = %d (want 503)", rec.Code)
	}
}

// --- T-X12: byte budget reserved before the body is read ----------------

// TestBudgetWeightsAndOverload pins the weighted byte-budget semantics
// (T-X12): per-request cap, aggregate cap, and Release restoring capacity.
func TestBudgetWeightsAndOverload(t *testing.T) {
	t.Parallel()
	b := newBudget(64 * 1024 * budgetWeight)
	for i := range 16 {
		if !b.Acquire("k", 0, 4*1024) {
			t.Fatalf("acquire %d: unexpected overload", i)
		}
	}
	if b.Acquire("k", 0, 4*1024) {
		t.Fatal("aggregate overload not detected")
	}
	b.Release("k", 4*1024)
	if !b.Acquire("k", 0, 4*1024) {
		t.Fatal("release did not restore budget capacity")
	}
	if b.Acquire("k", 0, 128*1024) {
		t.Fatal("per-request cap not enforced (bodyBytes > total/budgetWeight)")
	}
}

// panicReader fails the test if the body is ever read.
type panicReader struct{}

func (panicReader) Read([]byte) (int, error) {
	panic("body was read despite the budget rejecting the request")
}

// TestBodyBudgetRejectsBeforeRead is the T-X12 regression test: a request
// whose known body size cannot fit the budget must receive a clean 503
// before a single body byte is read or decoded, and must never reach the
// backend.
func TestBodyBudgetRejectsBeforeRead(t *testing.T) {
	t.Parallel()
	f := newFakeVLLM(t, okJSON)
	p := newProxy(t, f) // MaxBufferedRequestBytes=1MiB × 8 inflight → per-request cap 512KiB

	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r.ContentLength = 1 << 20 // 1 MiB: over the 512 KiB per-request budget cap
	r.Body = io.NopCloser(panicReader{})
	w := httptest.NewRecorder()
	p.ChatCompletions(&Req{W: w, R: r, Key: testKey(), RequestID: "req_t", Remote: "x"})

	if w.Code != 503 {
		t.Fatalf("status = %d (want 503)", w.Code)
	}
	if !strings.Contains(w.Body.String(), "server_overloaded") {
		t.Fatalf("body = %q", w.Body.String())
	}
	if f.lastPath != "" {
		t.Fatalf("backend saw request (path %q) despite budget rejection", f.lastPath)
	}
}

// blockingReader holds its first Read until release is closed, then
// serves data. ContentLength is unknown for an arbitrary io.Reader, so a
// request built on it is chunked (FIX-15).
type blockingReader struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	data    []byte
}

func (b *blockingReader) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	if len(b.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, b.data)
	b.data = b.data[n:]
	return n, nil
}

// FIX-15 / PLAN §12.1: an unknown-length (chunked) body must reserve the
// worst case (max_body_bytes) up front, so a body that cannot fit the
// budget is rejected before the read and the concurrent budget is
// unavailable to other requests while a chunked body is being read.
func TestChunkedBodyBudgetReservedBeforeRead(t *testing.T) {
	t.Parallel()

	t.Run("rejected before the full read", func(t *testing.T) {
		f := newFakeVLLM(t, okJSON)
		p := newProxy(t, f) // total=8MiB → per-request cap 512KiB; maxBody=1MiB
		// A chunked body reserves max_body_bytes = 1MiB (16 MiB weighted)
		// up front, which exceeds the 8 MiB budget: rejected with a clean
		// 503 before a single byte is read (the reader would panic).
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", panicReader{})
		w := httptest.NewRecorder()
		p.ChatCompletions(&Req{W: w, R: r, Key: testKey(), RequestID: "req_t", Remote: "x"})
		if w.Code != 503 {
			t.Fatalf("status = %d (want 503)", w.Code)
		}
		if !strings.Contains(w.Body.String(), "server_overloaded") {
			t.Fatalf("body = %q", w.Body.String())
		}
		if f.lastPath != "" {
			t.Fatalf("backend saw request (path %q) despite budget rejection", f.lastPath)
		}
	})

	t.Run("budget unavailable during the read", func(t *testing.T) {
		f := newFakeVLLM(t, okJSON)
		p := newProxy(t, f)
		// 16 MiB weighted total; maxBody=1MiB reserves the whole budget, so
		// while a chunked body is being read no other request can acquire.
		p.budget = newBudget(16 << 20)
		p.cfg.Server.MaxBodyBytes = 1 << 20

		br := &blockingReader{
			entered: make(chan struct{}),
			release: make(chan struct{}),
			data:    []byte(`{"model":"gen-1","messages":[{"role":"user","content":"hi"}]}`),
		}
		r1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", br)
		w1 := httptest.NewRecorder()
		done1 := make(chan struct{})
		go func() {
			defer close(done1)
			p.ChatCompletions(&Req{W: w1, R: r1, Key: testKey(), RequestID: "req_a", Remote: "x"})
		}()
		select {
		case <-br.entered:
			// Now inside the body read with the full budget held.
		case <-time.After(3 * time.Second):
			t.Fatal("first request never entered the body read")
		}

		// A known-size request that would fit an idle budget must 503 while
		// the chunked read holds the reservation.
		w2 := run(t, p, http.MethodPost, "/v1/chat/completions",
			`{"model":"gen-1","messages":[{"role":"user","content":"hi"}]}`, testKey())
		if w2.Code != 503 {
			t.Fatalf("second request during chunked read: %d (want 503)", w2.Code)
		}

		close(br.release)
		select {
		case <-done1:
		case <-time.After(3 * time.Second):
			t.Fatal("first request never completed after the read was released")
		}
		if w1.Code != 200 {
			t.Fatalf("first request: %d (want 200)", w1.Code)
		}
	})
}

// TestManyShortKeysBodyRejected reproduces the T-X12 finding: a body of
// many short keys (whose decode+re-encode peaks at ~13× body) is rejected
// by the pre-read budget with a clean 503 before the costly decode, and
// never reaches the backend.
func TestManyShortKeysBodyRejected(t *testing.T) {
	t.Parallel()
	f := newFakeVLLM(t, okJSON)
	p := newProxy(t, f)

	var b strings.Builder
	b.WriteString(`{"model":"gen-1","messages":[{"role":"user","content":"x"}]`)
	for i := range 60000 {
		fmt.Fprintf(&b, ",\"k%d\":%d", i, i)
	}
	b.WriteString("}")
	body := b.String()
	if len(body) < 512*1024 {
		t.Fatalf("test body too small (%d); budget cap is 512 KiB", len(body))
	}
	if len(body) > p.cfg.Server.MaxBodyBytes {
		t.Fatalf("test body (%d) exceeds MaxBodyBytes (%d)", len(body), p.cfg.Server.MaxBodyBytes)
	}

	rec := run(t, p, http.MethodPost, "/v1/chat/completions", body, testKey())
	if rec.Code != 503 {
		t.Fatalf("status = %d (want 503); backend path=%q", rec.Code, f.lastPath)
	}
	if !strings.Contains(rec.Body.String(), "server_overloaded") {
		t.Fatalf("body = %q", rec.Body.String())
	}
	if f.lastPath != "" {
		t.Fatal("many-short-keys body reached the backend")
	}
}

// T-A1: a pinned affinity backend skips routing, so the pin is bound to
// the public model the response was created under. A continuation must
// name that model, and a retrieve/cancel must still be allowed it —
// otherwise a key could run one model on another's ACL and output cap,
// or keep reaching a model revoked since the entry was made.
func TestAffinityPinBoundToModel(t *testing.T) {
	t.Parallel()
	var n1, n2 atomic.Int64
	f1 := newFakeVLLM(t, func(w http.ResponseWriter, r *http.Request) {
		n1.Add(1)
		responsesJSON(w, r)
	})
	f2 := newFakeVLLM(t, func(w http.ResponseWriter, r *http.Request) {
		n2.Add(1)
		responsesJSON(w, r)
	})

	cfg := testConfig(f1.server.URL)
	b2 := cfg.Backends["b1"]
	b2.BaseURL = f2.server.URL
	b2.UpstreamModel = "Upstream/Model2"
	cfg.Backends["b2"] = b2
	cfg.Models["gen-2"] = config.Model{
		Type:     "generation",
		Strategy: "single",
		Backends: []config.BackendRef{{Name: "b2"}},
	}
	router, err := routing.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	clients := map[string]*backend.Client{}
	for _, name := range []string{"b1", "b2"} {
		c, err := backend.New(backend.Options{
			Name: name,
			Cfg:  cfg.Backends[name], Transport: transportFor(cfg.Backends[name].BaseURL),
			Network:          backend.Policy{Mode: "loopback-only"},
			MaxResponseBytes: cfg.Server.MaxResponseBytes,
			Log:              testsupport.DiscardLogger(),
		})
		if err != nil {
			t.Fatal(err)
		}
		clients[name] = c
	}
	p, err := New(cfg, router, clients, testsupport.DiscardLogger(), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	key := testKey("gen-1", "gen-2")

	// Create on gen-1 pins resp_123 to b1.
	if rec := run(t, p, http.MethodPost, "/v1/responses", `{"model":"gen-1","input":"hi"}`, key); rec.Code != 200 {
		t.Fatalf("create status = %d", rec.Code)
	}
	if n1.Load() != 1 {
		t.Fatalf("create did not reach b1 (n1=%d)", n1.Load())
	}

	// Continuing under gen-2 must not borrow gen-1's pinned backend,
	// even though the key is allowed both models.
	rec := run(t, p, http.MethodPost, "/v1/responses",
		`{"model":"gen-2","previous_response_id":"resp_123","input":"hi"}`, key)
	if rec.Code != 404 {
		t.Fatalf("cross-model continuation: status = %d, want 404", rec.Code)
	}
	if n1.Load() != 1 {
		t.Fatal("cross-model continuation reached gen-1's backend under gen-2's ACL and cap")
	}
	if n2.Load() != 0 {
		t.Fatal("cross-model continuation was forwarded at all")
	}

	// The same model continues normally.
	if rec := run(t, p, http.MethodPost, "/v1/responses",
		`{"model":"gen-1","previous_response_id":"resp_123","input":"hi"}`, key); rec.Code != 200 {
		t.Fatalf("same-model continuation: status = %d, want 200", rec.Code)
	}
	if n1.Load() != 2 {
		t.Fatalf("same-model continuation did not reach b1 (n1=%d)", n1.Load())
	}

	// Affinity entries outlive a reload: once gen-1 is revoked from the
	// key, its responses are no longer retrievable or cancellable.
	revoked := &auth.Key{ID: "K1", Name: "t", Enabled: true, Models: []string{"gen-2"}}
	if rec := run(t, p, http.MethodGet, "/v1/responses/resp_123", "", revoked); rec.Code != 404 {
		t.Fatalf("retrieve after revocation: status = %d, want 404", rec.Code)
	}
	if rec := run(t, p, http.MethodPost, "/v1/responses/resp_123/cancel", "", revoked); rec.Code != 404 {
		t.Fatalf("cancel after revocation: status = %d, want 404", rec.Code)
	}
	if n1.Load() != 2 {
		t.Fatal("a revoked model was reached through a stale affinity record")
	}
}

// Ensure the context-cancellation path compiles and is referenced.
var _ = context.Canceled

// The request log's endpoint field identifies the route, not the
// request. The response-ID operations used to mutate the operation's
// path in place, and the deferred logger reads it, so a retrieve logged
// "GET /v1/responses/resp_123" — turning a fixed enum into
// high-cardinality client input and breaking aggregation by endpoint.
func TestLogEndpointExcludesResponseID(t *testing.T) {
	t.Parallel()
	f := newFakeVLLM(t, responsesJSON)
	var buf bytes.Buffer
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
	p, err := New(cfg, router, map[string]*backend.Client{"b1": client},
		slog.New(slog.NewJSONHandler(&buf, nil)), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	key := testKey()

	// Create, so the retrieve below has an affinity entry to resolve.
	if rec := run(t, p, http.MethodPost, "/v1/responses", `{"model":"gen-1","input":"hi"}`, key); rec.Code != 200 {
		t.Fatalf("create status = %d", rec.Code)
	}
	if rec := run(t, p, http.MethodGet, "/v1/responses/resp_123", "", key); rec.Code != 200 {
		t.Fatalf("retrieve status = %d", rec.Code)
	}

	if strings.Contains(buf.String(), "resp_123") {
		t.Fatalf("the response ID reached the request log:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), `"endpoint":"GET /v1/responses"`) {
		t.Fatalf("endpoint is not the route template:\n%s", buf.String())
	}
}

// Constraint: exactly one canonicalizing encode of the request body must
// survive the single-decode refactor. A duplicate "model" key decodes
// last-wins, and the re-encode must collapse it to one key — forwarding
// the client's bytes verbatim would let a backend resolve a second model
// the ACL never checked.
func TestDuplicateModelKeyCollapsed(t *testing.T) {
	t.Parallel()
	f := newFakeVLLM(t, okJSON)
	p := newProxy(t, f)

	rec := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","stream":false,"model":"gen-1","messages":[]}`, testKey())
	if rec.Code != 200 {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if n := bytes.Count(f.lastBody, []byte(`"model"`)); n != 1 {
		t.Fatalf("backend body carries %d model keys, want exactly 1: %s", n, f.lastBody)
	}
	if f.lastModel != "Upstream/Model" {
		t.Fatalf("upstream model = %q, want the rewritten one", f.lastModel)
	}
}

func TestStreamReaderDoesNotLeak(t *testing.T) {
	settle := func() int {
		// Give abandoned readers a chance to unwind before counting.
		for range 50 {
			runtime.Gosched()
			time.Sleep(2 * time.Millisecond)
		}
		return runtime.NumGoroutine()
	}

	t.Run("idle timeout", func(t *testing.T) {
		release := make(chan struct{})
		f := newFakeVLLM(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"a\":1}\n\n"))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-release // stall past the idle bound
		})
		cfg := testConfig(f.server.URL)
		cfg.Server.StreamIdleTimeout = config.Duration(30 * time.Millisecond)
		be := cfg.Backends["b1"]
		be.StreamIdleTimeout = config.Duration(30 * time.Millisecond)
		cfg.Backends["b1"] = be
		p := newProxyCfg(t, cfg)

		const streams = 12
		before := settle()
		for range streams {
			if rec := run(t, p, http.MethodPost, "/v1/chat/completions",
				`{"model":"gen-1","stream":true}`, testKey()); rec.Code != 200 {
				t.Fatalf("status = %d", rec.Code)
			}
		}
		close(release)
		after := settle()
		if after-before >= streams {
			t.Fatalf("goroutines %d -> %d across %d timed-out streams: the reader leaks per stream",
				before, after, streams)
		}
	})

	t.Run("clean eof", func(t *testing.T) {
		f := newFakeVLLM(t, chatSSE)
		p := newProxy(t, f)
		stream := func(n int) {
			for range n {
				if rec := run(t, p, http.MethodPost, "/v1/chat/completions",
					`{"model":"gen-1","stream":true}`, testKey()); rec.Code != 200 {
					t.Fatalf("status = %d", rec.Code)
				}
			}
		}
		// Warm up first: the transport and the test server keep idle
		// connection goroutines, which are not per-stream. A leaked
		// reader would grow with the number of streams, so compare two
		// equal batches rather than against a cold baseline.
		stream(20)
		before := settle()
		stream(40)
		after := settle()
		if after > before+2 {
			t.Fatalf("goroutines %d -> %d across 40 more streams: readers leak per stream", before, after)
		}
	})
}

// TestMessagesReachTheBackendByteIdentical pins the half of the chat
// template incident that belongs to this proxy.
//
// A backend's chat template can reject a request on the exact shape of
// the message list — Qwen's requires a single leading system message,
// and the reported failure was a later system reminder appended by the
// client. Whatever a proxy in the path does to that list, it must not be
// the cause: the shallow parse re-encodes the body from a map, and a
// map that decoded messages into anything but raw bytes would reorder
// keys, restyle numbers, or re-escape strings, changing what the
// template sees while every field still looks present.
func TestMessagesReachTheBackendByteIdentical(t *testing.T) {
	t.Parallel()
	f := newFakeVLLM(t, okJSON)
	p := newProxy(t, f)

	// Key order inside each message is deliberately not alphabetical,
	// and the content carries escapes and non-ASCII: all of it survives
	// only if these bytes are never decoded and re-encoded.
	const messages = `[{"content":"Du er en hjelpsom assistent.","role":"system"},` +
		`{"role":"user","content":"hei å \"sitat\"\n\tlinje"},` +
		`{"content":"<system-reminder>later</system-reminder>","role":"system"}]`

	w := run(t, p, http.MethodPost, "/v1/chat/completions",
		`{"model":"gen-1","messages":`+messages+`,"temperature":0.10}`, testKey())
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}

	f.mu.Lock()
	got := f.lastBody
	f.mu.Unlock()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(got, &fields); err != nil {
		t.Fatalf("outbound body is not a JSON object: %v", err)
	}
	if string(fields["messages"]) != messages {
		t.Fatalf("messages were rewritten in transit:\n sent %s\n got  %s", messages, fields["messages"])
	}
	// The one field the proxy is allowed to change, still changed.
	if string(fields["model"]) != `"Upstream/Model"` {
		t.Fatalf("model = %s, want the rewritten upstream name", fields["model"])
	}
	// A number the proxy does not touch keeps the client's own spelling.
	if string(fields["temperature"]) != "0.10" {
		t.Fatalf("temperature = %s, want the verbatim 0.10", fields["temperature"])
	}
}

// S1 (SECURITY_REVIEW_2026-12-01): the body reservation is released once
// the backend has answered, so a long stream does not keep other
// requests out of the byte budget.
func TestBodyBudgetReleasedOnResponse(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	streaming := make(chan struct{})
	var once sync.Once
	f := newFakeVLLM(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if !strings.Contains(r.URL.Path, "chat") {
			okJSON(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"a\":1}\n\n"))
		w.(http.Flusher).Flush()
		first := false
		once.Do(func() { first = true; close(streaming) })
		if first {
			<-release
		}
	})
	p := newProxy(t, f)
	body := `{"model":"gen-1","stream":true}`
	// Room for exactly one such body.
	p.budget = newBudget(int64(len(body)) * budgetWeight)

	done := make(chan struct{})
	go func() {
		defer close(done)
		run(t, p, http.MethodPost, "/v1/chat/completions", body, testKey())
	}()
	select {
	case <-streaming:
	case <-time.After(3 * time.Second):
		t.Fatal("stream never started")
	}
	// The first request is mid-stream; its body is no longer needed. The
	// backend flushes before the proxy has read the headers, so allow the
	// release a moment, bounded well under the stream's lifetime.
	for deadline := time.Now().Add(2 * time.Second); ; {
		p.budget.mu.Lock()
		used := p.budget.used
		p.budget.mu.Unlock()
		if used == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("reservation of %d bytes still held while the response streams", used)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if rec := run(t, p, http.MethodPost, "/v1/chat/completions", body, &auth.Key{ID: "K2", Name: "u", Enabled: true, Models: []string{"gen-1"}}); rec.Code == 503 {
		t.Fatalf("second request refused (%d) while the first streamed: reservation still held", rec.Code)
	}
	close(release)
	<-done
}

// The transport owns each request body until Close, even when a retry or a
// successful response has already returned to the proxy.
func TestRequestBudgetFollowsAsynchronousUploadCloses(t *testing.T) {
	const payload = `{"model":"gen-1"}`
	cfg := testConfig("http://127.0.0.1:1")
	cfg.Retry.MaxAttempts = 2
	p := newProxyCfg(t, cfg)
	var bodies []io.ReadCloser
	var attempts int
	var afterHeaders func() (io.ReadCloser, error)
	client, err := backend.New(backend.Options{
		Name: "b1", Cfg: cfg.Backends["b1"], Network: backend.Policy{Mode: "loopback-only"},
		MaxResponseBytes: cfg.Server.MaxResponseBytes,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet {
				if r.Body != http.NoBody || r.ContentLength != 0 {
					t.Errorf("empty request body %T, content length %d", r.Body, r.ContentLength)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			}
			attempts++
			bodies = append(bodies, r.Body)
			status := http.StatusServiceUnavailable
			if attempts == 2 {
				status = http.StatusOK
				rewind, err := r.GetBody()
				if err != nil {
					t.Fatal(err)
				}
				raw, err := io.ReadAll(rewind)
				if err != nil || int64(len(raw)) != r.ContentLength || !bytes.Contains(raw, []byte("Upstream/Model")) {
					t.Fatalf("rewind body %q, content length %d, error %v", raw, r.ContentLength, err)
				}
				bodies = append(bodies, rewind)
				afterHeaders = r.GetBody
			}
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	p.clients["b1"] = client
	if w := run(t, p, http.MethodPost, "/v1/chat/completions", payload, testKey()); w.Code != 200 || attempts != 2 {
		t.Fatalf("status %d, attempts %d", w.Code, attempts)
	}
	if _, err := afterHeaders(); err == nil {
		t.Fatal("completed transport call retained its rewind source")
	}
	if raw, err := io.ReadAll(bodies[0]); err != nil || !bytes.Contains(raw, []byte("Upstream/Model")) {
		t.Fatalf("late read of first attempt: body %q, error %v", raw, err)
	}
	// Finish the successful attempt and its rewind before the failed upload.
	for i, body := range slices.Backward(bodies) {
		if got := p.budget.used; got != int64(len(payload))*budgetWeight {
			t.Fatalf("before closing upload %d: budget = %d", i, got)
		}
		var closed sync.WaitGroup
		for range 2 {
			closed.Go(func() { _ = body.Close() })
		}
		closed.Wait()
	}
	if got := p.budget.used; got != 0 {
		t.Fatalf("after all uploads closed: budget = %d", got)
	}
	key := testKey()
	p.affinity.Put(key.ID, "resp-1", "b1", "gen-1")
	if w := run(t, p, http.MethodGet, "/v1/responses/resp-1", "", key); w.Code != http.StatusOK {
		t.Fatalf("empty request status %d", w.Code)
	}
}

// S1: one key cannot hold more than its concurrency share of the budget.
func TestBodyBudgetKeyShare(t *testing.T) {
	t.Parallel()
	if got := keyShare(1<<30, 1<<20, 8, 64); got != 1<<27 {
		t.Fatalf("keyShare(1GiB, 1MiB, 8, 64) = %d, want 128MiB", got)
	}
	if keyShare(1<<30, 1<<20, 0, 64) != 0 || keyShare(1<<30, 1<<20, 64, 64) != 0 {
		t.Fatal("an unbounded key, or one allowed every slot, must get the whole budget")
	}
	// One slot of 64 is 16MiB, less than a 4MiB body at 16x: the share
	// rises to one full body so the key can still send it.
	if got := keyShare(1<<30, 4<<20, 1, 64); got != 4<<20*budgetWeight {
		t.Fatalf("keyShare(1GiB, 4MiB, 1, 64) = %d, want one weighted max body", got)
	}
	b := newBudget(64 * budgetWeight)
	share := keyShare(b.total, 1, 1, 4) // a quarter
	if !b.Acquire("a", share, 16) {
		t.Fatal("first acquire within the share refused")
	}
	if b.Acquire("a", share, 1) {
		t.Fatal("key exceeded its share")
	}
	if !b.Acquire("b", share, 16) {
		t.Fatal("another key was refused while budget remained")
	}
	b.Release("a", 16)
	if !b.Acquire("a", share, 16) {
		t.Fatal("release did not restore the key's share")
	}
}
