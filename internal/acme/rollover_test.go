package acme

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRotateLegacyKeys(t *testing.T) {
	const domain = "api.example.net"
	for _, phase := range []string{"fresh", "before keyChange", "after keyChange", "missing URL", "unregistered"} {
		t.Run(phase, func(t *testing.T) {
			e := newEnv(t)
			m, s := e.manager(domain)
			old, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.SaveAccountKey(old); err != nil {
				t.Fatal(err)
			}
			var url string
			if phase != "unregistered" {
				a, err := m.register(t.Context(), old)
				if err != nil {
					t.Fatal(err)
				}
				url = a.Location
				if phase == "missing URL" {
					if err := os.Remove(filepath.Join(s.root, fileAcctURL)); err != nil {
						t.Fatal(err)
					}
				}
				if phase == "before keyChange" || phase == "after keyChange" {
					next, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
					if err != nil {
						t.Fatal(err)
					}
					b, err := encodeKey(next)
					if err != nil {
						t.Fatal(err)
					}
					if err := writeFileAtomic(s.root, fileNextKey, b); err != nil {
						t.Fatal(err)
					}
					if phase == "after keyChange" {
						if _, err := m.client.AccountKeyRollover(t.Context(), a, next); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			now := e.clock.Now()
			chain, key, leaf := e.ca.issueCurve(domain, now.Add(-time.Hour), now.Add(day90), elliptic.P256())
			if err := s.SaveCert(domain, chain, key, CertMeta{NotAfter: leaf.NotAfter, RenewAt: now.Add(day90 / 2)}); err != nil {
				t.Fatal(err)
			}
			if err := s.SaveOrder(domain, StoredOrder{URL: e.ca.base + "/order/old", Key: key, Created: now}); err != nil {
				t.Fatal(err)
			}
			m, _ = e.manager(domain)
			if !bytes.Equal(served(t, m, domain), leaf.Raw) {
				t.Fatal("lost serving certificate before replacement")
			}
			m.cycle(t.Context())
			account, loc, err := s.LoadAccount()
			if err != nil || loc == "" || (url != "" && url != loc) || account.(*ecdsa.PrivateKey).Curve != elliptic.P384() || e.ca.newAccounts != 1 {
				t.Fatalf("account rollover: %v, URL %q -> %q, logs %s", err, url, loc, e.logs)
			}
			if _, err := os.Stat(filepath.Join(s.root, fileNextKey)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("staged key remains: %v", err)
			}
			cert, _, _, err := s.LoadCert(domain)
			if err != nil || cert.PrivateKey.(*ecdsa.PrivateKey).Curve != elliptic.P384() || !bytes.Equal(served(t, m, domain), cert.Leaf.Raw) {
				t.Fatalf("certificate rotation: %v, logs %s", err, e.logs)
			}
			m, _ = e.manager(domain)
			m.cycle(t.Context())
			if e.ca.orderCount() != 1 {
				t.Fatalf("orders=%d, want one replacement", e.ca.orderCount())
			}
		})
	}
}

func TestRolloverRefusesInvalidStagedKey(t *testing.T) {
	const domain = "api.example.net"
	e := newEnv(t)
	s := e.store(domain)
	old, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveAccountKey(old); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(s.root, fileNextKey, []byte("corrupt")); err != nil {
		t.Fatal(err)
	}
	now := e.clock.Now()
	chain, key, leaf := e.ca.issueCurve(domain, now.Add(-time.Hour), now.Add(day90), elliptic.P256())
	if err := s.SaveCert(domain, chain, key, CertMeta{NotAfter: leaf.NotAfter}); err != nil {
		t.Fatal(err)
	}
	m, _ := e.manager(domain)
	m.cycle(t.Context())
	got, _, err := s.LoadAccount()
	if err != nil || !old.Equal(got) || e.ca.requestCount() != 0 {
		t.Fatalf("invalid staged key changed the account or contacted the CA: %v", err)
	}
	if !bytes.Equal(served(t, m, domain), leaf.Raw) || !statusOf(t, m, domain).NextAttempt.After(now) {
		t.Fatal("expected the existing certificate to stay in service during backoff")
	}
}
