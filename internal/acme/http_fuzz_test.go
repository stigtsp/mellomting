package acme

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func FuzzRedirectHost(f *testing.F) {
	f.Add("llm.example.net", "/a/b", "x=1")
	f.Add("evil.example", "//evil.example/x", "")
	f.Add("[::1]:80", "/%2f%2fevil", "u=https://evil")
	f.Add("a.example.net\r\nX: y", "/\\evil", "")
	f.Fuzz(func(t *testing.T, host, path, query string) {
		if !strings.HasPrefix(path, "/") {
			t.Skip()
		}
		// Parse as the server does, so only targets it would accept are tried.
		target := path + "?" + query
		u, err := url.ParseRequestURI(target)
		if err != nil {
			t.Skip()
		}
		r := &http.Request{Method: "GET", RequestURI: target, Host: host, Header: http.Header{}, URL: u}
		w := httptest.NewRecorder()
		HTTPHandler(testDomains, 8443, fakeChallenges{}).ServeHTTP(w, r)
		if w.Code < 300 || w.Code > 399 {
			return
		}
		loc, err := url.Parse(w.Header().Get("Location"))
		if err != nil {
			t.Fatalf("unparsable Location %q", w.Header().Get("Location"))
		}
		if loc.Scheme != "https" || loc.Hostname() != loc.Host[:len(loc.Hostname())] {
			t.Fatalf("bad Location %q", loc)
		}
		ok := false
		for _, d := range testDomains {
			if loc.Hostname() == d {
				ok = true
			}
		}
		if !ok || loc.Port() != "8443" || loc.User != nil {
			t.Fatalf("Location escapes configured set: %q", loc)
		}
	})
}
