package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"mellomting/internal/backend"
	"mellomting/internal/config"
	"mellomting/internal/testsupport"
)

// The body's prompt_cache_key is read first, then the session headers in
// order; a non-string key falls through to the headers, and a value too
// long to be a session ID is none.
func TestSessionID(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		headers map[string]string
		want    string
	}{
		{"none", `{}`, nil, ""},
		{"prompt_cache_key", `{"prompt_cache_key":"pck"}`, map[string]string{"X-Session-Id": "hdr"}, "pck"},
		{"non-string key", `{"prompt_cache_key":42}`, map[string]string{"X-Session-Id": "hdr"}, "hdr"},
		{"null key", `{"prompt_cache_key":null}`, map[string]string{"Session-Id": "codex"}, "codex"},
		{"opencode", `{}`, map[string]string{"X-Session-Affinity": "root", "X-Session-Id": "root2"}, "root"},
		{"codex", `{}`, map[string]string{"session-id": "c", "agent-session-id": "g"}, "c"},
		{"goose", `{}`, map[string]string{"agent-session-id": "g"}, "g"},
		{"too long", `{}`, map[string]string{"X-Session-Id": strings.Repeat("x", maxSessionID+1)}, ""},
		{"too long key", `{"prompt_cache_key":"` + strings.Repeat("x", maxSessionID+1) + `"}`, map[string]string{"X-Session-Id": "hdr"}, ""},
		{"longest", `{}`, map[string]string{"X-Session-Id": strings.Repeat("x", maxSessionID)}, strings.Repeat("x", maxSessionID)},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		for k, v := range c.headers {
			r.Header.Set(k, v)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(c.body), &fields); err != nil {
			t.Fatal(err)
		}
		if got := sessionID(r, fields); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// The digest is scoped by API key and keyed by the edge's secret; the
// connector's token follows the session and reveals neither.
func TestSessionDigestAndToken(t *testing.T) {
	k1, k2 := []byte("edge-secret-one"), []byte("edge-secret-two")
	d := sessionDigest(k1, "K1", "s")
	if !bytes.Equal(d, sessionDigest(k1, "K1", "s")) {
		t.Fatal("digest not deterministic")
	}
	for name, other := range map[string][]byte{
		"other key ID":  sessionDigest(k1, "K2", "s"),
		"other session": sessionDigest(k1, "K1", "t"),
		"other secret":  sessionDigest(k2, "K1", "s"),
		// The framing keeps ("K1", "s") apart from ("K", "1s").
		"shifted": sessionDigest(k1, "K", "1s"),
	} {
		if bytes.Equal(d, other) {
			t.Errorf("%s: same digest", name)
		}
	}
	tok := connectorToken(k1, d)
	if len(tok) != 32 || tok != connectorToken(k1, d) || tok == connectorToken(k1, sessionDigest(k1, "K1", "t")) {
		t.Fatalf("token %q", tok)
	}
}

// End to end over two configured backends: one session's requests all
// reach one backend, sessions use both, and a configured server is never
// sent the connector token.
func TestSessionAffinityRoutes(t *testing.T) {
	var leaked atomic.Bool
	handler := func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(backend.AffinityHeader) != "" {
			leaked.Store(true)
		}
		okChat(w, r)
	}
	e := newDualEnv(t, 1, handler, handler)
	e.p.EnableSessionAffinity([]byte("test-session-key"))
	send := func(session string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(e.body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Session-Id", session)
		w := httptest.NewRecorder()
		e.p.ChatCompletions(&Req{W: w, R: r, Key: testKey(), RequestID: "req_test", Remote: "127.0.0.1"})
		if w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}
	}
	sessionsOn := map[string]int{}
	for i := range 16 {
		s := "session-" + string(rune('a'+i))
		b1, b2 := e.f1n.Load(), e.f2n.Load()
		for range 4 {
			send(s)
		}
		switch {
		case e.f1n.Load()-b1 == 4 && e.f2n.Load() == b2:
			sessionsOn["b1"]++
		case e.f2n.Load()-b2 == 4 && e.f1n.Load() == b1:
			sessionsOn["b2"]++
		default:
			t.Fatalf("session %s split across backends", s)
		}
	}
	if sessionsOn["b1"] == 0 || sessionsOn["b2"] == 0 {
		t.Fatalf("sessions all on one backend: %v", sessionsOn)
	}
	if leaked.Load() {
		t.Fatal("a configured backend was sent the connector token")
	}
}

// An attached connector receives the session token on a generative request
// that has a session, and nothing on one without or on embeddings; the
// request log carries the placement, never the session or its digest.
func TestSessionTokenToConnector(t *testing.T) {
	var got []string
	var logs bytes.Buffer
	p, _ := connectorProxy(t, []string{"connector-a-1", "connector-a-2"}, func(cfg *config.Config) fakeConnectors {
		mk := func(name string) *backend.Client {
			c, err := backend.New(backend.Options{
				Name: name, Cfg: config.ConnectorBackend(cfg.Connectors), Network: backend.Policy{Mode: "loopback-only"},
				MaxResponseBytes: cfg.Server.MaxResponseBytes, Log: testsupport.DiscardLogger(), Untrusted: true,
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					got = append(got, r.Header.Get(backend.AffinityHeader))
					body := `{"id":"c","object":"chat.completion","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
					if strings.HasSuffix(r.URL.Path, "/embeddings") {
						body = `{"object":"list","data":[],"usage":{"prompt_tokens":1,"total_tokens":1}}`
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
						Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			return c
		}
		return fakeConnectors{"connector-a-1": mk("connector-a-1"), "connector-a-2": mk("connector-a-2")}
	})
	p.log = slog.New(slog.NewJSONHandler(&logs, nil))
	p.EnableSessionAffinity([]byte("test-session-key"))
	send := func(path, body, session string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if session != "" {
			r.Header.Set("X-Session-Id", session)
		}
		w := httptest.NewRecorder()
		q := &Req{W: w, R: r, Key: labKey(), RequestID: "req_test", Remote: "127.0.0.1"}
		if path == "/v1/embeddings" {
			p.Embeddings(q)
		} else {
			p.ChatCompletions(q)
		}
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", path, w.Code, w.Body)
		}
	}
	send("/v1/chat/completions", `{"model":"lab/m","messages":[]}`, "secret-session")
	send("/v1/chat/completions", `{"model":"lab/m","messages":[]}`, "secret-session")
	send("/v1/chat/completions", `{"model":"lab/m","messages":[]}`, "")
	send("/v1/embeddings", `{"model":"lab/m","input":"x"}`, "secret-session")
	if len(got) != 4 || len(got[0]) != 32 || got[1] != got[0] || got[2] != "" || got[3] != "" {
		t.Fatalf("tokens sent: %q", got)
	}
	out := logs.String()
	if !strings.Contains(out, `"affinity":"home"`) {
		t.Fatalf("no placement in the request log:\n%s", out)
	}
	if strings.Contains(out, "secret-session") || strings.Contains(out, got[0]) {
		t.Fatalf("session or token logged:\n%s", out)
	}
}

func okChat(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"x"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
}
