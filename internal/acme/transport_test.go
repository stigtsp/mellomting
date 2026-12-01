package acme

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeRT struct {
	calls atomic.Int32
	body  func() io.ReadCloser
}

func (f *fakeRT) RoundTrip(r *http.Request) (*http.Response, error) {
	f.calls.Add(1)
	b := io.NopCloser(strings.NewReader("ok"))
	if f.body != nil {
		b = f.body()
	}
	return &http.Response{StatusCode: 200, Body: b, Request: r}, nil
}

func newFakePinned(t *testing.T, dir string, perSecond float64, burst int) (*pinnedTransport, *fakeRT) {
	t.Helper()
	f := &fakeRT{}
	p, err := newPinnedTransport(dir, f, perSecond, burst)
	if err != nil {
		t.Fatal(err)
	}
	return p, f
}

func get(t *testing.T, rt http.RoundTripper, ctx context.Context, url string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	return rt.RoundTrip(req)
}

func TestTransportRateLimit(t *testing.T) {
	p, f := newFakePinned(t, "https://ca.example/dir", 5, 5)
	start := time.Now()
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				resp, err := get(t, p, context.Background(), "https://ca.example/x")
				if err != nil {
					t.Error(err)
					return
				}
				resp.Body.Close()
			}
		}()
	}
	wg.Wait()
	if el := time.Since(start); el < 2900*time.Millisecond {
		t.Fatalf("20 requests took %v, want >= 3s", el)
	}
	if f.calls.Load() != 20 {
		t.Fatalf("calls = %d", f.calls.Load())
	}
}

func TestTransportRateLimitHonoursContext(t *testing.T) {
	p, f := newFakePinned(t, "https://ca.example/dir", 0.1, 1)
	if resp, err := get(t, p, context.Background(), "https://ca.example/x"); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := get(t, p, ctx, "https://ca.example/x")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
	if time.Since(start) > 2*time.Second || f.calls.Load() != 1 {
		t.Fatalf("waited too long or forwarded: %v, calls %d", time.Since(start), f.calls.Load())
	}
}

func TestTransportPinsHostUnit(t *testing.T) {
	p, f := newFakePinned(t, "https://CA.example/dir", 100, 100)
	for _, u := range []string{
		"https://ca.example:8443/x",
		"https://other.example/x",
		"http://ca.example/x",
		"https://ca.example.evil/x",
	} {
		if _, err := get(t, p, context.Background(), u); err == nil {
			t.Errorf("%s accepted", u)
		}
	}
	for _, u := range []string{"https://ca.example/x", "https://Ca.Example:443/y"} {
		resp, err := get(t, p, context.Background(), u)
		if err != nil {
			t.Errorf("%s refused: %v", u, err)
			continue
		}
		resp.Body.Close()
	}
	if f.calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", f.calls.Load())
	}
}

func TestTransportBodyBoundUnit(t *testing.T) {
	p, f := newFakePinned(t, "https://ca.example/dir", 100, 100)
	f.body = func() io.ReadCloser {
		return io.NopCloser(io.LimitReader(zeroReader{}, 2<<20))
	}
	resp, err := get(t, p, context.Background(), "https://ca.example/x")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Fatal("2 MiB body read without error")
	}
	f.body = func() io.ReadCloser {
		return io.NopCloser(io.LimitReader(zeroReader{}, 1<<20))
	}
	resp, err = get(t, p, context.Background(), "https://ca.example/x")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, err := io.ReadAll(resp.Body); err != nil || len(b) != 1<<20 {
		t.Fatalf("exactly 1 MiB: len %d err %v", len(b), err)
	}
}

type zeroReader struct{}

func (zeroReader) Read(b []byte) (int, error) { clear(b); return len(b), nil }

func TestNewHTTPClientValidation(t *testing.T) {
	pool := x509.NewCertPool()
	cases := []struct {
		name  string
		dir   string
		roots *x509.CertPool
		rate  float64
		burst int
	}{
		{"nil roots", "https://ca.example/dir", nil, 1, 5},
		{"http url", "http://ca.example/dir", pool, 1, 5},
		{"bad url", "://", pool, 1, 5},
		{"no host", "https:///dir", pool, 1, 5},
		{"zero rate", "https://ca.example/dir", pool, 0, 5},
		{"NaN rate", "https://ca.example/dir", pool, math.NaN(), 5},
		{"huge rate", "https://ca.example/dir", pool, 1e9, 5},
		{"huge burst", "https://ca.example/dir", pool, 1, 1 << 30},
		{"zero burst", "https://ca.example/dir", pool, 1, 0},
	}
	for _, c := range cases {
		if _, err := NewHTTPClient(c.dir, c.roots, c.rate, c.burst); err == nil {
			t.Errorf("%s: no error", c.name)
		}
	}
	if _, err := NewHTTPClient("https://ca.example/dir", pool, 1, 5); err != nil {
		t.Fatal(err)
	}
}

func tlsClient(t *testing.T, srv *httptest.Server) *http.Client {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	c, err := NewHTTPClient(srv.URL+"/dir", pool, 100, 100)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestTransportRoots(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	resp, err := tlsClient(t, srv).Get(srv.URL + "/dir")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	c, err := NewHTTPClient(srv.URL+"/dir", x509.NewCertPool(), 100, 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(srv.URL + "/dir"); err == nil {
		t.Fatal("untrusted certificate accepted")
	}
}

func TestTransportPinsHost(t *testing.T) {
	var other atomic.Int32
	a := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer a.Close()
	b := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { other.Add(1) }))
	var conns atomic.Int32
	b.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			conns.Add(1)
		}
	}
	b.StartTLS()
	defer b.Close()
	c := tlsClient(t, a)
	if _, err := c.Get(b.URL + "/x"); err == nil {
		t.Fatal("request to second server succeeded")
	}
	if other.Load() != 0 || conns.Load() != 0 {
		t.Fatalf("second server saw %d requests, %d connections", other.Load(), conns.Load())
	}
}

func TestTransportRefusesRedirect(t *testing.T) {
	var fetched atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/next" {
			fetched.Add(1)
			return
		}
		http.Redirect(w, r, "/next", http.StatusFound)
	}))
	defer srv.Close()
	if _, err := tlsClient(t, srv).Get(srv.URL + "/dir"); err == nil {
		t.Fatal("redirect followed")
	}
	if fetched.Load() != 0 {
		t.Fatal("Location fetched")
	}
}

func TestTransportBodyBound(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(make([]byte, 2<<20))
	}))
	defer srv.Close()
	resp, err := tlsClient(t, srv).Get(srv.URL + "/dir")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Fatal("2 MiB body read without error")
	}
}
