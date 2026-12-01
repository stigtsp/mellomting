package acme

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// maxResponseBody bounds every CA response body.
const maxResponseBody = 1 << 20

// maxRate and maxBurst keep the bucket's duration arithmetic far from
// overflow; the real settings are 1 and 5.
const (
	maxRate  = 1000
	maxBurst = 1000
)

// errBodyTooLarge is returned by a response body read past maxResponseBody.
var errBodyTooLarge = errors.New("acme: CA response body exceeds 1 MiB")

// caDialer is the CA connection's dialer: a plain one with MPTCP off (PLAN
// §61), not the backend package's, which is welded to security.backend_network.
func caDialer() *net.Dialer {
	d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	d.SetMultipathTCP(false)
	return d
}

// NewHTTPClient returns the client handed to the ACME library. Every
// request is pinned to the directory URL's scheme, host and port, spaced by
// a token bucket shared by all callers (at most one RoundTrip call per
// interval on average; net/http may retry a call once on a stale keep-alive
// connection, so wire requests can slightly exceed calls), and bounded in response size;
// redirects are refused. Unlike backend dials, no address class is refused:
// the operator named the CA host, and a private CA on a private address
// must work.
func NewHTTPClient(directoryURL string, roots *x509.CertPool, perSecond float64, burst int) (*http.Client, error) {
	if perSecond > maxRate || burst > maxBurst {
		return nil, fmt.Errorf("acme: request rate and burst are capped at %d", maxRate)
	}
	if roots == nil {
		return nil, errors.New("acme: no root pool for the CA connection")
	}
	// A plain dialer rather than the backend package's: that one is welded
	// to security.backend_network, which must not govern the CA.
	d := caDialer()
	inner := &http.Transport{
		Proxy:                  nil,
		DialContext:            d.DialContext,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  30 * time.Second,
		IdleConnTimeout:        90 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		ForceAttemptHTTP2:      true,
	}
	p, err := newPinnedTransport(directoryURL, inner, perSecond, burst)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport: p,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("acme: CA redirects are refused")
		},
	}, nil
}

type pinnedTransport struct {
	inner              http.RoundTripper
	scheme, host, port string
	bucket             *tokenBucket
}

func newPinnedTransport(directoryURL string, inner http.RoundTripper, perSecond float64, burst int) (*pinnedTransport, error) {
	u, err := url.Parse(directoryURL)
	if err != nil {
		return nil, fmt.Errorf("acme: directory URL: %w", err)
	}
	if u.Scheme != "https" || u.Hostname() == "" {
		return nil, errors.New("acme: directory URL must be https with a host")
	}
	// Written as !(x > 0) so NaN is rejected too.
	if !(perSecond > 0) || burst < 1 {
		return nil, errors.New("acme: request rate and burst must be positive")
	}
	scheme, host, port := pinKey(u)
	return &pinnedTransport{inner: inner, scheme: scheme, host: host, port: port, bucket: newTokenBucket(perSecond, burst)}, nil
}

func pinKey(u *url.URL) (scheme, host, port string) {
	scheme = strings.ToLower(u.Scheme)
	port = u.Port()
	if port == "" && scheme == "https" {
		port = "443"
	}
	return scheme, strings.ToLower(u.Hostname()), port
}

func (p *pinnedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	s, h, port := pinKey(r.URL)
	if s != p.scheme || h != p.host || port != p.port {
		return nil, fmt.Errorf("acme: request to %s://%s:%s refused: only the CA directory host %s:%s is allowed", s, h, port, p.host, p.port)
	}
	if err := p.bucket.wait(r.Context()); err != nil {
		return nil, err
	}
	resp, err := p.inner.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	resp.Body = &boundedBody{rc: resp.Body, left: maxResponseBody}
	return resp, nil
}

// boundedBody fails, rather than truncates, once more than left bytes
// remain: a cut-off JSON or PEM body would otherwise parse as something else.
type boundedBody struct {
	rc   io.ReadCloser
	left int64
}

func (b *boundedBody) Read(buf []byte) (int, error) {
	if b.left < 0 {
		return 0, errBodyTooLarge
	}
	// Reading one byte past the budget is how overflow is detected.
	if int64(len(buf)) > b.left+1 {
		buf = buf[:b.left+1]
	}
	n, err := b.rc.Read(buf)
	b.left -= int64(n)
	if b.left < 0 {
		return n + int(b.left), errBodyTooLarge
	}
	return n, err
}

func (b *boundedBody) Close() error { return b.rc.Close() }

// tokenBucket admits up to burst calls at once, then one per interval.
// next is the start time of the next free slot. Each admission takes the
// slot at next and moves it one interval on; a slot may start up to
// burst-1 intervals before now, which is the burst allowance.
type tokenBucket struct {
	mu       sync.Mutex
	interval time.Duration
	burst    time.Duration
	next     time.Time
}

func newTokenBucket(perSecond float64, burst int) *tokenBucket {
	iv := time.Duration(float64(time.Second) / perSecond)
	return &tokenBucket{interval: iv, burst: iv * time.Duration(burst-1)}
}

// wait reserves a slot, then sleeps until it begins or ctx ends. A
// cancelled wait moves next back one interval. That can undo a later
// caller's reservation instead of this one's, but the count of reserved
// slots stays exact, which is what bounds the rate.
func (b *tokenBucket) wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	now := time.Now()
	if b.next.Before(now) {
		b.next = now
	}
	at := b.next.Add(-b.burst)
	b.next = b.next.Add(b.interval)
	b.mu.Unlock()

	d := time.Until(at)
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		b.mu.Lock()
		b.next = b.next.Add(-b.interval)
		b.mu.Unlock()
		return ctx.Err()
	}
}
