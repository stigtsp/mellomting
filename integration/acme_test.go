//go:build acme

// The Pebble tests drive the real binary through ACME issuance against
// Let's Encrypt's test CA. Each test starts its own Pebble and
// pebble-challtestsrv, because Pebble keeps everything in memory: a fresh
// instance makes the count of orders in its log exact for that test, and
// lets a test stop the CA. The binaries come from MELLOMTING_PEBBLE and
// MELLOMTING_PEBBLE_CHALLTESTSRV; without both the tests skip, so plain
// `go test -tags acme` stays harmless.
//
// HTTP-01 is always validated on port 80 and the binary has no knob to
// move it, so the host must let an unprivileged process bind port 80
// (CI lowers net.ipv4.ip_unprivileged_port_start) and the tests cannot run
// in parallel. challtestsrv answers every name with 127.0.0.1, which is
// how Pebble's validator reaches the binary's port-80 listener.
//
// The binary's renewal check runs on a fixed 10-minute tick, so the tests
// that renew by time take that long per renewal.
package integration

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"mellomting/internal/testsupport"
)

const (
	pebbleBinEnv = "MELLOMTING_PEBBLE"
	challBinEnv  = "MELLOMTING_PEBBLE_CHALLTESTSRV"

	// shortValidity is chosen against the binary's 10-minute tick. With
	// Pebble's ARI window spanning the whole lifetime, the renewal time
	// falls anywhere up to nine tenths of it (567 s), so the first tick
	// after an issuance that took under ~30 s always finds it due, and the
	// old certificate is still valid while the renewal completes.
	shortValidity = 630
	// longValidity is Pebble's default 90 days: nothing renews by time.
	longValidity = 7776000

	obtainWait = 3 * time.Minute
)

func TestPebbleObtainAndServe(t *testing.T) {
	p := startPebble(t, pebbleOpts{validity: longValidity})
	const domain = "obtain.mellomting.test"
	d := newACMEDaemon(t, p, domain)
	run := d.start()
	run.waitRecord(t, "acme certificate obtained", domain, 1, obtainWait)

	roots := p.roots(t)
	leaf, err := servedCert(d.addr, domain, roots, time.Time{})
	if err != nil {
		t.Fatalf("served chain does not verify against Pebble's root: %v", err)
	}
	if len(leaf.DNSNames) != 1 || leaf.DNSNames[0] != domain || leaf.Subject.CommonName != "" {
		t.Fatalf("certificate names: SAN %v CN %q, want only %s", leaf.DNSNames, leaf.Subject.CommonName, domain)
	}
	ka := dialKeepAlive(t, d.addr, domain, roots)
	if err := ka.ping(); err != nil {
		t.Fatalf("GET /healthz over the ACME certificate: %v", err)
	}
}

// TestPebbleRenewTwice watches two renewals in one process. A connection
// opened on the first certificate stays open and keeps answering across
// both, and new handshakes pick up each new certificate.
func TestPebbleRenewTwice(t *testing.T) {
	p := startPebble(t, pebbleOpts{validity: shortValidity})
	const domain = "renew.mellomting.test"
	d := newACMEDaemon(t, p, domain)
	run := d.start()
	rec := run.waitRecord(t, "acme certificate obtained", domain, 1, obtainWait)
	t.Logf("first certificate: renew_at %v", rec["renew_at"])

	roots := p.roots(t)
	first, err := servedCert(d.addr, domain, roots, time.Time{})
	if err != nil {
		t.Fatalf("first certificate: %v", err)
	}
	ka := dialKeepAlive(t, d.addr, domain, roots)
	serials := []string{first.SerialNumber.String()}

	// Two ticks plus the time each renewal takes.
	deadline := time.Now().Add(25 * time.Minute)
	for len(serials) < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Second)
		if run.exited() {
			t.Fatalf("serve exited: %s", run.stderr())
		}
		if err := ka.ping(); err != nil {
			t.Fatalf("keep-alive connection dropped after %d renewals: %v", len(serials)-1, err)
		}
		leaf, err := servedCert(d.addr, domain, roots, time.Time{})
		if err != nil {
			t.Logf("handshake: %v", err)
			continue
		}
		if s := leaf.SerialNumber.String(); s != serials[len(serials)-1] {
			serials = append(serials, s)
			t.Logf("renewal %d: serial %s, not after %v", len(serials)-1, s, leaf.NotAfter)
		}
	}
	if len(serials) < 3 {
		t.Fatalf("saw %d renewals in 25 minutes, want 2; log:\n%s", len(serials)-1, run.output())
	}
	if got := ka.peerSerial(); got != serials[0] {
		t.Fatalf("keep-alive connection presents serial %s, want the first certificate's %s", got, serials[0])
	}
	if n := run.countRecords("acme certificate obtained", domain); n != 3 {
		t.Fatalf("%d certificates obtained, want 3", n)
	}
	t.Logf("Pebble saw %d orders, %d of them replacements", p.orders(), p.replacements())
}

