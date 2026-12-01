package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mellomting/internal/acme"
	"mellomting/internal/adminapi"
	"mellomting/internal/inflight"
)

// handlerClient sends requests straight to h, without a socket.
func handlerClient(h http.Handler) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Result(), nil
	})}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type stubCerts struct{ retried []string }

func (s *stubCerts) Status() []acme.DomainStatus {
	return []acme.DomainStatus{
		{Domain: "a.example.net", NotAfter: time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC), RenewAt: time.Date(2027, 1, 30, 8, 0, 0, 0, time.UTC)},
		{Domain: "b.example.net", LastError: "urn:ietf:params:acme:error:dns: no such host", NextAttempt: time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC)},
	}
}

func (s *stubCerts) Retry(d string) error {
	if d != "a.example.net" && d != "b.example.net" {
		return fmt.Errorf("acme: %q is not a configured domain", d)
	}
	s.retried = append(s.retried, d)
	return nil
}

func TestACMERetryClient(t *testing.T) {
	certs := &stubCerts{}
	c := handlerClient(adminapi.Handler(inflight.New(), nil, nil, certs))
	ctx := context.Background()

	var out, errw bytes.Buffer
	if code := acmeRetry(ctx, c, "", &out, &errw); code != 0 || !strings.Contains(out.String(), "b.example.net") || !strings.Contains(out.String(), "NEXT ATTEMPT") || len(certs.retried) != 2 {
		t.Fatalf("all: code %d out %q err %q retried %v", code, out.String(), errw.String(), certs.retried)
	}
	out.Reset()
	if code := acmeRetry(ctx, c, "nope.example.net", &out, &errw); code != 1 || !strings.Contains(errw.String(), "not a configured domain") {
		t.Fatalf("unknown: code %d err %q", code, errw.String())
	}
	errw.Reset()
	off := handlerClient(adminapi.Handler(inflight.New(), nil, nil, nil))
	if code := acmeRetry(ctx, off, "", &out, &errw); code != 1 || !strings.Contains(errw.String(), "does not manage ACME") {
		t.Fatalf("no acme: code %d err %q", code, errw.String())
	}
}

func TestTopACMELines(t *testing.T) {
	c := handlerClient(adminapi.Handler(inflight.New(), nil, nil, &stubCerts{}))
	var out bytes.Buffer
	printACME(context.Background(), &out, c)
	got := out.String()
	for _, want := range []string{"a.example.net", "2027-03-01", "2027-01-30", "b.example.net", "no such host", "NEXT ATTEMPT", "2026-12-02 09:30Z"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q:\n%s", want, got)
		}
	}
	out.Reset()
	printACME(context.Background(), &out, handlerClient(adminapi.Handler(inflight.New(), nil, nil, nil)))
	if out.Len() != 0 {
		t.Fatalf("output without ACME: %q", out.String())
	}
}

type hostileCerts struct{ stubCerts }

func (hostileCerts) Status() []acme.DomainStatus {
	return []acme.DomainStatus{{Domain: "a.example.net\x1b[2J", LastError: "bad\x1b]0;owned\x07 detail\r\x9b31m"}}
}

func (hostileCerts) Retry(string) error {
	return fmt.Errorf("acme: \"x\x1b[31m\" is not a configured domain")
}

// LastError carries CA problem text and the daemon's answers are printed
// to a terminal, so no escape or control sequence reaches it raw.
func TestACMEOutputSanitized(t *testing.T) {
	c := handlerClient(adminapi.Handler(inflight.New(), nil, nil, hostileCerts{}))
	var out, errw bytes.Buffer
	printACME(context.Background(), &out, c)
	acmeRetry(context.Background(), c, "x", &out, &errw)
	for name, s := range map[string]string{"stdout": out.String(), "stderr": errw.String()} {
		if strings.ContainsAny(s, "\x1b\x07\r\u009b") {
			t.Fatalf("%s carries a control sequence: %q", name, s)
		}
	}
	if !strings.Contains(out.String(), "bad detail") || !strings.Contains(errw.String(), "not a configured domain") {
		t.Fatalf("text lost: %q / %q", out.String(), errw.String())
	}
}
