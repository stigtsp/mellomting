package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"mellomting/internal/acme"
	"mellomting/internal/auth"
	"mellomting/internal/config"
	"mellomting/internal/sandbox"
)

const acmeTestConfig = `version: 1
server:
  listen:
    network: tcp
    address: ":443"
  hosts: [llm.example.net]
  tls:
    acme: true
servers:
  qa:
    url: http://127.0.0.1:8001
models:
  m1:
    upstream_model: M
    servers:
    - qa
`

// With tls.acme the policy gains exactly what the spec's Sandbox section
// lists: the storage directory, the CA's port, name resolution, and the
// port-80 listener beside the ingress.
func TestSandboxPolicyACME(t *testing.T) {
	cfg := &config.Config{
		Auth:     config.Auth{UsersFile: "/etc/mellomting/users.yaml"},
		Backends: map[string]config.Backend{"b1": {BaseURL: "http://192.0.2.10:8001"}},
		Server: config.Server{Hosts: []string{"llm.example.net"}, TLS: config.TLS{ACME: &config.ACME{
			DirectoryURL: config.DefaultACMEDirectory,
			StorageDir:   "/var/lib/mellomting/acme",
		}}},
	}
	pol, err := sandboxPolicy(cfg, []net.Addr{&net.TCPAddr{Port: 443}, &net.TCPAddr{Port: 80}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(pol.ConnectTCP, []uint16{443, 8001}) {
		t.Errorf("ConnectTCP = %v, want the CA's 443 beside the backend's 8001", pol.ConnectTCP)
	}
	if !pol.Resolve {
		t.Error("Resolve unset; the CA is named by host")
	}
	if !reflect.DeepEqual(pol.StateDirs, []string{"/var/lib/mellomting/acme"}) {
		t.Errorf("StateDirs = %v, want the storage directory", pol.StateDirs)
	}
	want := []sandbox.Listener{{TCPPort: 443}, {TCPPort: 80}}
	if !reflect.DeepEqual(pol.Listeners, want) {
		t.Errorf("Listeners = %v, want %v", pol.Listeners, want)
	}
	if len(pol.WriteFiles) != 0 {
		t.Errorf("WriteFiles = %v, want none: the store is a StateDir", pol.WriteFiles)
	}
}

// Without tls.acme nothing changes: a static-TLS configuration gets the
// policy it got before ACME existed.
func TestSandboxPolicyNoACMEUnchanged(t *testing.T) {
	cfg := &config.Config{
		Auth:     config.Auth{UsersFile: "/etc/mellomting/users.yaml"},
		Backends: map[string]config.Backend{"b1": {BaseURL: "http://192.0.2.10:8001"}},
		Server:   config.Server{TLS: config.TLS{CertFile: "/etc/mellomting/c.pem", KeyFile: "/etc/mellomting/k.pem"}},
	}
	pol, err := sandboxPolicy(cfg, []net.Addr{&net.TCPAddr{Port: 8443}})
	if err != nil {
		t.Fatal(err)
	}
	want := sandbox.Policy{
		ReadPaths:  []string{"/etc/mellomting"},
		ConnectTCP: []uint16{8001},
		Listeners:  []sandbox.Listener{{TCPPort: 8443}},
	}
	if !reflect.DeepEqual(pol, want) {
		t.Fatalf("policy = %+v, want %+v", pol, want)
	}
}

func TestDefaultACMEStorage(t *testing.T) {
	env := map[string]string{"HOME": "/home/op", "XDG_STATE_HOME": "/home/op/state"}
	getenv := func(k string) string { return env[k] }

	got, err := defaultACMEStorage(true, getenv)
	if err != nil || got != "/var/lib/mellomting/acme" {
		t.Errorf("system: %q, %v; want /var/lib/mellomting/acme", got, err)
	}
	got, err = defaultACMEStorage(false, getenv)
	if err != nil || got != "/home/op/state/mellomting/acme" {
		t.Errorf("user: %q, %v; want the XDG state directory", got, err)
	}
	delete(env, "XDG_STATE_HOME")
	got, err = defaultACMEStorage(false, getenv)
	if err != nil || got != "/home/op/.local/state/mellomting/acme" {
		t.Errorf("user without XDG_STATE_HOME: %q, %v; want ~/.local/state/mellomting/acme", got, err)
	}
	delete(env, "HOME")
	if got, err := defaultACMEStorage(false, getenv); err == nil {
		t.Errorf("no HOME: %q, want an error", got)
	}
}

// The default storage_dir is checked for overlap like a configured one.
func TestPrepareACMEDefaultOverlap(t *testing.T) {
	// The cgo refusal comes first; under -race on Linux it would hide the
	// check this test is about.
	old := acmeRefusedForCgo
	acmeRefusedForCgo = false
	t.Cleanup(func() { acmeRefusedForCgo = old })
	getenv := func(k string) string { return map[string]string{"HOME": "/home/op"}[k] }
	cfg := &config.Config{}
	cfg.Server.Hosts = []string{"llm.example.net"}
	cfg.Server.TLS.ACME = &config.ACME{}
	cfg.Auth.UsersFile = "/home/op/.local/state/mellomting/acme/users.yaml"
	if err := prepareACME(cfg, false, getenv); err == nil || !strings.Contains(err.Error(), "auth.users_file") {
		t.Fatalf("prepareACME = %v, want the overlap with the users file", err)
	}
	cfg.Server.TLS.ACME.StorageDir = ""
	cfg.Auth.UsersFile = "/home/op/.config/mellomting/users.yaml"
	if err := prepareACME(cfg, false, getenv); err != nil {
		t.Fatalf("prepareACME = %v for the per-user layout", err)
	}
	// The accounting log in the state directory sits above the default
	// storage_dir, which a grant on storage_dir cannot reach.
	cfg.Server.TLS.ACME.StorageDir = ""
	cfg.Accounting.Enabled = true
	cfg.Accounting.Path = "/home/op/.local/state/mellomting/usage.jsonl"
	if err := prepareACME(cfg, false, getenv); err != nil {
		t.Fatalf("prepareACME = %v with the accounting log in the state directory", err)
	}
}

// A cgo build cannot drop the capability on every thread, so serve refuses
// tls.acme before it binds anything.
func TestServeRefusesACMEWithCgo(t *testing.T) {
	old := acmeRefusedForCgo
	acmeRefusedForCgo = true
	t.Cleanup(func() { acmeRefusedForCgo = old })

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(acmeTestConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := captureOutput(t, func() int { return serveCmd([]string{"--config", path}) })
	if code != 1 || !strings.Contains(errOut, "CGO_ENABLED=0") {
		t.Fatalf("serve = %d, stderr %q; want exit 1 naming CGO_ENABLED=0", code, errOut)
	}
}

// A permission error binding either port says how to grant the
// capability: the unit's grant for a system install, the sysctl for a
// per-user one. Any other error passes through.
func TestPrivilegedBindError(t *testing.T) {
	eacces := &net.OpError{Op: "listen", Net: "tcp", Err: os.NewSyscallError("bind", syscall.EACCES)}
	if err := privilegedBindError(eacces, true, "linux"); !strings.Contains(err.Error(), "AmbientCapabilities=CAP_NET_BIND_SERVICE") {
		t.Errorf("system: %v", err)
	}
	if err := privilegedBindError(eacces, false, "linux"); !strings.Contains(err.Error(), "net.ipv4.ip_unprivileged_port_start") {
		t.Errorf("user: %v", err)
	}
	if err := privilegedBindError(eacces, true, "linux"); !errors.Is(err, syscall.EACCES) {
		t.Errorf("the cause is lost: %v", err)
	}
	// Neither remedy exists off Linux: no systemd, no such sysctl.
	for _, system := range []bool{true, false} {
		if err := privilegedBindError(eacces, system, "darwin"); strings.Contains(err.Error(), "AmbientCapabilities") ||
			strings.Contains(err.Error(), "ip_unprivileged_port_start") || !errors.Is(err, syscall.EACCES) {
			t.Errorf("darwin system=%v: %v", system, err)
		}
	}
	other := errors.New("address already in use")
	if err := privilegedBindError(other, true, "linux"); err != other {
		t.Errorf("other error rewritten: %v", err)
	}
}

// Scanners make handshakes fail all day; one line a minute says so
// without drowning the log. Other server errors are never held back.
func TestHandshakeLogLimit(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	now := time.Unix(1000, 0)
	l := newHandshakeLog(log, func() time.Time { return now })
	for range 5 {
		l.Printf("http: TLS handshake error from 192.0.2.1:1234: acme: no certificate available yet")
	}
	l.Printf("http: panic serving 192.0.2.1:1234: boom")
	now = now.Add(61 * time.Second)
	l.Printf("http: TLS handshake error from 192.0.2.1:1234: EOF")

	out := buf.String()
	if n := strings.Count(out, "TLS handshake error"); n != 2 {
		t.Fatalf("handshake lines = %d, want 2:\n%s", n, out)
	}
	if !strings.Contains(out, "panic serving") {
		t.Fatalf("other error suppressed:\n%s", out)
	}
	if !strings.Contains(out, fmt.Sprintf("suppressed=%d", 4)) {
		t.Fatalf("the second line should count the 4 held back:\n%s", out)
	}
	// Neither a client's failed handshake nor a certificate not yet
	// issued is a server error.
	for _, want := range []string{"level=INFO msg=\"http: TLS handshake error from 192.0.2.1:1234: acme: no certificate", "level=INFO msg=\"http: TLS handshake error from 192.0.2.1:1234: EOF", "level=ERROR msg=\"http: panic serving"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
}

// A static-TLS ingress throttles handshake errors as an ACME one does.
func TestIngressHandshakeLogThrottled(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	cfg := &config.Config{}
	cfg.Server.MaxConnections = 8
	srv := newHTTPServer(cfg, nil, log)
	for range 5 {
		srv.ErrorLog.Printf("http: TLS handshake error from 192.0.2.1:1234: EOF")
	}
	if n := strings.Count(buf.String(), "TLS handshake error"); n != 1 {
		t.Fatalf("handshake lines = %d, want 1:\n%s", n, buf.String())
	}
}

// With tls.acme the daemon builds a certificate-less ingress whose
// certificates come from the manager, creates the store before the
// sandbox would forbid it, and contacts no CA while building.
func TestBuildDaemonACME(t *testing.T) {
	dir := shortTempDir(t)
	usersPath := filepath.Join(dir, "users.yaml")
	pepperPath := filepath.Join(dir, "auth.pepper")
	if err := os.WriteFile(pepperPath, []byte("pepper-requires-16-bytes!!"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := auth.Update(usersPath, func(*auth.UsersFile) error { return nil }); err != nil {
		t.Fatal(err)
	}
	eabPath := filepath.Join(dir, "eab.key")
	storage := filepath.Join(dir, "acme")
	parse := func(eab string) *config.Config {
		t.Helper()
		if err := os.WriteFile(eabPath, []byte(eab), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Parse(fmt.Appendf(nil, `version: 1
server:
  listen:
    network: tcp
    address: ":443"
  hosts: [llm.example.net]
  tls:
    acme:
      directory_url: https://ca.invalid/directory
      storage_dir: %s
      eab:
        key_id: kid-1
        mac_key_file: %s
auth:
  users_file: %s
  pepper_file: %s
servers:
  qa:
    url: http://127.0.0.1:8001
models:
  m1:
    upstream_model: M
    servers:
    - qa
`, storage, eabPath, usersPath, pepperPath))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	d, err := buildDaemon(parse("c2VjcmV0LW1hYy1rZXk\n"), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if d.certs == nil || d.certSource() == nil {
		t.Fatal("no ACME manager")
	}
	tc := d.tlsConfig
	if tc == nil || tc.GetCertificate == nil || tc.MinVersion != tls.VersionTLS12 || len(tc.Certificates) != 0 {
		t.Fatalf("tls config = %+v, want GetCertificate and TLS 1.2", tc)
	}
	if _, err := tc.GetCertificate(&tls.ClientHelloInfo{ServerName: "llm.example.net"}); err == nil {
		t.Fatal("a certificate before any issuance")
	}
	if fi, err := os.Stat(filepath.Join(storage, acme.IssuerDir("https://ca.invalid/directory"), "llm.example.net")); err != nil || !fi.IsDir() {
		t.Fatalf("domain directory not created before the sandbox: %v", err)
	}

	// A MAC key that is not base64url fails startup without echoing it.
	_, err = buildDaemon(parse("not*base64url!\n"), slog.New(slog.DiscardHandler))
	if err == nil || strings.Contains(err.Error(), "not*base64url!") {
		t.Fatalf("bad EAB key: %v", err)
	}
}

// oneConnListener hands http.Server one connection, then blocks until
// closed: the port-80 server is tested without binding a socket.
type oneConnListener struct {
	conn chan net.Conn
	done chan struct{}
	once sync.Once
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conn:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *oneConnListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *oneConnListener) Addr() net.Addr { return &net.TCPAddr{} }

func TestHTTP01ServerClosesAfterOneRequest(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	srv := newHTTP01Server(h, slog.New(slog.DiscardHandler))
	client, server := net.Pipe()
	ln := &oneConnListener{conn: make(chan net.Conn, 1), done: make(chan struct{})}
	ln.conn <- server
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close(); _ = client.Close() })

	_ = client.SetDeadline(time.Now().Add(10 * time.Second))
	go func() { _, _ = client.Write([]byte("GET /x HTTP/1.1\r\nHost: llm.example.net\r\n\r\n")) }()
	br := bufio.NewReader(client)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if !resp.Close {
		t.Fatal("response does not close the connection")
	}
	if _, err := br.ReadByte(); err != io.EOF {
		t.Fatalf("read after response = %v, want EOF: the connection stayed open", err)
	}
}

// sourceConn is a pipe that claims a TCP peer, for the per-source cap.
type sourceConn struct {
	net.Conn
	remote net.Addr
}

func (c sourceConn) RemoteAddr() net.Addr { return c.remote }

// One host holding connections open without sending a request cannot use up
// the port-80 server: its connections past the per-source cap are closed at
// once, and another host's validation fetch is still answered.
func TestHTTP01ServerPerSourceCap(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	srv := newHTTP01Server(h, slog.New(slog.DiscardHandler))
	ln := &oneConnListener{conn: make(chan net.Conn), done: make(chan struct{})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	dial := func(ip string) net.Conn {
		client, server := net.Pipe()
		t.Cleanup(func() { _ = client.Close() })
		ln.conn <- sourceConn{server, &net.TCPAddr{IP: net.ParseIP(ip), Port: 40000}}
		return client
	}
	for range http01MaxSourceConnections {
		dial("192.0.2.1")
	}

	// Well inside the header timeout, so only a refusal closes it this soon.
	over := dial("192.0.2.1")
	_ = over.SetReadDeadline(time.Now().Add(http01HeaderTimeout / 4))
	if _, err := over.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("connection past the per-source cap: read = %v, want EOF", err)
	}

	other := dial("198.51.100.7")
	_ = other.SetDeadline(time.Now().Add(10 * time.Second))
	go func() { _, _ = other.Write([]byte("GET /x HTTP/1.1\r\nHost: llm.example.net\r\n\r\n")) }()
	resp, err := http.ReadResponse(bufio.NewReader(other), nil)
	if err != nil {
		t.Fatalf("another source's request: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("another source's request: status %d", resp.StatusCode)
	}
}

func TestConnSource(t *testing.T) {
	l := &connLimit{perSource: 1}
	for _, tc := range []struct {
		addr net.Addr
		want string
	}{
		{&net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 1}, "192.0.2.1"},
		{&net.TCPAddr{IP: net.ParseIP("::ffff:192.0.2.1"), Port: 1}, "192.0.2.1"},
		{&net.TCPAddr{IP: net.ParseIP("2001:db8:1:2:aaaa::1"), Port: 1}, "2001:db8:1:2::/64"},
		{&net.TCPAddr{IP: net.ParseIP("2001:db8:1:2:bbbb::9"), Port: 2}, "2001:db8:1:2::/64"},
	} {
		if got := l.sourceOf(tc.addr); got != tc.want {
			t.Errorf("sourceOf(%v) = %q, want %q", tc.addr, got, tc.want)
		}
	}
	// An address that does not parse is counted, even with everything exempt.
	l.exempt = config.TrustedProxyPrefixes([]string{"0.0.0.0/0", "::/0"})
	if got := l.sourceOf(&net.UnixAddr{Name: "@x"}); got == "" {
		t.Error("unparsed peer escaped the per-source cap")
	}
}

// fakeConnFrom is the server end of a pipe that claims a TCP peer; the
// client end shows whether the limiter closed it.
func fakeConnFrom(t *testing.T, ip string) (server, client net.Conn) {
	t.Helper()
	c, s := net.Pipe()
	t.Cleanup(func() { _ = c.Close(); _ = s.Close() })
	return sourceConn{s, &net.TCPAddr{IP: net.ParseIP(ip), Port: 40000}}, c
}

func closedNow(c net.Conn) bool {
	_ = c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	_, err := c.Read(make([]byte, 1))
	return err == io.EOF
}

// Idle keep-alive connections from one host cannot hold every slot: at the
// cap the longest-idle one makes way, and only when none is idle is a new
// connection refused.
func TestConnLimitDisplacesIdle(t *testing.T) {
	l := limitConnections(&http.Server{}, 2, 0, nil)
	clock := time.Unix(0, 0)
	l.now = func() time.Time { clock = clock.Add(time.Second); return clock }
	a1, a1c := fakeConnFrom(t, "192.0.2.1")
	a2, a2c := fakeConnFrom(t, "192.0.2.1")
	for _, c := range []net.Conn{a1, a2} {
		l.state(c, http.StateNew)
		l.state(c, http.StateActive)
		l.state(c, http.StateIdle)
	}
	b, bc := fakeConnFrom(t, "198.51.100.7")
	l.state(b, http.StateNew)
	if closedNow(bc) {
		t.Fatal("new source refused while idle connections held the cap")
	}
	if !closedNow(a1c) || closedNow(a2c) {
		t.Fatal("the longest-idle connection was not the one closed")
	}
	l.state(a1, http.StateClosed) // net/http reports it; nothing is released twice
	l.state(b, http.StateActive)
	l.state(a2, http.StateActive)
	c, cc := fakeConnFrom(t, "203.0.113.9")
	l.state(c, http.StateNew)
	if !closedNow(cc) {
		t.Fatal("connection admitted over the cap with none idle")
	}
	l.state(c, http.StateClosed)
	if len(l.conns) != 2 {
		t.Fatalf("%d connections counted, want 2", len(l.conns))
	}
}

// closeRecorder records Close on the socket beneath a connection.
type closeRecorder struct {
	net.Conn
	closed atomic.Bool
}

func (c *closeRecorder) Close() error { c.closed.Store(true); return c.Conn.Close() }

// A displaced TLS connection's socket is closed before the new connection
// is admitted, beneath crypto/tls, so nothing waits on close_notify.
func TestConnLimitClosesDisplacedSocket(t *testing.T) {
	l := limitConnections(&http.Server{}, 1, 0, nil)
	raw, _ := fakeConnFrom(t, "192.0.2.1")
	rec := &closeRecorder{Conn: raw}
	idle := tls.Server(rec, &tls.Config{})
	l.state(idle, http.StateNew)
	l.state(idle, http.StateIdle)
	next, _ := fakeConnFrom(t, "198.51.100.7")
	l.state(next, http.StateNew)
	if !rec.closed.Load() {
		t.Fatal("displaced socket not closed by the time the new connection was admitted")
	}
}

// A source at its own cap displaces its own longest-idle connection, never
// another source's, and is refused only when none of its own is idle.
func TestConnLimitPerSourceDisplacesOwnIdle(t *testing.T) {
	l := limitConnections(&http.Server{}, 10, 2, nil)
	clock := time.Unix(0, 0)
	l.now = func() time.Time { clock = clock.Add(time.Second); return clock }
	other, otherc := fakeConnFrom(t, "198.51.100.7")
	l.state(other, http.StateNew)
	l.state(other, http.StateIdle)
	a1, a1c := fakeConnFrom(t, "192.0.2.1")
	a2, a2c := fakeConnFrom(t, "192.0.2.1")
	l.state(a1, http.StateNew)
	l.state(a1, http.StateIdle)
	l.state(a2, http.StateNew)
	l.state(a2, http.StateActive)
	a3, a3c := fakeConnFrom(t, "192.0.2.1")
	l.state(a3, http.StateNew)
	if closedNow(a3c) || !closedNow(a1c) || closedNow(a2c) || closedNow(otherc) {
		t.Fatal("at its cap the source did not displace exactly its own idle connection")
	}
	l.state(a3, http.StateActive)
	a4, a4c := fakeConnFrom(t, "192.0.2.1")
	l.state(a4, http.StateNew)
	if !closedNow(a4c) || closedNow(otherc) {
		t.Fatal("source with none idle admitted over its cap, or displaced another source")
	}
}

// A trusted proxy carries every client, so it is not capped per source.
func TestConnLimitExemptsTrustedProxy(t *testing.T) {
	l := limitConnections(&http.Server{}, 10, 1, config.TrustedProxyPrefixes([]string{"10.0.0.0/8", config.TrustedProxyUnix}))
	for range 3 {
		s, c := fakeConnFrom(t, "10.1.2.3")
		l.state(s, http.StateNew)
		if closedNow(c) {
			t.Fatal("trusted proxy capped per source")
		}
	}
	s1, _ := fakeConnFrom(t, "192.0.2.1")
	l.state(s1, http.StateNew)
	s2, c2 := fakeConnFrom(t, "192.0.2.1")
	l.state(s2, http.StateNew)
	if !closedNow(c2) {
		t.Fatal("untrusted source not capped")
	}
}

func TestIngressPerSource(t *testing.T) {
	cfg := &config.Config{}
	cfg.Server.MaxConnections = 1024
	cfg.Server.Listen.Network = "tcp"
	for maxConns, want := range map[int]int{1024: 128, 64: 16, 16: 16, 4: 4} {
		cfg.Server.MaxConnections = maxConns
		if got := ingressPerSource(cfg); got != want {
			t.Errorf("max_connections %d: per source %d, want %d", maxConns, got, want)
		}
	}
	cfg.Server.Listen.Network = "unix"
	if got := ingressPerSource(cfg); got != 0 {
		t.Errorf("unix: %d, want no per-source cap", got)
	}
}

func TestOnlyBindService(t *testing.T) {
	const status = "Name:\tmellomting\nCapInh:\t0000000000000000\n" +
		"CapPrm:\t%s\nCapEff:\t%s\nCapBnd:\t000001ffffffffff\nCapAmb:\t%s\nNoNewPrivs:\t1\n"
	for _, tc := range []struct {
		name, prm, amb string
		want           bool
	}{
		{"none", "0000000000000000", "0000000000000000", true},
		{"unit grant", "0000000000000400", "0000000000000400", true},
		{"setcap", "0000000000000400", "0000000000000000", true},
		{"root", "000001ffffffffff", "0000000000000000", false},
		{"other ambient", "0000000000001000", "0000000000001000", false},
		{"bind and more", "0000000000001400", "0000000000000400", false},
		{"garbage", "0000000000000400", "garbage", false},
	} {
		if got := onlyBindService(fmt.Sprintf(status, tc.prm, tc.prm, tc.amb)); got != tc.want {
			t.Errorf("%s: onlyBindService = %v, want %v", tc.name, got, tc.want)
		}
	}
	if onlyBindService("") {
		t.Error("empty status counted as the bind capability alone")
	}
}

// A manager that has returned is not reported as still running when the
// grace period has also run out.
func TestWaitCertsPrefersDone(t *testing.T) {
	done := make(chan struct{})
	close(done)
	grace, cancel := context.WithCancel(context.Background())
	cancel()
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	for range 100 {
		waitCerts(done, grace, nil, log)
	}
	if buf.Len() != 0 {
		t.Fatalf("warned about a stopped manager: %s", buf.String())
	}
}

// A user install keeps the binary under the home directory; a storage_dir
// that covers its directory would let the confined daemon replace it. The
// configuration file's directory is protected the same way.
func TestACMEStorageOverlapsExecutableAndConfig(t *testing.T) {
	home := t.TempDir()
	for _, d := range []string{".local/bin", ".config/mellomting", ".local/state/mellomting/acme"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	exe := filepath.Join(home, ".local/bin/mellomting")
	if err := os.WriteFile(exe, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	old := executablePath
	executablePath = func() (string, error) { return exe, nil }
	t.Cleanup(func() { executablePath = old })
	configPath := filepath.Join(home, ".config/mellomting/config.yaml")

	cfgFor := func(storage string) *config.Config {
		c := &config.Config{}
		c.Server.TLS.ACME = &config.ACME{StorageDir: filepath.Join(home, storage)}
		return c
	}
	if errs := acmeStorageOverlaps(cfgFor(".local"), configPath); len(errs) != 1 || !strings.Contains(errs[0].Error(), "contains the mellomting executable") {
		t.Fatalf("storage_dir above the executable: errs = %v", errs)
	}
	if errs := acmeStorageOverlaps(cfgFor(".config"), configPath); len(errs) != 1 || !strings.Contains(errs[0].Error(), "configuration file") {
		t.Fatalf("storage_dir above the configuration: errs = %v", errs)
	}
	// --config given relative to the working directory.
	t.Chdir(filepath.Join(home, ".config/mellomting"))
	if errs := acmeStorageOverlaps(cfgFor(".config"), "config.yaml"); len(errs) != 1 || !strings.Contains(errs[0].Error(), "configuration file") {
		t.Fatalf("relative configuration path above storage_dir: errs = %v", errs)
	}
	if errs := acmeStorageOverlaps(cfgFor(".local/state/mellomting/acme"), configPath); len(errs) != 0 {
		t.Fatalf("default storage_dir refused: %v", errs)
	}
}

func TestHTTP01Address(t *testing.T) {
	for ingress, want := range map[string]string{
		":443":              ":80",
		"0.0.0.0:443":       "0.0.0.0:80",
		"192.0.2.10:8443":   "192.0.2.10:80",
		"[2001:db8::1]:443": "[2001:db8::1]:80",
		"[::]:443":          "[::]:80",
	} {
		if got := http01Address(ingress); got != want {
			t.Errorf("http01Address(%q) = %q, want %q", ingress, got, want)
		}
	}
}

func TestCapabilitiesToDrop(t *testing.T) {
	const status = "Name:\tmellomting\nCapInh:\t0000000000000000\n" +
		"CapPrm:\t%s\nCapEff:\t%s\nCapBnd:\t000001ffffffffff\nCapAmb:\t%s\nNoNewPrivs:\t1\n"
	const none, bind = "0000000000000000", "0000000000000400"
	for _, tc := range []struct {
		name, prm, amb string
		euid           int
		want           bool
	}{
		{"nothing held", none, none, 1000, false},
		{"drop-in", bind, bind, 1000, true},
		{"setcap binary", bind, none, 1000, true},
		{"root", "000001ffffffffff", none, 0, false},
		{"root with the drop-in", bind, bind, 0, false},
		{"unreadable set", "garbage", none, 1000, true},
	} {
		if got := capabilitiesToDrop(fmt.Sprintf(status, tc.prm, tc.prm, tc.amb), tc.euid); got != tc.want {
			t.Errorf("%s: capabilitiesToDrop = %v, want %v", tc.name, got, tc.want)
		}
	}
	if !capabilitiesToDrop("", 1000) {
		t.Error("an unreadable status counted as holding nothing")
	}
}

// At the total cap a few hosts holding every slot with connections that
// never send a request cannot keep a new client out: the oldest
// unfinished connection of the heaviest source makes way, before any
// idle one, and a connection carrying a request never does
// (SECURITY_REVIEW_2026-12-01 S5/S8).
func TestConnLimitShedsHeaviestUnfinished(t *testing.T) {
	l := limitConnections(&http.Server{}, 4, 3, nil)
	clock := time.Unix(0, 0)
	l.now = func() time.Time { clock = clock.Add(time.Second); return clock }
	busy, busyc := fakeConnFrom(t, "198.51.100.7")
	l.state(busy, http.StateNew)
	l.state(busy, http.StateActive)
	idle, idlec := fakeConnFrom(t, "198.51.100.8")
	l.state(idle, http.StateNew)
	l.state(idle, http.StateIdle)
	s1, s1c := fakeConnFrom(t, "192.0.2.1")
	s2, s2c := fakeConnFrom(t, "192.0.2.1")
	l.state(s1, http.StateNew)
	l.state(s2, http.StateNew)

	n1, n1c := fakeConnFrom(t, "203.0.113.9")
	l.state(n1, http.StateNew)
	if closedNow(n1c) {
		t.Fatal("new client refused while a heavier source held unfinished connections")
	}
	if !closedNow(s1c) || closedNow(s2c) || closedNow(idlec) || closedNow(busyc) {
		t.Fatal("not the heaviest source's oldest unfinished connection that made way")
	}

	// The silent source now holds one, as many as the newcomer's: still
	// shed before the idle keep-alive.
	n2, n2c := fakeConnFrom(t, "203.0.113.10")
	l.state(n2, http.StateNew)
	if closedNow(n2c) || !closedNow(s2c) || closedNow(idlec) {
		t.Fatal("unfinished connection not shed before an idle one")
	}

	// No unfinished connection from a source at least as heavy: the idle
	// keep-alive goes, then nothing does.
	l.state(n1, http.StateActive)
	l.state(n2, http.StateActive)
	n3, n3c := fakeConnFrom(t, "203.0.113.11")
	l.state(n3, http.StateNew)
	if closedNow(n3c) || !closedNow(idlec) {
		t.Fatal("idle connection not displaced when no unfinished one was")
	}
	l.state(n3, http.StateActive)
	n4, n4c := fakeConnFrom(t, "203.0.113.12")
	l.state(n4, http.StateNew)
	if !closedNow(n4c) || closedNow(busyc) {
		t.Fatal("connection admitted over the cap by displacing an active one")
	}
}

// A heavy source's own new connection cannot push out a lighter source's
// unfinished one at the total cap.
func TestConnLimitHeavySourceCannotShedLighter(t *testing.T) {
	l := limitConnections(&http.Server{}, 3, 3, nil)
	clock := time.Unix(0, 0)
	l.now = func() time.Time { clock = clock.Add(time.Second); return clock }
	h1, _ := fakeConnFrom(t, "192.0.2.1")
	h2, _ := fakeConnFrom(t, "192.0.2.1")
	l.state(h1, http.StateNew)
	l.state(h1, http.StateActive)
	l.state(h2, http.StateNew)
	l.state(h2, http.StateActive)
	light, lightc := fakeConnFrom(t, "198.51.100.7")
	l.state(light, http.StateNew)
	h3, h3c := fakeConnFrom(t, "192.0.2.1")
	l.state(h3, http.StateNew)
	if !closedNow(h3c) || closedNow(lightc) {
		t.Fatal("heavier source displaced a lighter source's unfinished connection")
	}
}