// TestPebbleARIReplaces moves the CA's renewal window into the past for a
// 90-day certificate, so nothing but ARI can make it due. The binary
// fetches ARI on the first cycle after a start (the fetch at issuance came
// with Retry-After: 6h), so it is restarted once to see the new window.
func TestPebbleARIReplaces(t *testing.T) {
	p := startPebble(t, pebbleOpts{validity: longValidity})
	const domain = "ari.mellomting.test"
	d := newACMEDaemon(t, p, domain)
	run := d.start()
	run.waitRecord(t, "acme certificate obtained", domain, 1, obtainWait)
	roots := p.roots(t)
	first, err := servedCert(d.addr, domain, roots, time.Time{})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	p.setRenewalWindow(t, first, now.Add(-2*time.Hour), now.Add(-time.Hour))
	run.stop()

	run = d.start()
	run.waitRecord(t, "acme renewal window changed", domain, 1, obtainWait)
	run.waitRecord(t, "acme certificate obtained", domain, 1, obtainWait)
	second, err := servedCert(d.addr, domain, roots, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if second.SerialNumber.Cmp(first.SerialNumber) == 0 {
		t.Fatal("serial unchanged after the ARI-driven renewal")
	}
	if p.replacements() < 1 {
		t.Fatalf("Pebble logged no replacement order; log:\n%s", p.proc.output())
	}
}

// TestPebbleOneDomainFails makes the first configured domain fail
// validation (its DNS answers SERVFAIL). Domains are taken in
// configuration order, so the ones after it still being issued shows a
// failure does not hold up the rest.
func TestPebbleOneDomainFails(t *testing.T) {
	p := startPebble(t, pebbleOpts{validity: longValidity})
	const bad, good1, good2 = "broken.mellomting.test", "one.mellomting.test", "two.mellomting.test"
	p.servfail(t, bad)
	d := newACMEDaemon(t, p, bad, good1, good2)
	run := d.start()
	run.waitRecord(t, "acme attempt failed", bad, 1, obtainWait)
	run.waitRecord(t, "acme certificate obtained", good1, 1, obtainWait)
	run.waitRecord(t, "acme certificate obtained", good2, 1, obtainWait)

	roots := p.roots(t)
	for _, dom := range []string{good1, good2} {
		if _, err := servedCert(d.addr, dom, roots, time.Time{}); err != nil {
			t.Fatalf("%s: %v", dom, err)
		}
	}
	// A handshake naming the failed domain gets the first configured
	// domain that has a certificate.
	leaf, err := servedCertAs(d.addr, bad, good1, roots)
	if err != nil {
		t.Fatalf("SNI %s: %v", bad, err)
	}
	if leaf.DNSNames[0] != good1 {
		t.Fatalf("SNI %s served %v, want %s", bad, leaf.DNSNames, good1)
	}
	if n := run.countRecords("acme certificate obtained", bad); n != 0 {
		t.Fatalf("a certificate was obtained for %s", bad)
	}
}

// TestPebbleOutage freezes the CA (SIGSTOP) across the renewal tick: the
// attempt fails, the old certificate keeps being served, and once the CA
// answers again `mellomting acme retry` renews.
//
// The CA is frozen rather than restarted because a restarted Pebble has
// forgotten the account, and registering again places a second order
// within the attempt. Initial, failed and recovering orders already fill
// the three an hour the ceiling allows, so a real restart could not
// recover inside the test; the ceiling would be doing its job.
func TestPebbleOutage(t *testing.T) {
	p := startPebble(t, pebbleOpts{validity: shortValidity})
	const domain = "outage.mellomting.test"
	d := newACMEDaemon(t, p, domain)
	run := d.start()
	run.waitRecord(t, "acme certificate obtained", domain, 1, obtainWait)
	roots := p.roots(t)
	first, err := servedCert(d.addr, domain, roots, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	// Verified as of a time inside its validity: by the time the attempt
	// fails the old certificate may have expired, and is still served.
	during := first.NotBefore.Add(time.Minute)

	p.proc.signal(t, syscall.SIGSTOP)
	t.Cleanup(func() { _ = p.proc.cmd.Process.Signal(syscall.SIGCONT) })

	deadline := time.Now().Add(15 * time.Minute)
	for run.countRecords("acme attempt failed", domain) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("no failed attempt while the CA was frozen; log:\n%s", run.output())
		}
		if run.exited() {
			t.Fatalf("serve exited: %s", run.stderr())
		}
		leaf, err := servedCert(d.addr, domain, roots, during)
		if err != nil {
			t.Fatalf("during the outage: %v", err)
		}
		if leaf.SerialNumber.Cmp(first.SerialNumber) != 0 {
			t.Fatalf("serial changed while the CA was frozen")
		}
		time.Sleep(10 * time.Second)
	}
	if leaf, err := servedCert(d.addr, domain, roots, during); err != nil || leaf.SerialNumber.Cmp(first.SerialNumber) != 0 {
		t.Fatalf("after the failed attempt the old certificate is not served: %v", err)
	}

	p.proc.signal(t, syscall.SIGCONT)
	if code, out, errOut := runACMECmd(t, d.bin, d.dir, 30*time.Second, "acme", "retry", "--config", d.cfg, domain); code != 0 {
		t.Fatalf("acme retry exit %d: %s %s", code, out, errOut)
	}
	run.waitRecord(t, "acme certificate obtained", domain, 2, obtainWait)
	second, err := servedCert(d.addr, domain, roots, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if second.SerialNumber.Cmp(first.SerialNumber) == 0 {
		t.Fatal("serial unchanged after recovery")
	}
}

// TestPebbleRestartLoop restarts the binary ten times within a minute
// while validation fails, killing it at varying points, some of them in
// the middle of an attempt. The persisted attempt record and the ceiling
// of three orders an hour must hold Pebble's count of orders to at most
// three.
func TestPebbleRestartLoop(t *testing.T) {
	p := startPebble(t, pebbleOpts{validity: longValidity})
	const domain = "loop.mellomting.test"
	p.servfail(t, domain)
	d := newACMEDaemon(t, p, domain)

	delaysMS := []int{500, 1000, 1500, 2000, 3000, 500, 1000, 1500, 2000, 3000}
	start := time.Now()
	for i, ms := range delaysMS {
		run := d.start()
		if !waitDial(d.addr, 10*time.Second) {
			t.Fatalf("run %d: ingress not up: %s", i, run.stderr())
		}
		time.Sleep(time.Duration(ms) * time.Millisecond)
		run.kill()
	}
	elapsed := time.Since(start)
	if elapsed > time.Minute {
		t.Errorf("ten restarts took %v, want under a minute", elapsed)
	}
	time.Sleep(2 * time.Second)
	n := p.orders()
	t.Logf("Pebble saw %d orders over 10 restarts in %v", n, elapsed.Round(time.Second))
	if n < 1 {
		t.Fatalf("no order reached Pebble; the loop proves nothing. Pebble log:\n%s", p.proc.output())
	}
	// A certificate issued on the first run would also keep the count
	// low, for the wrong reason.
	if strings.Contains(p.proc.output(), "Processing finalization") {
		t.Fatalf("an order reached finalize, so validation did not fail. Pebble log:\n%s", p.proc.output())
	}
	if n > 3 {
		t.Fatalf("%d orders in a restart loop, want at most 3", n)
	}
}

// TestPebbleResumeAfterFinalize kills the binary the moment Pebble starts
// processing its finalize request. Pebble finalizes asynchronously and
// answers with a processing order and Retry-After, so the binary is dead
// before it could download. The restarted binary must download the stored
// order's certificate without placing a second order.
func TestPebbleResumeAfterFinalize(t *testing.T) {
	p := startPebble(t, pebbleOpts{validity: longValidity, orderRetryAfter: 10})
	const domain = "resume.mellomting.test"
	d := newACMEDaemon(t, p, domain)
	run := d.start()
	if !p.proc.waitOutput("Processing finalization", obtainWait) {
		t.Fatalf("Pebble never saw a finalize; log:\n%s", p.proc.output())
	}
	run.kill()
	if run.countRecords("acme certificate obtained", domain) != 0 {
		t.Fatal("the first run downloaded the certificate before it was killed; the test cannot show a resume")
	}
	if n := p.orders(); n != 1 {
		t.Fatalf("%d orders before the restart, want 1", n)
	}

	run = d.start()
	run.waitRecord(t, "acme resuming a stored order", domain, 1, obtainWait)
	run.waitRecord(t, "acme certificate obtained", domain, 1, obtainWait)
	if _, err := servedCert(d.addr, domain, p.roots(t), time.Time{}); err != nil {
		t.Fatal(err)
	}
	if n := p.orders(); n != 1 {
		t.Fatalf("%d orders after resuming, want 1", n)
	}
}

// --- Pebble ---

type pebbleOpts struct {
	validity        uint64 // seconds
	orderRetryAfter int    // Retry-After on a processing order, seconds; default 1
}

type pebble struct {
	acmeAddr, mgmtAddr string
	challMgmt          string
	caPEM              []byte       // Pebble's own HTTPS certificate
	client             *http.Client // trusts caPEM
	proc               *acmeProc
}

func pebbleBinaries(t *testing.T) (string, string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skipf("the Pebble tests need Linux; skipping on %s", runtime.GOOS)
	}
	pb, cb := os.Getenv(pebbleBinEnv), os.Getenv(challBinEnv)
	if pb == "" || cb == "" {
		t.Skipf("set %s and %s to the pebble and pebble-challtestsrv binaries", pebbleBinEnv, challBinEnv)
	}
	// Fail rather than skip: with Pebble provided, a host that cannot
	// bind port 80 is a broken setup, not an unsupported one.
	ln, err := net.Listen("tcp", ":80")
	if err != nil {
		t.Fatalf("cannot bind port 80 (lower net.ipv4.ip_unprivileged_port_start to 80): %v", err)
	}
	_ = ln.Close()
	return pb, cb
}

