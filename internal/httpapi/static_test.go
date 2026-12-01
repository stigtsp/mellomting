package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"mellomting/internal/auth"
	"mellomting/internal/config"
)

func staticEnv(t *testing.T, root *config.Root) *env {
	t.Helper()
	return buildEnv(t, func(w http.ResponseWriter, r *http.Request) {}, func(c *config.Config) {
		c.Server.Root = root
	}, auth.KeyLimits{})
}

func doStatic(e *env, method, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec
}

func TestRobotsTxt(t *testing.T) {
	e := staticEnv(t, nil)
	for _, m := range []string{http.MethodGet, http.MethodHead} {
		rec := doStatic(e, m, "/robots.txt")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d", m, rec.Code)
		}
		want := RobotsTxt
		if m == http.MethodHead {
			want = ""
		}
		if got := rec.Body.String(); got != want {
			t.Errorf("%s body = %q, want %q", m, got, want)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
			t.Errorf("%s Content-Type = %q", m, ct)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s missing nosniff", m)
		}
	}
	rec := doStatic(e, http.MethodPost, "/robots.txt")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", rec.Code)
	}
	if a := rec.Header().Get("Allow"); a != "GET, HEAD" {
		t.Errorf("Allow = %q", a)
	}
}

func TestRootUnset(t *testing.T) {
	e := staticEnv(t, nil)
	// Unchanged from before server.root existed: unauthenticated callers
	// meet authentication first, authenticated ones the 404.
	if rec := doStatic(e, http.MethodGet, "/"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", rec.Code)
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+e.key)
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("authenticated status = %d, want 404", rec.Code)
	}
}

func TestRootRedirect(t *testing.T) {
	const dest = "https://example.com/docs?x=1"
	e := staticEnv(t, &config.Root{Redirect: dest})
	for _, m := range []string{http.MethodGet, http.MethodHead} {
		req := httptest.NewRequest(m, "/?next=https://evil.example", nil)
		req.Host = "attacker.example"
		rec := httptest.NewRecorder()
		e.srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("%s status = %d, want 302", m, rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != dest {
			t.Errorf("%s Location = %q, want %q", m, loc, dest)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s Cache-Control = %q", m, cc)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s missing nosniff", m)
		}
	}
	if rec := doStatic(e, http.MethodPost, "/"); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", rec.Code)
	}
}

func TestRootText(t *testing.T) {
	const body = "hello <b>world</b>\n"
	e := staticEnv(t, &config.Root{Text: body})
	rec := doStatic(e, http.MethodGet, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if rec.Body.String() != body {
		t.Errorf("body = %q", rec.Body.String())
	}
	h := rec.Header()
	if h.Get("Content-Type") != "text/plain; charset=utf-8" ||
		h.Get("X-Content-Type-Options") != "nosniff" ||
		h.Get("Cache-Control") != "no-store" {
		t.Errorf("headers = %v", h)
	}
	if rec := doStatic(e, http.MethodHead, "/"); rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Errorf("HEAD = %d, %d body bytes", rec.Code, rec.Body.Len())
	}
}

func TestRootNotCountedAgainstKeys(t *testing.T) {
	e := staticEnv(t, &config.Root{Text: "hi"})
	for i := 0; i < 20; i++ {
		doStatic(e, http.MethodGet, "/")
		doStatic(e, http.MethodGet, "/robots.txt")
	}
	if n := e.srv.sourceLimit.Size(); n != 0 {
		t.Errorf("source limiter tracked %d sources", n)
	}
	if n := e.srv.Limits().Size(); n != 0 {
		t.Errorf("key limiter tracked %d keys", n)
	}
}
