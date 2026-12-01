package acme

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	acmez "github.com/mholt/acmez/v3/acme"
)

// FuzzRetryAfter feeds the CA's Retry-After header, delay seconds or an
// HTTP date, to the parser: never negative, never a panic.
func FuzzRetryAfter(f *testing.F) {
	for _, s := range []string{"120", "0", "-5", "99999999999999999999", "Tue, 01 Dec 2026 13:00:00 GMT", "soon", ""} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, ra string) {
		now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		h := &headerRecorder{raValue: ra, raDate: now}
		if d := h.retryAfter(now); d < 0 {
			t.Fatalf("retryAfter(%q) = %v", ra, d)
		}
	})
}

// FuzzDescribe checks the redaction of a CA problem detail: whatever the
// detail and wherever the challenge token and key authorization sit in it,
// neither survives into what is logged. Tokens are base64url, as RFC 8555
// requires, and long, which keeps the property honest: a one-letter
// "secret" would match inside "[redacted]" itself.
func FuzzDescribe(f *testing.F) {
	f.Add("Invalid response from http://a.example/.well-known/acme-challenge/", "tokentokentokentokentoken0123456789_-", "thumbprintthumbprint")
	f.Add("", "aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb")
	f.Fuzz(func(t *testing.T, detail, rawToken, rawThumb string) {
		token, thumb := base64url(rawToken), base64url(rawThumb)
		if len(token) < 16 || len(thumb) < 16 {
			return
		}
		keyAuth := token + "." + thumb
		d := detail + keyAuth + detail + token + detail
		for _, err := range []error{
			problemErr(d),
			errors.New(d),
		} {
			_, got := describe(err, 0, []string{keyAuth, token})
			if strings.Contains(got, token) || strings.Contains(got, keyAuth) {
				t.Fatalf("secret survived redaction: %q", got)
			}
		}
	})
}

func base64url(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		}
		return -1
	}, s)
}

// FuzzParseKey and FuzzLoadPair parse key and chain PEM from disk or from
// the CA.
func FuzzParseKey(f *testing.F) {
	f.Add([]byte("-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		if k, err := parseKey(b); err == nil && k == nil {
			t.Fatal("nil key without an error")
		}
	})
}

func FuzzLoadPair(f *testing.F) {
	f.Add([]byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"), []byte("-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"))
	f.Fuzz(func(t *testing.T, chain, key []byte) {
		if c, err := loadPair("a.example", chain, key); err == nil && (c == nil || c.Leaf == nil || !namesExactly(c.Leaf, "a.example")) {
			t.Fatal("pair accepted without a leaf naming exactly the domain")
		}
	})
}

// FuzzLoadOrder and FuzzLoadAccountURL read order.json and account.json as
// LoadOrder and LoadAccount do.
func FuzzLoadOrder(f *testing.F) {
	f.Add([]byte(`{"url":"https://ca.test/order/1","key":"k","created":"2026-12-01T12:00:00Z"}`))
	f.Add([]byte(`{"url":""}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		s := fuzzStore(t)
		if err := os.WriteFile(filepath.Join(s.domainDir("a.example"), fileOrder), b, 0o600); err != nil {
			t.Fatal(err)
		}
		if o, ok := s.LoadOrder("a.example"); ok && (o.URL == "" || len(o.Key) == 0) {
			t.Fatalf("order without URL or key accepted: %+v", o)
		}
	})
}

func FuzzLoadAccountURL(f *testing.F) {
	f.Add([]byte(`{"url":"https://ca.test/acct/1"}`))
	f.Add([]byte(`{`))
	key, err := encodeKey(mustKey(f))
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		s := fuzzStore(t)
		if err := os.WriteFile(filepath.Join(s.root, fileAcctKey), key, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(s.root, fileAcctURL), b, 0o600); err != nil {
			t.Fatal(err)
		}
		if k, _, err := s.LoadAccount(); err == nil && k == nil {
			t.Fatal("no key without an error")
		}
	})
}

func fuzzStore(t *testing.T) *Store {
	s, err := OpenStore(t.TempDir(), "https://ca.test/dir", []string{"a.example"})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func problemErr(detail string) error {
	return acmez.Problem{Type: acmez.ProblemTypeConnection, Detail: detail, Status: 400}
}

func mustKey(f *testing.F) *ecdsa.PrivateKey {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		f.Fatal(err)
	}
	return k
}