func startPebble(t *testing.T, opts pebbleOpts) *pebble {
	t.Helper()
	pebbleBin, challBin := pebbleBinaries(t)
	dir := t.TempDir()

	// Pebble's own HTTPS certificate; it is also the binary's
	// ca_root_file, as an operator's private CA root would be.
	certPath, keyPath := testsupport.WriteSelfSignedCert(t, dir, testsupport.CertOptions{
		CommonName: "pebble", DNSNames: []string{"localhost"}, IPs: []string{"127.0.0.1"},
	})
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)

	p := &pebble{
		acmeAddr:  freeLoopbackAddr(t),
		mgmtAddr:  freeLoopbackAddr(t),
		challMgmt: freeLoopbackAddr(t),
		caPEM:     certPEM,
		client: &http.Client{
			Timeout:   10 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}},
		},
	}
	dnsAddr := freeLoopbackAddr(t)

	chall := startACMEProc(t, "", nil, challBin,
		"-management", p.challMgmt,
		"-dnsserver", dnsAddr,
		"-defaultIPv4", "127.0.0.1",
		"-defaultIPv6", "",
		"-http01", "", "-https01", "", "-tlsalpn01", "", "-doh", "")
	if !waitDial(p.challMgmt, 30*time.Second) || !waitDial(dnsAddr, 30*time.Second) {
		t.Fatalf("challtestsrv did not start: %s", chall.output())
	}

	orderRA := opts.orderRetryAfter
	if orderRA == 0 {
		orderRA = 1
	}
	cfg := map[string]any{"pebble": map[string]any{
		"listenAddress":                  p.acmeAddr,
		"managementListenAddress":        p.mgmtAddr,
		"certificate":                    certPath,
		"privateKey":                     keyPath,
		"httpPort":                       80,
		"tlsPort":                        loopbackPort(t),
		"ocspResponderURL":               "",
		"externalAccountBindingRequired": false,
		"keyAlgorithm":                   "ecdsa",
		"retryAfter":                     map[string]int{"authz": 1, "order": orderRA},
		"profiles": map[string]any{
			"default": map[string]any{"description": "mellomting test", "validityPeriod": opts.validity},
		},
	}}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "pebble-config.json")
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"PEBBLE_VA_NOSLEEP=1",      // no random 0-15 s pause before validating
		"PEBBLE_VA_ALWAYS_VALID=0", // really fetch the challenge from port 80
		"PEBBLE_WFE_NONCEREJECT=0", // rejected nonces would spend the binary's rate limit
		"PEBBLE_AUTHZREUSE=0",      // every order validates, renewals included
	}
	p.proc = startACMEProc(t, "", env, pebbleBin, "-config", cfgPath, "-dnsserver", dnsAddr)
	ok := waitFor(30*time.Second, 200*time.Millisecond, func() bool {
		resp, err := p.client.Get("https://" + p.acmeAddr + "/dir")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	if !ok {
		t.Fatalf("Pebble did not start: %s", p.proc.output())
	}
	return p
}

func (p *pebble) directoryURL() string { return "https://" + p.acmeAddr + "/dir" }

// roots returns the root Pebble issues under. It is generated at Pebble's
// start, so it is fetched from the management interface.
func (p *pebble) roots(t *testing.T) *x509.CertPool {
	t.Helper()
	resp, err := p.client.Get("https://" + p.mgmtAddr + "/roots/0")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("Pebble root: status %d, %v", resp.StatusCode, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(body) {
		t.Fatalf("Pebble root is not PEM: %q", body)
	}
	return pool
}

// orders counts the orders Pebble created. The log line names no domain;
// each test's Pebble is its own, so the count is that test's.
func (p *pebble) orders() int { return strings.Count(p.proc.output(), "Added order ") }

func (p *pebble) replacements() int { return strings.Count(p.proc.output(), "is a replacement of") }

func (p *pebble) servfail(t *testing.T, host string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"host": host})
	resp, err := http.Post("http://"+p.challMgmt+"/set-servfail", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("challtestsrv set-servfail: status %d", resp.StatusCode)
	}
}

