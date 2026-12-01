package acme

import (
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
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
	for k, v := range old {
		t[k] = v
	}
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
	c, err := tls.X509KeyPair(chainPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("issued certificate: %w", err)
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("issued certificate: %w", err)
	}
	if !namesExactly(leaf, domain) {
		return nil, fmt.Errorf("issued certificate does not name exactly %s", domain)
	}
	if !leaf.NotAfter.After(leaf.NotBefore) || !leaf.NotAfter.After(now) {
		return nil, errors.New("issued certificate is already expired")
	}
	c.Leaf = leaf
	return &c, nil
}

// pemOf re-encodes a loaded certificate, so metadata can be rewritten
// through SaveCert, the only metadata writer the sandboxed store has.
func pemOf(c *tls.Certificate) (chainPEM, keyPEM []byte, err error) {
	for _, der := range c.Certificate {
		chainPEM = append(chainPEM, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	keyPEM, err = encodeKey(c.PrivateKey)
	return chainPEM, keyPEM, err
}

func encodeKey(k any) ([]byte, error) {
	if _, ok := k.(*ecdsa.PrivateKey); !ok {
		return nil, errors.New("certificate key is not ECDSA")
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

// parseKey reads a certificate key written by encodeKey.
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
	if !ok {
		return nil, errors.New("not an ECDSA key")
	}
	return ek, nil
}
