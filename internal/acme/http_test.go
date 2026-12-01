package acme

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"mellomting/internal/httpapi"
)

type fakeChallenges map[string]string // "domain/token" -> key authorization

func (f fakeChallenges) KeyAuth(domain, token string) (string, bool) {
	v, ok := f[domain+"/"+token]
	return v, ok
}

var testDomains = []string{"llm.example.net", "api.example.net"}

const keyAuth = "tok.THUMBPRINT-secret"

func do(t *testing.T, port int, method, target, host string) *httptest.ResponseRecorder {
	t.Helper()
	h := HTTPHandler(testDomains, port, fakeChallenges{"llm.example.net/tok": keyAuth})
	r := httptest.NewRequest(method, target, nil)
	r.Host = host
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestChallengeAnswered(t *testing.T) {
	w := do(t, 443, "GET", "/.well-known/acme-challenge/tok", "LLM.Example.NET.:80")
	if w.Code != 200 || w.Body.String() != keyAuth {
		t.Fatalf("got %d %q", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("content type %q", ct)
	}
}

func TestChallengeRefused(t *testing.T) {
	const p = "/.well-known/acme-challenge/"
	cases := []struct {
		name, method, path, host string
		want                     int
	}{
		{"unknown token", "GET", p + "nope", "llm.example.net", 404},
		{"other domain's token", "GET", p + "tok", "api.example.net", 404},
		{"unconfigured host", "GET", p + "tok", "evil.example", 404},
		{"empty host", "GET", p + "tok", "", 404},
		{"empty token", "GET", p, "llm.example.net", 404},
		{"extra segment", "GET", p + "tok/x", "llm.example.net", 404},
		{"encoded slash", "GET", p + "tok%2Fx", "llm.example.net", 404},
		{"dot token", "GET", p + "to.k", "llm.example.net", 404},
		{"long token", "GET", p + strings.Repeat("a", 257), "llm.example.net", 404},
		{"HEAD", "HEAD", p + "tok", "llm.example.net", 405},
		{"POST", "POST", p + "tok", "llm.example.net", 405},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := do(t, 443, c.method, c.path, c.host)
			if w.Code != c.want {
				t.Fatalf("got %d, want %d", w.Code, c.want)
			}
			if strings.Contains(w.Body.String(), keyAuth) {
				t.Fatal("key authorization leaked")
			}
		})
	}
}

func TestRedirect(t *testing.T) {
	cases := []struct {
		name, host string
		port       int
		want       string
	}{
		{"configured host", "api.example.net", 443, "https://api.example.net/a/b?x=1"},
		{"mixed case with port", "API.example.net:80", 443, "https://api.example.net/a/b?x=1"},
		{"foreign host", "evil.example", 443, "https://llm.example.net/a/b?x=1"},
		{"empty host", "", 443, "https://llm.example.net/a/b?x=1"},
		{"ingress port", "llm.example.net", 8443, "https://llm.example.net:8443/a/b?x=1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := do(t, c.port, "GET", "/a/b?x=1", c.host)
			if w.Code != 308 || w.Header().Get("Location") != c.want {
				t.Fatalf("got %d %q, want %q", w.Code, w.Header().Get("Location"), c.want)
			}
		})
	}
	if w := do(t, 443, "HEAD", "/x", "llm.example.net"); w.Code != 308 {
		t.Fatalf("HEAD: %d", w.Code)
	}
	for _, m := range []string{"POST", "PUT", "DELETE", "PATCH"} {
		if w := do(t, 443, m, "/x", "llm.example.net"); w.Code != 405 || w.Header().Get("Location") != "" {
			t.Fatalf("%s: %d", m, w.Code)
		}
	}
}

func TestNonOriginForm(t *testing.T) {
	h := HTTPHandler(testDomains, 443, fakeChallenges{})
	for _, c := range []struct{ method, uri string }{
		{"GET", "http://evil/x"},
		{"CONNECT", "evil.com:443"},
		{"OPTIONS", "*"},
		{"GET", "*"},
	} {
		r := &http.Request{Method: c.method, RequestURI: c.uri, Host: "evil", Header: http.Header{}, URL: &url.URL{Path: "/x"}}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 400 || w.Header().Get("Location") != "" {
			t.Fatalf("%s %s: %d", c.method, c.uri, w.Code)
		}
	}
}

func TestFragmentInTargetRefused(t *testing.T) {
	if w := do(t, 443, "GET", "/a?x=%23#%", "llm.example.net"); w.Code != 400 || w.Header().Get("Location") != "" {
		t.Fatalf("got %d", w.Code)
	}
}

func TestV1Refused(t *testing.T) {
	var first string
	for _, c := range []struct{ method, path string }{
		{"POST", "/v1/chat/completions"},
		{"GET", "/v1/models"},
		{"DELETE", "/v1/x"},
		{"GET", "/%76%31/models"},
		{"GET", "/./v1/models"},
		{"GET", "//v1/models"},
		{"HEAD", "/v1/models"},
	} {
		w := do(t, 443, c.method, c.path, "llm.example.net")
		if w.Code != 403 || w.Header().Get("Location") != "" {
			t.Fatalf("%s %s: %d", c.method, c.path, w.Code)
		}
		if c.method == "HEAD" {
			if w.Body.Len() != 0 {
				t.Fatal("HEAD has a body")
			}
			continue
		}
		if !strings.Contains(w.Body.String(), "HTTPS") {
			t.Fatalf("body %q", w.Body.String())
		}
		if ct := w.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
			t.Fatalf("content type %q", ct)
		}
		if first == "" {
			first = w.Body.String()
		} else if w.Body.String() != first {
			t.Fatal("body varies with request")
		}
	}
}

func TestRobotsOnPort80(t *testing.T) {
	for _, m := range []string{"GET", "HEAD"} {
		w := do(t, 443, m, "/robots.txt", "evil.example")
		if w.Code != 200 {
			t.Fatalf("%s: %d", m, w.Code)
		}
		if m == "GET" && w.Body.String() != httpapi.RobotsTxt {
			t.Fatalf("body %q", w.Body.String())
		}
	}
}

func TestRedirectLongPath(t *testing.T) {
	p := "/" + strings.Repeat("a%20b/", 1200)
	w := do(t, 443, "GET", p, "llm.example.net")
	if w.Code != 308 {
		t.Fatalf("code %d", w.Code)
	}
	u, err := url.Parse(w.Header().Get("Location"))
	if err != nil || u.EscapedPath() != p {
		t.Fatalf("location path mismatch: %v", err)
	}
}

func TestNormalizeHost(t *testing.T) {
	for in, want := range map[string]string{
		"Example.COM":     "example.com",
		"example.com:80":  "example.com",
		"example.com.":    "example.com",
		"example.com.:80": "example.com",
		"example.com..":   "example.com.",
		"[::1]:80":        "::1",
		"[::1]":           "::1",
		"":                "",
		"example.com:":    "example.com",
		"exa:mple:80":     "exa:mple:80",
	} {
		if got := NormalizeHost(in); got != want {
			t.Errorf("NormalizeHost(%q) = %q, want %q", in, got, want)
		}
	}
}