// setRenewalWindow overrides Pebble's ARI answer for cert.
func (p *pebble) setRenewalWindow(t *testing.T, cert *x509.Certificate, start, end time.Time) {
	t.Helper()
	ari, _ := json.Marshal(map[string]any{"suggestedWindow": map[string]string{
		"start": start.Format(time.RFC3339), "end": end.Format(time.RFC3339),
	}})
	body, _ := json.Marshal(map[string]string{
		"Certificate": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})),
		"ARIResponse": string(ari),
	})
	resp, err := p.client.Post("https://"+p.mgmtAddr+"/set-renewal-info/", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Pebble set-renewal-info: status %d", resp.StatusCode)
	}
}

// --- the binary ---

type acmeDaemon struct {
	bin, dir, cfg, addr string
	t                   *testing.T
}

// newACMEDaemon builds the binary, runs init against a fake model server
// and adds tls.acme for domains, pointed at p.
func newACMEDaemon(t *testing.T, p *pebble, domains ...string) *acmeDaemon {
	t.Helper()
	d := &acmeDaemon{t: t, bin: buildACMEBinary(t), addr: freeLoopbackAddr(t)}
	d.dir = filepath.Join(t.TempDir(), "work")
	if err := os.Mkdir(d.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	d.cfg = filepath.Join(d.dir, "config.yaml")
	backend := testsupport.FakeModelsServer(t, "qwen3.8-27b")
	if code, _, errOut := runACMECmd(t, d.bin, d.dir, 60*time.Second,
		"init", "--server", backend.URL, "--listen", d.addr, "--config", d.cfg); code != 0 {
		t.Fatalf("init exit %d: %s", code, errOut)
	}

	caFile := filepath.Join(d.dir, "pebble-ca.pem")
	if err := os.WriteFile(caFile, p.caPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	storage := filepath.Join(d.dir, "acme")
	if err := os.Mkdir(storage, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(d.cfg)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	server, ok := doc["server"].(map[string]any)
	if !ok {
		t.Fatalf("init wrote no server section:\n%s", raw)
	}
	server["admin_socket"] = filepath.Join(d.dir, "admin.sock")
	server["tls"] = map[string]any{"acme": map[string]any{
		"domains":       domains,
		"directory_url": p.directoryURL(),
		"storage_dir":   storage,
		"ca_root_file":  caFile,
	}}
	out, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.cfg, out, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runACMECmd(t, d.bin, d.dir, 30*time.Second, "config", "check", "--config", d.cfg); code != 0 {
		t.Fatalf("config check exit %d: %s\n%s", code, errOut, out)
	}
	return d
}

func (d *acmeDaemon) start() *acmeProc {
	d.t.Helper()
	return startACMEProc(d.t, d.dir, nil, d.bin, "serve", "--config", d.cfg)
}

// buildACMEBinary compiles the binary without cgo: serve refuses tls.acme
// in a cgo build, which cannot drop the port-binding capability from every
// thread.
func buildACMEBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "mellomting")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-o", bin, "./cmd/mellomting")
	cmd.Dir = filepath.Dir(wd)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v: %s", err, out)
	}
	return bin
}

