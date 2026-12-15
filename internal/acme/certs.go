package acme

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

var errNoCertificate = errors.New("acme: no certificate available yet")

// certEntry is one domain's served certificates. next is a certificate
// whose validity has not started; it replaces cur at its NotBefore, so a CA
// clock running ahead of ours never discards a good certificate.
type certEntry struct {
	cur, next *tls.Certificate
}

func (e certEntry) pick(now time.Time) *tls.Certificate {
	if e.next != nil && !now.Before(e.next.Leaf.NotBefore) {
		return e.next
	}
	return e.cur
}

type certTable map[string]certEntry

// GetCertificate serves the certificate for the SNI name, or for the first
// configured domain that has one when the name is absent or unknown. It
// reads an atomically swapped table and takes no lock, so handshakes never
// wait on issuance.
func (m *Manager) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	t := *m.certs.Load()
	now := m.now()
	if c := t[NormalizeHost(hello.ServerName)].pick(now); c != nil {
		return c, nil
	}
	for _, d := range m.domains {
		if c := t[d].pick(now); c != nil {
			return c, nil
		}
	}
	return nil, errNoCertificate
}

// setCert replaces one domain's entry by copying the table.
func (m *Manager) setCert(domain string, e certEntry) {
	m.swapMu.Lock()
	defer m.swapMu.Unlock()
	old := *m.certs.Load()
	t := make(certTable, len(old)+1)
	maps.Copy(t, old)
	t[domain] = e
	m.certs.Store(&t)
}

func (m *Manager) entry(domain string) certEntry {
	return (*m.certs.Load())[domain]
}

// checkIssued is the check every new certificate passes before it is stored
// or served: the pair loads, the key matches, the leaf names exactly the
// domain and has not expired. A start time in the future is allowed.
func checkIssued(domain string, chainPEM, keyPEM []byte, now time.Time) (*tls.Certificate, error) {
	c, err := loadPair(domain, chainPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("issued certificate: %w", err)
	}
	if leaf := c.Leaf; !leaf.NotAfter.After(leaf.NotBefore) || !leaf.NotAfter.After(now) {
		return nil, errors.New("issued certificate is already expired")
	}
	return c, nil
}

// loadPair loads a chain and its key, refusing a leaf that does not name
// exactly domain.
func loadPair(domain string, chainPEM, keyPEM []byte) (*tls.Certificate, error) {
	c, err := tls.X509KeyPair(chainPEM, keyPEM)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		return nil, err
	}
	if !namesExactly(leaf, domain) {
		return nil, fmt.Errorf("certificate does not name exactly %s", domain)
	}
	c.Leaf = leaf
	return &c, nil
}

func namesExactly(leaf *x509.Certificate, domain string) bool {
	return len(leaf.DNSNames) == 1 && strings.EqualFold(leaf.DNSNames[0], domain) &&
		len(leaf.IPAddresses) == 0 && len(leaf.EmailAddresses) == 0 && len(leaf.URIs) == 0
}

// P-256 remains readable during account rollover and for the serving
// certificate saved as a fallback while a new chain is not yet valid.
func supportedKey(k *ecdsa.PrivateKey) bool {
	return k != nil && (k.Curve == elliptic.P384() || k.Curve == elliptic.P256())
}

func legacyKey(k any) bool {
	key, ok := k.(*ecdsa.PrivateKey)
	return ok && key.Curve == elliptic.P256()
}

func encodeKey(k any) ([]byte, error) {
	if ek, ok := k.(*ecdsa.PrivateKey); !ok || !supportedKey(ek) {
		return nil, errors.New("key is not ECDSA P-384 or P-256")
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// maxKeptURL bounds how far capDetail extends past its limit to keep a URL
// whole; a longer URL is dropped instead.
const maxKeptURL = 1024

// capDetail shortens s to about n bytes for a log line. A URL the cut would
// split is kept whole (Let's Encrypt's unpause link is useless cut in half)
// or, when absurdly long, dropped; a UTF-8 sequence is never split.
func capDetail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	// A scheme may straddle the cut, so look a little past it.
	window := s[:min(len(s), cut+len("https://"))]
	if i := max(strings.LastIndex(window, "https://"), strings.LastIndex(window, "http://")); i >= 0 && i < cut {
		if strings.IndexFunc(s[i:cut], unicode.IsSpace) < 0 {
			end := len(s)
			if j := strings.IndexFunc(s[i:], unicode.IsSpace); j >= 0 {
				end = i + j
			}
			if end-i <= maxKeptURL {
				cut = end
			} else {
				cut = i
			}
		}
	}
	for cut > 0 && cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut--
	}
	if cut >= len(s) {
		return s
	}
	return strings.TrimRightFunc(s[:cut], unicode.IsSpace) + "…"
}

// parseKey reads a key written by encodeKey.
func parseKey(keyPEM []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return nil, errors.New("not PEM")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	ek, ok := k.(*ecdsa.PrivateKey)
	if !ok || !supportedKey(ek) {
		return nil, errors.New("key is not ECDSA P-384 or P-256")
	}
	return ek, nil
}
