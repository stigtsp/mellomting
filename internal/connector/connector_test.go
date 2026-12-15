package connector_test

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"mellomting/internal/accounting"
	"mellomting/internal/auth"
	"mellomting/internal/backend"
	"mellomting/internal/config"
	"mellomting/internal/connector"
	"mellomting/internal/httpapi"
	"mellomting/internal/proxy"
	"mellomting/internal/routing"
	"mellomting/internal/testsupport"
)

// edge is an in-process Mellomting edge with connectors enabled and no
// configured models, on a real TCP listener (attach needs a hijackable
// connection).
type edge struct {
	url      *url.URL
	router   *routing.Router
	registry *connector.Registry
	api      *httpapi.Server
	active   sync.Map // key ID -> false when deactivated
	keys     map[string]string
	users    *auth.UsersFile
	pepper   []byte
}

// edgeOptions vary the test edge: extra YAML (static servers and models,
// server limits) and whether the connector path is wired at all.
type edgeOptions struct {
	extraYAML        string
	noConnectors     bool
	maxResponseBytes int
	maxInflight      int
	log              *slog.Logger
}

// fakeBackend is an OpenAI-shaped inference server advertising ids. Chat
// completions echo the model they were asked for, so a test can check
// the upstream name the edge rewrote.
func fakeBackend(t *testing.T, ids ...string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			data := make([]map[string]string, 0, len(ids))
			for _, id := range ids {
				data = append(data, map[string]string{"id": id, "object": "model"})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
		case "/v1/messages", "/v1/messages/count_tokens":
			var req struct {
				Model string `json:"model"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || r.Header.Get("Authorization") != "" || r.URL.RawQuery != "beta=true" {
				http.Error(w, "invalid relay", 400)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v1/messages/count_tokens" {
				fmt.Fprint(w, `{"input_tokens":5}`)
				return
			}
			fmt.Fprintf(w, `{"type":"message","model":%q,"usage":{"input_tokens":5,"output_tokens":1}}`, req.Model)
		case "/v1/chat/completions":
			if r.Header.Get("Authorization") != "" {
				http.Error(w, "credential leaked to backend", http.StatusBadRequest)
				return
			}
			if r.Header.Get(backend.AffinityHeader) != "" {
				http.Error(w, "edge session token leaked to backend", http.StatusBadRequest)
				return
			}
			var req struct {
				Model  string `json:"model"`
				Stream bool   `json:"stream"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				for i := range 3 {
					fmt.Fprintf(w, "data: {\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"t%d\"}}]}\n\n", req.Model, i)
					w.(http.Flusher).Flush()
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"c1","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"hello from %s"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`, req.Model, req.Model)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

// newEdge builds the edge. keys maps key names to their users-file
// record (ID, secret hash and name are filled in); the raw keys are
// returned in edge.keys.
func newEdge(t *testing.T, connectors config.Connectors, keys map[string]auth.Key) *edge {
	t.Helper()
	return newEdgeWith(t, connectors, keys, edgeOptions{})
}

func newEdgeWith(t *testing.T, connectors config.Connectors, keys map[string]auth.Key, opts edgeOptions) *edge {
	t.Helper()
	dir := t.TempDir()
	if connectors.MaxAttachments == 0 {
		connectors.MaxAttachments = 16
	}
	if connectors.MaxAttachmentsPerKey == 0 {
		connectors.MaxAttachmentsPerKey = connectors.MaxAttachments
	}
	cfg, err := config.Parse(fmt.Appendf(nil, `version: 1
server:
  listen: {network: tcp, address: "127.0.0.1:0"}
  max_response_bytes: %d
  max_inflight_requests: %d
auth:
  users_file: %s/users.yaml
  pepper_file: %s/auth.pepper
connectors:
  enabled: true
  max_attachments: %d
  max_attachments_per_key: %d
  max_models: %d
  max_concurrency: %d
%s`, cmp.Or(opts.maxResponseBytes, 16<<20), cmp.Or(opts.maxInflight, 64), dir, dir,
		connectors.MaxAttachments, connectors.MaxAttachmentsPerKey, cmp.Or(connectors.MaxModels, 16), cmp.Or(connectors.MaxConcurrency, 8), opts.extraYAML))
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	pepper := []byte("0123456789abcdef0123456789abcdef")
	uf := &auth.UsersFile{Version: 1}
	raw := make(map[string]string, len(keys))
	for name, k := range keys {
		key, id, err := auth.Generate(name)
		if err != nil {
			t.Fatal(err)
		}
		k.ID, k.Name, k.Enabled = id, name, true
		k.SecretHash = auth.FormatHashValue(auth.Hash(pepper, key))
		uf.Keys = append(uf.Keys, k)
		raw[name] = key
	}
	store, err := auth.NewStore(uf, pepper)
	if err != nil {
		t.Fatal(err)
	}

	e := &edge{keys: raw, users: uf, pepper: pepper}
	log := cmp.Or(opts.log, testsupport.DiscardLogger())
	clients := map[string]*backend.Client{}
	for name, b := range cfg.Backends {
		c, err := backend.New(backend.Options{Name: name, Cfg: b, Network: backend.Policy{Mode: "loopback-only"},
			MaxResponseBytes: cfg.Server.MaxResponseBytes, Log: log})
		if err != nil {
			t.Fatal(err)
		}
		clients[name] = c
	}
	e.router, err = routing.New(cfg, func(name string) routing.Load {
		if c, ok := clients[name]; ok {
			return routing.Load{Inflight: c.Inflight()}
		}
		return e.registry.Load(name)
	})
	if err != nil {
		t.Fatal(err)
	}
	prox, err := proxy.New(cfg, e.router, clients, log, accounting.NewQuota(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	prox.EnableSessionAffinity([]byte("test-session-key"))
	api := httpapi.New(cfg, log, store, e.router, prox)
	e.api = api
	e.registry = connector.NewRegistry(cfg.Connectors, e.router, cfg.Server.MaxResponseBytes, log)
	e.registry.SetActive(func(k *auth.Key) bool {
		if v, ok := e.active.Load(k.ID); ok && !v.(bool) {
			return false
		}
		return api.KeyActive(k)
	})
	if !opts.noConnectors {
		prox.SetConnectors(e.registry)
		api.SetConnectors(e.registry)
	}

	ts := httptest.NewServer(api.Handler())
	t.Cleanup(func() { e.registry.Close(); ts.Close() })
	e.url, _ = url.Parse(ts.URL)
	return e
}

// instance is a stable instance ID per backend URL, as a real connector
// derives one from its seed.
func (e *edge) instance(backendURL string) string {
	sum := sha256.Sum256([]byte(backendURL))
	return hex.EncodeToString(sum[:16])
}

// runConnector attaches backend to the edge with the named key until the
// test ends or the returned cancel is called.
func (e *edge) runConnector(t *testing.T, keyName, backendURL string) context.CancelFunc {
	t.Helper()
	return e.runConnectorVia(t, keyName, backendURL, e.url)
}

// runConnectorVia is runConnector with the connector dialing edgeURL, e.g. a relay
// in front of the edge. Cleanup waits for the connector to stop completely.
func (e *edge) runConnectorVia(t *testing.T, keyName, backendURL string, edgeURL *url.URL) context.CancelFunc {
	t.Helper()
	b, _ := url.Parse(backendURL)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		connector.Run(ctx, connector.Options{Edge: edgeURL, Key: e.keys[keyName], Backend: b, Instance: e.instance(backendURL), Log: testsupport.DiscardLogger()})
	}()
	t.Cleanup(func() { cancel(); <-done })
	return cancel
}

func (e *edge) do(t *testing.T, method, path, keyName, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, e.url.String()+path, strings.NewReader(body))
	if keyName != "" {
		req.Header.Set("Authorization", "Bearer "+e.keys[keyName])
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func chat(model string, stream bool) string {
	return fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}],"stream":%t}`, model, stream)
}

func TestConnectorAttachServesNamespacedModels(t *testing.T) {
	e := newEdge(t, config.Connectors{}, map[string]auth.Key{
		"gpu":   {Connector: "lab"},
		"alice": {Models: []string{"lab/*"}},
		"carol": {Models: []string{"other/*"}},
	})
	be := fakeBackend(t, "m1", "org/m2")
	e.runConnector(t, "gpu", be.URL)
	waitFor(t, "models to register", func() bool { return e.router.Has("lab/m1") && e.router.Has("lab/org/m2") })

	// The namespace comes from the key: the bare names are not routable.
	if e.router.Has("m1") {
		t.Fatal("advertised name registered without the key's namespace")
	}

	code, body := e.do(t, "GET", "/v1/models", "alice", "")
	if code != 200 || !strings.Contains(body, `"lab/m1"`) || !strings.Contains(body, `"lab/org/m2"`) {
		t.Fatalf("models for alice: %d %s", code, body)
	}
	code, body = e.do(t, "GET", "/v1/models", "carol", "")
	if code != 200 || strings.Contains(body, "lab/") {
		t.Fatalf("models for carol must not list lab/: %d %s", code, body)
	}

	// Non-stream: the edge rewrites the public name to the upstream id.
	code, body = e.do(t, "POST", "/v1/chat/completions", "alice", chat("lab/org/m2", false))
	if code != 200 || !strings.Contains(body, "hello from org/m2") {
		t.Fatalf("chat: %d %s", code, body)
	}
	// Stream: every event and the terminator arrive.
	code, body = e.do(t, "POST", "/v1/chat/completions", "alice", chat("lab/m1", true))
	if code != 200 || strings.Count(body, "data: ") != 4 || !strings.Contains(body, "[DONE]") {
		t.Fatalf("stream: %d %q", code, body)
	}
	// ACL: carol may not use lab/ models; unknown and denied read alike.
	if code, _ := e.do(t, "POST", "/v1/chat/completions", "carol", chat("lab/m1", false)); code != 404 {
		t.Fatalf("carol chat: got %d, want 404", code)
	}
}

func TestConnectorMessages(t *testing.T) {
	e := newEdge(t, config.Connectors{}, map[string]auth.Key{
		"gpu":   {Connector: "lab"},
		"alice": {Models: []string{"lab/*"}},
	})
	be := fakeBackend(t, "coder")
	e.runConnector(t, "gpu", be.URL)
	waitFor(t, "model to register", func() bool { return e.router.Has("lab/coder") })
	for path, want := range map[string]string{
		"/v1/messages?beta=true":              `"model":"coder"`,
		"/v1/messages/count_tokens?beta=true": `{"input_tokens":5}`,
	} {
		code, body := e.do(t, "POST", path, "alice", chat("lab/coder", false))
		if code != 200 || !strings.Contains(body, want) {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
}

func TestConnectorKeyIsolation(t *testing.T) {
	e := newEdge(t, config.Connectors{}, map[string]auth.Key{
		"gpu":   {Connector: "lab"},
		"alice": {Models: []string{"*"}},
	})
	e.runConnector(t, "gpu", fakeBackend(t, "m1").URL)
	waitFor(t, "model to register", func() bool { return e.router.Has("lab/m1") })

	// A connector key does nothing but attach.
	for _, path := range []string{"/v1/models", "/v1/chat/completions"} {
		method, body := "GET", ""
		if path != "/v1/models" {
			method, body = "POST", chat("lab/m1", false)
		}
		if code, _ := e.do(t, method, path, "gpu", body); code != 401 {
			t.Errorf("connector key on %s: got %d, want 401", path, code)
		}
	}
	// A client key, even an all-models one, cannot attach.
	if code := attachStatus(t, e, e.keys["alice"]); code != 401 {
		t.Errorf("client key attach: got %d, want 401", code)
	}
	if code := attachStatus(t, e, ""); code != 401 {
		t.Errorf("anonymous attach: got %d, want 401", code)
	}
	// Without the upgrade headers the connector key gets 426.
	if code, _ := e.do(t, "GET", connector.AttachPath, "gpu", ""); code != http.StatusUpgradeRequired {
		t.Errorf("attach without upgrade: got %d, want 426", code)
	}
}

// attachStatus performs the attach handshake with key and returns the
// response status.
func attachStatus(t *testing.T, e *edge, key string) int {
	t.Helper()
	conn, err := net.Dial("tcp", e.url.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	req, _ := http.NewRequest("GET", e.url.String()+connector.AttachPath, nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", connector.UpgradeProtocol)
	if err := req.Write(conn); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode
}

func TestConnectorDetachRemovesModels(t *testing.T) {
	e := newEdge(t, config.Connectors{}, map[string]auth.Key{
		"gpu":   {Connector: "lab"},
		"alice": {Models: []string{"lab/*"}},
	})
	stop := e.runConnector(t, "gpu", fakeBackend(t, "m1").URL)
	waitFor(t, "model to register", func() bool { return e.router.Has("lab/m1") })
	stop()
	waitFor(t, "model to leave", func() bool { return !e.router.Has("lab/m1") })
	if code, _ := e.do(t, "POST", "/v1/chat/completions", "alice", chat("lab/m1", false)); code != 404 {
		t.Fatalf("chat after detach: got %d, want 404", code)
	}
}

func TestConnectorKeyDeactivationDetaches(t *testing.T) {
	e := newEdge(t, config.Connectors{}, map[string]auth.Key{"gpu": {Connector: "lab"}})
	e.runConnector(t, "gpu", fakeBackend(t, "m1").URL)
	waitFor(t, "model to register", func() bool { return e.router.Has("lab/m1") })

	parsed, err := auth.Parse(e.keys["gpu"])
	if err != nil {
		t.Fatal(err)
	}
	e.active.Store(parsed.ID, false)
	e.registry.CheckKeys()
	waitFor(t, "model to leave", func() bool { return !e.router.Has("lab/m1") })
}

func TestConnectorReplicasShareAModel(t *testing.T) {
	e := newEdge(t, config.Connectors{}, map[string]auth.Key{
		"gpu":   {Connector: "lab"},
		"alice": {Models: []string{"lab/*"}},
	})
	e.runConnector(t, "gpu", fakeBackend(t, "m1").URL)
	e.runConnector(t, "gpu", fakeBackend(t, "m1").URL)
	waitFor(t, "both connectors to attach", func() bool {
		_, ok1 := e.registry.Client("connector-gpu-1")
		_, ok2 := e.registry.Client("connector-gpu-2")
		return ok1 && ok2 && e.router.Has("lab/m1")
	})
	if got := e.router.List(); len(got) != 1 || got[0] != "lab/m1" {
		t.Fatalf("one public model expected, got %v", got)
	}
	for range 4 {
		if code, body := e.do(t, "POST", "/v1/chat/completions", "alice", chat("lab/m1", false)); code != 200 {
			t.Fatalf("chat: %d %s", code, body)
		}
	}
}

func TestConnectorWildcardNamespace(t *testing.T) {
	e := newEdge(t, config.Connectors{}, map[string]auth.Key{
		"gpu":   {Connector: config.ConnectorNamespaceWildcard},
		"alice": {Models: []string{"m1"}},
	})
	e.runConnector(t, "gpu", fakeBackend(t, "m1").URL)
	waitFor(t, "model to register", func() bool { return e.router.Has("m1") })
	if code, body := e.do(t, "POST", "/v1/chat/completions", "alice", chat("m1", false)); code != 200 {
		t.Fatalf("chat: %d %s", code, body)
	}
}

func TestConnectorAttachmentLimit(t *testing.T) {
	e := newEdge(t, config.Connectors{MaxAttachments: 1}, map[string]auth.Key{"gpu": {Connector: "lab"}})
	e.runConnector(t, "gpu", fakeBackend(t, "m1").URL)
	waitFor(t, "model to register", func() bool { return e.router.Has("lab/m1") })
	if code := attachStatus(t, e, e.keys["gpu"]); code != http.StatusServiceUnavailable {
		t.Fatalf("attach beyond max_attachments: got %d, want 503", code)
	}
}

func stringsReader(s string) io.Reader { return strings.NewReader(s) }