func runACMECmd(t *testing.T, bin, dir string, timeout time.Duration, args ...string) (int, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var outB, errB bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = &outB, &errB
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return -1, outB.String(), errB.String() + " (timeout)"
	case errors.As(err, &ee):
		return ee.ExitCode(), outB.String(), errB.String()
	case err != nil:
		t.Fatalf("exec %v: %v", args, err)
	}
	return 0, outB.String(), errB.String()
}

// --- processes ---

// acmeProc is a background process whose stdout is kept for inspection;
// for serve that is the structured log.
type acmeProc struct {
	cmd  *exec.Cmd
	out  syncBuffer
	err  syncBuffer
	done chan struct{}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startACMEProc(t *testing.T, dir string, env []string, bin string, args ...string) *acmeProc {
	t.Helper()
	p := &acmeProc{cmd: exec.Command(bin, args...), done: make(chan struct{})}
	p.cmd.Dir = dir
	p.cmd.Env = append(os.Environ(), env...)
	p.cmd.Stdout = &p.out
	p.cmd.Stderr = &p.err
	if err := p.cmd.Start(); err != nil {
		t.Fatalf("start %s: %v", bin, err)
	}
	go func() { _ = p.cmd.Wait(); close(p.done) }()
	t.Cleanup(p.stop)
	return p
}

func (p *acmeProc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *acmeProc) signal(t *testing.T, sig os.Signal) {
	t.Helper()
	if err := p.cmd.Process.Signal(sig); err != nil {
		t.Fatalf("signal %v: %v", sig, err)
	}
}

// stop ends the process with SIGTERM, then SIGKILL. A process stopped by
// SIGSTOP is continued first so it can act on the SIGTERM.
func (p *acmeProc) stop() {
	if p.exited() {
		return
	}
	_ = p.cmd.Process.Signal(syscall.SIGCONT)
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(15 * time.Second):
		p.kill()
	}
}

