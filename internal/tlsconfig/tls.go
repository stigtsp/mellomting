// Package tlsconfig builds the static TLS configuration for the ingress
// listener (PLAN §67, §97). The certificate and key are loaded once at
// startup, before the sandbox is applied (PLAN §57 step 9); a certificate
// reload requires a process restart in v1.
package tlsconfig

import (
	"crypto/tls"
	"fmt"

	"mellomting/internal/securefile"
)

// Files reads certFile and keyFile and returns the *tls.Config for the
// ingress listener. The files are opened without following a final symlink
// and must be regular files (PLAN §28); the file descriptors are closed
// before returning, so no startup FD survives into the confined phase
// (PLAN §59).
//
// The certificate is public data, so the common 0644 issuance (certbot
// fullchain.pem) is accepted (FIX-06/M31); the private key keeps the
// secret-file mode check (T-M8).
//
// The protocol minimum is TLS 1.2 (PLAN §97); cipher suites are Go's
// defaults.
func Files(certFile, keyFile string) (*tls.Config, error) {
	cert, err := securefile.ReadPublic(certFile, 1<<20)
	if err != nil {
		return nil, fmt.Errorf("tls cert %q: %w", certFile, err)
	}
	key, err := securefile.Read(keyFile, 1<<20)
	if err != nil {
		return nil, fmt.Errorf("tls key %q: %w", keyFile, err)
	}
	pair, err := tls.X509KeyPair(cert, key)
	if err != nil {
		return nil, fmt.Errorf("tls key pair is invalid: %w", err)
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{pair},
	}, nil
}

// CoversHosts checks that the configured certificate is valid for every
// one of hosts, so a listed name the certificate does not carry is found
// at startup rather than by a client's failed handshake.
func CoversHosts(cfg *tls.Config, hosts []string) error {
	if len(hosts) == 0 {
		return nil
	}
	if len(cfg.Certificates) == 0 || cfg.Certificates[0].Leaf == nil {
		return fmt.Errorf("tls certificate has no parsed leaf to check server.hosts against")
	}
	leaf := cfg.Certificates[0].Leaf
	for _, h := range hosts {
		if err := leaf.VerifyHostname(h); err != nil {
			return fmt.Errorf("tls certificate does not cover server.hosts entry %q", h)
		}
	}
	return nil
}
