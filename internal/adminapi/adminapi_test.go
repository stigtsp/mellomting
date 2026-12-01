package adminapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"mellomting/internal/acme"
	"mellomting/internal/inflight"
)

type fakeCerts struct {
	statuses []acme.DomainStatus
	retried  []string
}

func (f *fakeCerts) Status() []acme.DomainStatus { return f.statuses }

func (f *fakeCerts) Retry(d string) error {
	for _, s := range f.statuses {
		if s.Domain == d {
			f.retried = append(f.retried, d)
			return nil
		}
	}
	return fmt.Errorf("acme: %q is not a configured domain", d)
}

func postRetry(t *testing.T, h http.Handler, domain string) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{}
	if domain != "" {
		form.Set("domain", domain)
	}
	r := httptest.NewRequest(http.MethodPost, "/acme/retry", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestAdminACME(t *testing.T) {
	src := &fakeCerts{statuses: []acme.DomainStatus{
		{Domain: "a.example.net", NotAfter: time.Unix(2000, 0).UTC()},
		{Domain: "b.example.net", LastError: "urn:ietf:params:acme:error:dns"},
	}}
	h := Handler(inflight.New(), nil, nil, src)

	w := get(t, h, "/acme")
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("GET /acme: status %d type %q", w.Code, w.Header().Get("Content-Type"))
	}
	var got []acme.DomainStatus
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Domain != "a.example.net" || !got[0].NotAfter.Equal(src.statuses[0].NotAfter) || got[1].LastError == "" {
		t.Fatalf("GET /acme = %+v", got)
	}

	if w := postRetry(t, h, "nope.example.net"); w.Code != 400 || !strings.Contains(w.Body.String(), "not a configured domain") {
		t.Fatalf("unknown domain: %d %q", w.Code, w.Body.String())
	}
	if w := postRetry(t, h, "b.example.net"); w.Code != 200 || !slices.Equal(src.retried, []string{"b.example.net"}) {
		t.Fatalf("one domain: %d %q, retried %v", w.Code, w.Body.String(), src.retried)
	}
	src.retried = nil
	if w := postRetry(t, h, ""); w.Code != 200 || !slices.Equal(src.retried, []string{"a.example.net", "b.example.net"}) {
		t.Fatalf("all domains: %d %q, retried %v", w.Code, w.Body.String(), src.retried)
	}
	// Retry changes state, so it is POST only.
	if w := get(t, h, "/acme/retry?domain=a.example.net"); w.Code == 200 {
		t.Fatalf("GET /acme/retry = %d, want refused", w.Code)
	}

	// Without ACME neither route exists.
	off := Handler(inflight.New(), nil, nil, nil)
	if w := get(t, off, "/acme"); w.Code != 404 {
		t.Fatalf("GET /acme without a source = %d, want 404", w.Code)
	}
	if w := postRetry(t, off, ""); w.Code != 404 {
		t.Fatalf("POST /acme/retry without a source = %d, want 404", w.Code)
	}
}