func (p *acmeProc) kill() {
	_ = p.cmd.Process.Kill()
	<-p.done
}

// output is everything the process wrote, stderr after stdout.
func (p *acmeProc) output() string { return p.out.String() + p.err.String() }

func (p *acmeProc) stderr() string { return p.err.String() }

// waitOutput polls closely: the resume test kills the binary as soon as
// Pebble reports the finalize.
func (p *acmeProc) waitOutput(substr string, timeout time.Duration) bool {
	return waitFor(timeout, 2*time.Millisecond, func() bool { return strings.Contains(p.out.String(), substr) })
}

// records returns serve's log records with this message and, when domain
// is set, this domain.
func (p *acmeProc) records(msg, domain string) []map[string]any {
	var out []map[string]any
	for _, line := range strings.Split(p.out.String(), "\n") {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		if m, _ := rec["msg"].(string); !strings.HasPrefix(m, msg) {
			continue
		}
		if dom, _ := rec["domain"].(string); domain != "" && dom != domain {
			continue
		}
		out = append(out, rec)
	}
	return out
}

func (p *acmeProc) countRecords(msg, domain string) int { return len(p.records(msg, domain)) }

// waitRecord waits for the nth record whose message starts with msg.
func (p *acmeProc) waitRecord(t *testing.T, msg, domain string, n int, timeout time.Duration) map[string]any {
	t.Helper()
	var rec map[string]any
	ok := waitFor(timeout, 250*time.Millisecond, func() bool {
		if rs := p.records(msg, domain); len(rs) >= n {
			rec = rs[n-1]
			return true
		}
		return p.exited()
	})
	if !ok || rec == nil {
		t.Fatalf("no %q record #%d for %s within %v; log:\n%s", msg, n, domain, timeout, p.output())
	}
	return rec
}

// --- TLS clients ---

func servedCert(addr, domain string, roots *x509.CertPool, at time.Time) (*x509.Certificate, error) {
	cfg := &tls.Config{ServerName: domain, RootCAs: roots}
	if !at.IsZero() {
		cfg.Time = func() time.Time { return at }
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, cfg)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return conn.ConnectionState().PeerCertificates[0], nil
}

// servedCertAs sends sni and verifies the chain as a certificate for want.
// Verification is moved into VerifyConnection, not dropped.
func servedCertAs(addr, sni, want string, roots *x509.CertPool) (*x509.Certificate, error) {
	cfg := &tls.Config{
		ServerName:         sni,
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			inter := x509.NewCertPool()
			for _, c := range cs.PeerCertificates[1:] {
				inter.AddCert(c)
			}
			_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{DNSName: want, Roots: roots, Intermediates: inter})
			return err
		},
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, cfg)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return conn.ConnectionState().PeerCertificates[0], nil
}

// keepAlive is one TLS connection carrying HTTP/1.1 requests by hand, so a
// connection the server closed shows as an error instead of being
// silently replaced by a transport.
type keepAlive struct {
	conn *tls.Conn
	br   *bufio.Reader
	host string
}

func dialKeepAlive(t *testing.T, addr, domain string, roots *x509.CertPool) *keepAlive {
	t.Helper()
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, &tls.Config{ServerName: domain, RootCAs: roots})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &keepAlive{conn: conn, br: bufio.NewReader(conn), host: domain}
}

func (k *keepAlive) ping() error {
	_ = k.conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := fmt.Fprintf(k.conn, "GET /healthz HTTP/1.1\r\nHost: %s\r\n\r\n", k.host); err != nil {
		return err
	}
	resp, err := http.ReadResponse(k.br, nil)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Close {
		return fmt.Errorf("status %d, close %v", resp.StatusCode, resp.Close)
	}
	return nil
}

func (k *keepAlive) peerSerial() string {
	return k.conn.ConnectionState().PeerCertificates[0].SerialNumber.String()
}

// --- helpers ---

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func loopbackPort(t *testing.T) int {
	t.Helper()
	ta, err := net.ResolveTCPAddr("tcp", freeLoopbackAddr(t))
	if err != nil {
		t.Fatal(err)
	}
	return ta.Port
}

func waitDial(addr string, timeout time.Duration) bool {
	return waitFor(timeout, 100*time.Millisecond, func() bool {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	})
}

func waitFor(timeout, every time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(every)
	}
}
