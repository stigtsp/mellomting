package acme

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	acmez "github.com/mholt/acmez/v3/acme"
)

type testEnv struct {
	t     *testing.T
	clock *fakeClock
	ca    *fakeCA
	dir   string
	logs  *logBuffer
}

func newEnv(t *testing.T) *testEnv {
	clock := newFakeClock()
	return &testEnv{t: t, clock: clock, ca: newFakeCA(t, clock), dir: t.TempDir(), logs: &logBuffer{}}
}

func (e *testEnv) store(domains ...string) *Store {
	e.t.Helper()
	s, err := OpenStore(e.dir, e.ca.directoryURL(), domains)
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *testEnv) config(s *Store, client *http.Client, domains ...string) Config {
	return Config{
		Domains:      domains,
		DirectoryURL: e.ca.directoryURL(),
		Store:        s,
		HTTPClient:   client,
		Log:          slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Now:          e.clock.Now,
	}
}

// manager opens the store and builds a manager whose CA is the fake, wired
// so the fake validates through the real port-80 handler.
func (e *testEnv) manager(domains ...string) (*Manager, *Store) {
	e.t.Helper()
	s := e.store(domains...)
	return e.managerFrom(e.config(s, e.ca.client(), domains...)), s
}

func (e *testEnv) managerFrom(cfg Config) *Manager {
	e.t.Helper()
	m, err := NewManager(cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	m.rnd = func(d time.Duration) time.Duration { return d / 2 }
	m.pause = time.Millisecond
	e.ca.validate = HTTPHandler(cfg.Domains, 443, m)
	return m
}

// storeCert saves a certificate signed by the fake CA as if a previous run
// had obtained it.
func (e *testEnv) storeCert(s *Store, domain string, notBefore, notAfter time.Time) []byte {
	e.t.Helper()
	chain, key, leaf := e.ca.issue(domain, notBefore, notAfter)
	meta := CertMeta{NotAfter: leaf.NotAfter, RenewAt: RenewalTime(leaf.NotBefore, leaf.NotAfter, nil, func(d time.Duration) time.Duration { return 0 })}
	if err := s.SaveCert(domain, chain, key, meta); err != nil {
		e.t.Fatal(err)
	}
	return leaf.Raw
}

func served(t *testing.T, m *Manager, sni string) []byte {
	t.Helper()
	c, err := m.GetCertificate(&tls.ClientHelloInfo{ServerName: sni})
	if err != nil {
		t.Fatalf("GetCertificate(%q): %v", sni, err)
	}
	return c.Certificate[0]
}

func statusOf(t *testing.T, m *Manager, domain string) DomainStatus {
	t.Helper()
	for _, s := range m.Status() {
		if s.Domain == domain {
			return s
		}
	}
	t.Fatalf("no status for %s", domain)
	return DomainStatus{}
}

const day90 = 90 * 24 * time.Hour

func TestIssueOnFirstRun(t *testing.T) {
	e := newEnv(t)
	m, s := e.manager("api.example.net")
	m.cycle(context.Background())

	if n := e.ca.orderCount(); n != 1 {
		t.Fatalf("orders = %d, want 1", n)
	}
	cert, meta, _, err := s.LoadCert("api.example.net")
	if err != nil {
		t.Fatalf("stored certificate: %v\n%s", err, e.logs)
	}
	account, _, err := s.LoadAccount()
	if err != nil {
		t.Fatal(err)
	}
	signer := account.(*ecdsa.PrivateKey)
	leaf := cert.PrivateKey.(*ecdsa.PrivateKey)
	if signer.Curve != elliptic.P384() || leaf.Curve != elliptic.P384() || signer.Equal(leaf) {
		t.Fatal("want distinct P-384 account and certificate keys")
	}
	if got := served(t, m, "api.example.net"); string(got) != string(cert.Certificate[0]) {
		t.Fatal("served certificate is not the stored one")
	}
	if meta.ARI == nil || meta.RenewAt.IsZero() {
		t.Fatalf("metadata lacks the ARI window or renewal time: %+v", meta)
	}
	if _, ok := s.LoadOrder("api.example.net"); ok {
		t.Fatal("order.json left behind after a stored certificate")
	}
	a, _ := s.LoadAttempts("api.example.net", e.clock.Now())
	if a.Failures != 0 || len(a.Orders) != 1 {
		t.Fatalf("attempts = %+v, want no failures and one order", a)
	}
	st := statusOf(t, m, "api.example.net")
	if !st.NotAfter.Equal(cert.Leaf.NotAfter) || !st.RenewAt.Equal(meta.RenewAt) || st.LastError != "" {
		t.Fatalf("status = %+v", st)
	}

	// Later cycles before the renewal time order nothing.
	for range 6 {
		e.clock.Advance(10 * time.Minute)
		m.cycle(context.Background())
	}
	if n := e.ca.orderCount(); n != 1 {
		t.Fatalf("orders after more cycles = %d, want 1", n)
	}
	if !strings.Contains(e.logs.String(), `"msg":"acme certificate obtained"`) {
		t.Fatalf("no issuance log line:\n%s", e.logs)
	}
}

// A misconfigured CA's Link headers must not make the download follow them:
// acmez would fetch every rel="up" and rel="alternate", loops included.
func TestCertificateLinksNotFollowed(t *testing.T) {
	e := newEnv(t)
	e.ca.certLinks = true
	m, s := e.manager("api.example.net")
	m.cycle(context.Background())

	if n := e.ca.count(func() int { return e.ca.certFetches }); n != 1 {
		t.Fatalf("certificate fetched %d times, want 1", n)
	}
	cert, _, _, err := s.LoadCert("api.example.net")
	if err != nil {
		t.Fatalf("stored certificate: %v\n%s", err, e.logs)
	}
	if len(cert.Certificate) != 2 {
		t.Fatalf("stored chain holds %d certificates, want the 2 delivered", len(cert.Certificate))
	}
}

// A newOrder whose response is lost may still have created an order; acmez
// sends it again on its own, which would place orders the ceilings never
// counted.
func TestLostNewOrderNotResent(t *testing.T) {
	e := newEnv(t)
	e.ca.dropNewOrders = 2
	m, s := e.manager("api.example.net")
	m.cycle(context.Background())

	if n := e.ca.orderCount(); n != 1 {
		t.Fatalf("orders at the CA = %d, want 1", n)
	}
	a, _ := s.LoadAttempts("api.example.net", e.clock.Now())
	if len(a.Orders) != 1 || a.Failures != 1 {
		t.Fatalf("attempts = %+v, want one order recorded and one failure", a)
	}
	if m.classify(errOrderNotGranted) != classTransient {
		t.Fatal("an unsent newOrder classified as a CA answer")
	}
}

// A badNonce refusal created no order, so acmez's re-signed retry goes
// through within the same grant.
func TestBadNonceNewOrderRetried(t *testing.T) {
	e := newEnv(t)
	e.ca.badNonceOrders = 2
	m, s := e.manager("api.example.net")
	m.cycle(context.Background())

	if n := e.ca.orderCount(); n != 1 {
		t.Fatalf("orders at the CA = %d, want 1\n%s", n, e.logs)
	}
	if _, _, _, err := s.LoadCert("api.example.net"); err != nil {
		t.Fatalf("no certificate after badNonce retries: %v\n%s", err, e.logs)
	}
}

func TestNoOrderWithValidCert(t *testing.T) {
	e := newEnv(t)
	s := e.store("api.example.net")
	now := e.clock.Now()
	raw := e.storeCert(s, "api.example.net", now.Add(-24*time.Hour), now.Add(day90-24*time.Hour))
	m := e.managerFrom(e.config(s, e.ca.client(), "api.example.net"))
	for range 3 {
		m.cycle(context.Background())
		e.clock.Advance(10 * time.Minute)
	}
	if n := e.ca.orderCount(); n != 0 {
		t.Fatalf("orders = %d, want 0", n)
	}
	if string(served(t, m, "api.example.net")) != string(raw) {
		t.Fatal("stored certificate not served")
	}
}

func TestAttemptsWrittenBeforeOrder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	e := newEnv(t)
	s := e.store("api.example.net")
	dir := filepath.Join(e.dir, IssuerDir(e.ca.directoryURL()), "api.example.net")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	m := e.managerFrom(e.config(s, e.ca.client(), "api.example.net"))
	m.cycle(context.Background())
	if n := e.ca.requestCount(); n != 0 {
		t.Fatalf("CA saw %d requests although the attempt could not be recorded", n)
	}
	st := statusOf(t, m, "api.example.net")
	if st.LastError == "" || !st.NextAttempt.After(e.clock.Now()) {
		t.Fatalf("status = %+v, want an error and a backoff", st)
	}
	// The backoff holds in memory although it could not be written.
	m.cycle(context.Background())
	if n := e.ca.requestCount(); n != 0 {
		t.Fatalf("CA saw %d requests during the backoff", n)
	}
}

func TestResumeInterruptedOrder(t *testing.T) {
	e := newEnv(t)
	m, s := e.manager("api.example.net")
	e.ca.set(func() { e.ca.dropAfterFinal = true })
	m.cycle(context.Background())
	if _, err := os.Stat(filepath.Join(e.dir, IssuerDir(e.ca.directoryURL()), "api.example.net", fileCert)); err == nil {
		t.Fatal("certificate stored although the download never happened")
	}
	if _, ok := s.LoadOrder("api.example.net"); !ok {
		t.Fatal("order.json not kept after an interrupted finalize")
	}
	st := statusOf(t, m, "api.example.net")
	if st.LastError == "" {
		t.Fatal("interrupted attempt not reported")
	}

	e.ca.set(func() { e.ca.down = false })
	e.clock.Advance(Backoff(1))
	m.cycle(context.Background())
	if n := e.ca.orderCount(); n != 1 {
		t.Fatalf("orders = %d, want 1 (resumed, not reordered)", n)
	}
	if _, _, _, err := s.LoadCert("api.example.net"); err != nil {
		t.Fatalf("resumed certificate not stored: %v", err)
	}
	if _, ok := s.LoadOrder("api.example.net"); ok {
		t.Fatal("order.json left behind after resuming")
	}
	served(t, m, "api.example.net")
}

func TestResumeAcrossRestart(t *testing.T) {
	e := newEnv(t)
	m, _ := e.manager("api.example.net")
	e.ca.set(func() { e.ca.dropAfterFinal = true })
	m.cycle(context.Background())
	e.ca.set(func() { e.ca.down = false })

	s2 := e.store("api.example.net")
	m2 := e.managerFrom(e.config(s2, e.ca.client(), "api.example.net"))
	e.clock.Advance(Backoff(1))
	m2.cycle(context.Background())
	if n := e.ca.orderCount(); n != 1 {
		t.Fatalf("orders = %d, want 1", n)
	}
	served(t, m2, "api.example.net")
}

func TestReplacesFallback(t *testing.T) {
	e := newEnv(t)
	s := e.store("api.example.net")
	now := e.clock.Now()
	oldRaw := e.storeCert(s, "api.example.net", now.Add(-80*24*time.Hour), now.Add(10*24*time.Hour))
	m := e.managerFrom(e.config(s, e.ca.client(), "api.example.net"))
	e.ca.set(func() { e.ca.refuseReplaces = 1 })
	m.cycle(context.Background())

	old, _ := parseLeaf(oldRaw)
	id, _ := acmez.ARIUniqueIdentifier(old)
	e.ca.mu.Lock()
	reps := append([]string(nil), e.ca.replaces...)
	e.ca.mu.Unlock()
	if len(reps) != 2 || reps[0] != id || reps[1] != "" {
		t.Fatalf("replaces sent = %q, want [%q \"\"]", reps, id)
	}
	if n := e.ca.orderCount(); n != 1 {
		t.Fatalf("orders = %d, want 1", n)
	}
	if string(served(t, m, "api.example.net")) == string(oldRaw) {
		t.Fatal("still serving the old certificate")
	}
	a, _ := s.LoadAttempts("api.example.net", e.clock.Now())
	if len(a.Orders) != 2 {
		t.Fatalf("recorded orders = %d, want 2 (the refused one counts)", len(a.Orders))
	}
}

// A CA refuses a replacement in other words than alreadyReplaced: 403 when
// another account issued the old certificate, 404 when a reset private CA
// never saw it. Either gets exactly one order without replaces.
func TestReplacesFallbackOnOtherRefusals(t *testing.T) {
	for _, tc := range []struct {
		status int
		typ    string
	}{
		{http.StatusForbidden, "unauthorized"},
		{http.StatusNotFound, "malformed"},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			e := newEnv(t)
			s := e.store("api.example.net")
			now := e.clock.Now()
			oldRaw := e.storeCert(s, "api.example.net", now.Add(-80*24*time.Hour), now.Add(10*24*time.Hour))
			m := e.managerFrom(e.config(s, e.ca.client(), "api.example.net"))
			e.ca.set(func() { e.ca.refuseReplaces, e.ca.refuseStatus, e.ca.refuseType = 1, tc.status, tc.typ })
			m.cycle(context.Background())

			e.ca.mu.Lock()
			reps := append([]string(nil), e.ca.replaces...)
			e.ca.mu.Unlock()
			if len(reps) != 2 || reps[0] == "" || reps[1] != "" {
				t.Fatalf("replaces sent = %q, want one with and one without", reps)
			}
			if n := orderRequests(e.ca); n != 2 {
				t.Fatalf("order requests = %d, want 2", n)
			}
			if string(served(t, m, "api.example.net")) == string(oldRaw) {
				t.Fatal("still serving the old certificate")
			}
		})
	}
}

// A rate limit on an order with replaces says "later", not "not this
// replacement": ordering again without it would only hit the limit sooner.
func TestReplacesRateLimitedNoFallback(t *testing.T) {
	e := newEnv(t)
	s := e.store("api.example.net")
	now := e.clock.Now()
	e.storeCert(s, "api.example.net", now.Add(-80*24*time.Hour), now.Add(10*24*time.Hour))
	m := e.managerFrom(e.config(s, e.ca.client(), "api.example.net"))
	e.ca.set(func() {
		e.ca.refuseReplaces, e.ca.refuseStatus, e.ca.refuseType = 1, http.StatusTooManyRequests, "rateLimited"
		e.ca.replacesRA = "3600"
	})
	m.cycle(context.Background())
	if n := orderRequests(e.ca); n != 1 {
		t.Fatalf("order requests = %d, want 1: no fallback after a rate limit", n)
	}
	a, _ := s.LoadAttempts("api.example.net", e.clock.Now())
	if want := e.clock.Now().Add(time.Hour); !a.RetryAfter.Equal(want) {
		t.Fatalf("RetryAfter = %v, want %v", a.RetryAfter, want)
	}
}

func TestReplacesSentOnRenewal(t *testing.T) {
	e := newEnv(t)
	s := e.store("api.example.net")
	now := e.clock.Now()
	oldRaw := e.storeCert(s, "api.example.net", now.Add(-80*24*time.Hour), now.Add(10*24*time.Hour))
	m := e.managerFrom(e.config(s, e.ca.client(), "api.example.net"))
	m.cycle(context.Background())
	old, _ := parseLeaf(oldRaw)
	id, _ := acmez.ARIUniqueIdentifier(old)
	e.ca.mu.Lock()
	defer e.ca.mu.Unlock()
	if len(e.ca.replaces) != 1 || e.ca.replaces[0] != id {
		t.Fatalf("replaces = %q, want [%q]", e.ca.replaces, id)
	}
}

func TestFutureNotBefore(t *testing.T) {
	e := newEnv(t)
	s := e.store("api.example.net")
	now := e.clock.Now()
	oldRaw := e.storeCert(s, "api.example.net", now.Add(-80*24*time.Hour), now.Add(10*24*time.Hour))
	m := e.managerFrom(e.config(s, e.ca.client(), "api.example.net"))
	e.ca.set(func() { e.ca.notBeforeOffset = 5 * time.Minute })
	m.cycle(context.Background())

	if n := e.ca.orderCount(); n != 1 {
		t.Fatalf("orders = %d, want 1", n)
	}
	stored, _, _, err := s.LoadCert("api.example.net")
	if err != nil {
		t.Fatal(err)
	}
	if string(stored.Certificate[0]) == string(oldRaw) {
		t.Fatal("future certificate not stored")
	}
	if string(served(t, m, "api.example.net")) != string(oldRaw) {
		t.Fatal("future certificate served before its start time")
	}
	m, _ = e.manager("api.example.net")
	if string(served(t, m, "api.example.net")) != string(oldRaw) {
		t.Fatal("restart lost the current certificate")
	}
	e.clock.Advance(5 * time.Minute)
	if string(served(t, m, "api.example.net")) != string(stored.Certificate[0]) {
		t.Fatal("new certificate not served at its start time")
	}
	for range 6 {
		e.clock.Advance(10 * time.Minute)
		m.cycle(context.Background())
	}
	if n := e.ca.orderCount(); n != 1 {
		t.Fatalf("orders = %d, want 1 (never re-ordered)", n)
	}
}

func TestOneDomainFailing(t *testing.T) {
	e := newEnv(t)
	m, s := e.manager("bad.example.net", "good.example.net")
	e.ca.set(func() { e.ca.failValidation["bad.example.net"] = true })
	start := e.clock.Now()
	m.cycle(context.Background())

	if _, _, _, err := s.LoadCert("good.example.net"); err != nil {
		t.Fatalf("good domain not issued: %v", err)
	}
	a, _ := s.LoadAttempts("bad.example.net", e.clock.Now())
	if a.Failures != 1 || !a.NextAttempt.Equal(start.Add(Backoff(1))) {
		t.Fatalf("bad attempts = %+v, want one failure, next at +%v", a, Backoff(1))
	}
	if st := statusOf(t, m, "bad.example.net"); st.LastError == "" || !st.NextAttempt.Equal(a.NextAttempt) {
		t.Fatalf("bad status = %+v", st)
	}
	orders := e.ca.orderCount()

	e.clock.Advance(5 * time.Minute)
	m.cycle(context.Background())
	if n := e.ca.orderCount(); n != orders {
		t.Fatalf("ordered during the backoff: %d -> %d", orders, n)
	}

	e.clock.Advance(5 * time.Minute)
	m.cycle(context.Background())
	if n := e.ca.orderCount(); n != orders+1 {
		t.Fatalf("no retry after the backoff: %d -> %d", orders, n)
	}
	a, _ = s.LoadAttempts("bad.example.net", e.clock.Now())
	if a.Failures != 2 || !a.NextAttempt.Equal(e.clock.Now().Add(Backoff(2))) {
		t.Fatalf("second failure attempts = %+v", a)
	}
}

func TestRateLimitedRetryAfter(t *testing.T) {
	e := newEnv(t)
	m, s := e.manager("api.example.net")
	e.ca.set(func() { e.ca.orderRetryAfter = "7200" })
	m.cycle(context.Background())
	a, _ := s.LoadAttempts("api.example.net", e.clock.Now())
	if want := e.clock.Now().Add(2 * time.Hour); !a.NextAttempt.Equal(want) {
		t.Fatalf("next attempt = %v, want %v (the CA's Retry-After)", a.NextAttempt, want)
	}
	// Retry clears the backoff but not the CA's Retry-After.
	if err := m.Retry("api.example.net"); err != nil {
		t.Fatal(err)
	}
	e.ca.set(func() { e.ca.orderRetryAfter = "" })
	m.cycle(context.Background())
	if n := e.ca.count(func() int { return e.ca.refusedOrders + e.ca.newOrders }); n != 1 {
		t.Fatalf("order requests = %d, want 1: Retry must not override the CA", n)
	}
}

func TestOperatorErrorWaitsADay(t *testing.T) {
	e := newEnv(t)
	m, s := e.manager("api.example.net")
	e.ca.set(func() {
		e.ca.failValidation["api.example.net"] = true
		e.ca.failType = acmez.ProblemTypeUnauthorized
	})
	m.cycle(context.Background())
	a, _ := s.LoadAttempts("api.example.net", e.clock.Now())
	if want := e.clock.Now().Add(24 * time.Hour); !a.NextAttempt.Equal(want) {
		t.Fatalf("next attempt = %v, want %v for an unauthorized problem", a.NextAttempt, want)
	}
	if !strings.Contains(e.logs.String(), `"level":"ERROR"`) {
		t.Fatal("operator-class failure not logged as an error")
	}
}

func TestAccountReRegistered(t *testing.T) {
	e := newEnv(t)
	m, s := e.manager("a.example.net", "b.example.net")
	m.cycle(context.Background())
	key1, url1, err := s.LoadAccount()
	if err != nil || url1 == "" {
		t.Fatalf("account not stored: %v", err)
	}
	// A reset private CA: the stored account is unknown.
	e.ca.set(func() { e.ca.forgetAccounts = true })
	if err := os.Remove(filepath.Join(e.dir, IssuerDir(e.ca.directoryURL()), "a.example.net", fileCert)); err != nil {
		t.Fatal(err)
	}
	s2 := e.store("a.example.net", "b.example.net")
	m2 := e.managerFrom(e.config(s2, e.ca.client(), "a.example.net", "b.example.net"))
	m2.cycle(context.Background())
	key2, url2, err := s2.LoadAccount()
	if err != nil || url2 == url1 {
		t.Fatalf("account URL %q -> %q, err %v: want a new registration", url1, url2, err)
	}
	if !key1.(*ecdsa.PrivateKey).Equal(key2) {
		t.Fatal("re-registration generated a new account key")
	}
	if _, _, _, err := s2.LoadCert("a.example.net"); err != nil {
		t.Fatalf("not issued after re-registering: %v", err)
	}
}

func TestUnreadableAccountKeyEndsAttempt(t *testing.T) {
	e := newEnv(t)
	s := e.store("api.example.net")
	p := filepath.Join(e.dir, IssuerDir(e.ca.directoryURL()), fileAcctKey)
	if err := os.WriteFile(p, []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := e.managerFrom(e.config(s, e.ca.client(), "api.example.net"))
	m.cycle(context.Background())
	if n := e.ca.count(func() int { return e.ca.newAccounts }); n != 0 {
		t.Fatalf("registered %d accounts despite an unreadable key", n)
	}
	if b, _ := os.ReadFile(p); string(b) != "junk" {
		t.Fatal("unreadable account key was replaced")
	}
	a, _ := s.LoadAttempts("api.example.net", e.clock.Now())
	if a.Failures != 1 {
		t.Fatalf("attempts = %+v, want one failure", a)
	}
}

func TestRetry(t *testing.T) {
	e := newEnv(t)
	m, _ := e.manager("api.example.net")
	if err := m.Retry("other.example.net"); err == nil {
		t.Fatal("Retry accepted an unknown domain")
	}

	tick := make(chan time.Time)
	cycles := make(chan struct{}, 16)
	m.tick = tick
	m.onCycle = func() { cycles <- struct{}{} }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	e.ca.set(func() { e.ca.failValidation["api.example.net"] = true })
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	<-cycles
	if n := e.ca.orderCount(); n != 1 {
		t.Fatalf("orders = %d, want 1", n)
	}

	// After the failure, Retry brings the next attempt forward without
	// the clock moving.
	e.ca.set(func() {
		e.ca.failValidation["api.example.net"] = false
		e.ca.blockOrder = make(chan struct{})
		e.ca.enteredOrder = make(chan struct{}, 1)
	})
	if err := m.Retry("api.example.net"); err != nil {
		t.Fatal(err)
	}
	<-e.ca.enteredOrder
	// An order is in flight; a second Retry must not start another.
	if err := m.Retry("api.example.net"); err != nil {
		t.Fatal(err)
	}
	close(e.ca.blockOrder)
	<-cycles
	<-cycles // the wake from the second Retry
	if n := e.ca.orderCount(); n != 2 {
		t.Fatalf("orders = %d, want 2", n)
	}
	if mx := e.ca.count(func() int { return e.ca.maxInOrder }); mx != 1 {
		t.Fatalf("concurrent orders = %d, want 1", mx)
	}
	served(t, m, "api.example.net")
	cancel()
	<-done
}

func TestGetCertificateNormalization(t *testing.T) {
	e := newEnv(t)
	s := e.store("llm.example.net", "api.example.net")
	now := e.clock.Now()

	m0 := e.managerFrom(e.config(s, e.ca.client(), "llm.example.net", "api.example.net"))
	if _, err := m0.GetCertificate(&tls.ClientHelloInfo{}); err == nil {
		t.Fatal("GetCertificate succeeded with no certificate at all")
	}

	raw := e.storeCert(s, "api.example.net", now.Add(-time.Hour), now.Add(day90))
	m := e.managerFrom(e.config(s, e.ca.client(), "llm.example.net", "api.example.net"))
	for _, sni := range []string{"API.Example.NET.", "api.example.net", "", "unknown.example.org", "llm.example.net"} {
		if string(served(t, m, sni)) != string(raw) {
			t.Fatalf("SNI %q: wrong certificate", sni)
		}
	}
	raw2 := e.storeCert(s, "llm.example.net", now.Add(-time.Hour), now.Add(day90))
	m = e.managerFrom(e.config(s, e.ca.client(), "llm.example.net", "api.example.net"))
	if string(served(t, m, "")) != string(raw2) {
		t.Fatal("empty SNI did not get the first configured domain")
	}
	if string(served(t, m, "API.EXAMPLE.NET")) != string(raw) {
		t.Fatal("upper-case SNI did not get its own certificate")
	}
}

func TestPreviousIssuerServed(t *testing.T) {
	e := newEnv(t)
	now := e.clock.Now()
	old, err := OpenStore(e.dir, "https://old-ca.test/dir", []string{"api.example.net"})
	if err != nil {
		t.Fatal(err)
	}
	raw := e.storeCert(old, "api.example.net", now.Add(-time.Hour), now.Add(day90))
	m, _ := e.manager("api.example.net")
	if string(served(t, m, "api.example.net")) != string(raw) {
		t.Fatal("previous issuer's certificate not served")
	}
	m.cycle(context.Background())
	if n := e.ca.orderCount(); n != 1 {
		t.Fatalf("orders = %d, want 1 from the new issuer", n)
	}
	e.ca.mu.Lock()
	defer e.ca.mu.Unlock()
	if e.ca.replaces[0] != "" {
		t.Fatal("replaces sent for another issuer's certificate")
	}
}

func TestSwapRace(t *testing.T) {
	e := newEnv(t)
	s := e.store("api.example.net")
	now := e.clock.Now()
	e.storeCert(s, "api.example.net", now.Add(-time.Hour), now.Add(day90))
	m := e.managerFrom(e.config(s, e.ca.client(), "api.example.net"))
	cert, _, _, err := s.LoadCert("api.example.net")
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	swapped := make(chan struct{})
	go func() {
		defer close(swapped)
		for {
			select {
			case <-stop:
				return
			default:
				m.setCert("api.example.net", certEntry{cur: cert})
			}
		}
	}()
	errs := make(chan error, 1000)
	for range 1000 {
		go func() {
			_, err := m.GetCertificate(&tls.ClientHelloInfo{ServerName: "api.example.net"})
			errs <- err
		}()
	}
	for range 1000 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	close(stop)
	<-swapped
}

func TestNoSecretsLogged(t *testing.T) {
	e := newEnv(t)
	s := e.store("api.example.net")
	cfg := e.config(s, e.ca.client(), "api.example.net")
	mac := []byte("super-secret-eab-mac-key-0123456789")
	cfg.EABKeyID, cfg.EABMACKey = "kid-1", mac
	m := e.managerFrom(cfg)
	e.ca.set(func() { e.ca.eabKid, e.ca.eabKey = "kid-1", mac })

	// A failure whose detail echoes the key authorization, then success.
	e.ca.set(func() {
		e.ca.failValidation["api.example.net"] = true
		e.ca.echoKeyAuth = true
	})
	m.cycle(context.Background())
	e.ca.set(func() { e.ca.failValidation["api.example.net"] = false })
	if err := m.Retry("api.example.net"); err != nil {
		t.Fatal(err)
	}
	m.cycle(context.Background())
	if _, _, _, err := s.LoadCert("api.example.net"); err != nil {
		t.Fatalf("not issued: %v", err)
	}

	logs := e.logs.String()
	e.ca.mu.Lock()
	var secrets []string
	for _, o := range e.ca.orders {
		secrets = append(secrets, o.token)
	}
	e.ca.mu.Unlock()
	secrets = append(secrets, string(mac), base64.RawURLEncoding.EncodeToString(mac))
	for _, sec := range secrets {
		if strings.Contains(logs, sec) {
			t.Fatalf("log contains a secret %q:\n%s", sec, logs)
		}
	}
	if strings.Contains(logs, "-----BEGIN") || strings.Contains(logs, "PRIVATE KEY") {
		t.Fatalf("log contains PEM:\n%s", logs)
	}
	if st := statusOf(t, m, "api.example.net"); st.LastError != "" {
		t.Fatalf("last error not cleared: %q", st.LastError)
	}
	if !strings.Contains(logs, "acme attempt failed") {
		t.Fatalf("failure not logged:\n%s", logs)
	}
}

func TestStatusRedacted(t *testing.T) {
	e := newEnv(t)
	m, _ := e.manager("api.example.net")
	e.ca.set(func() {
		e.ca.failValidation["api.example.net"] = true
		e.ca.echoKeyAuth = true
	})
	m.cycle(context.Background())
	st := statusOf(t, m, "api.example.net")
	e.ca.mu.Lock()
	tok := e.ca.orders[1].token
	e.ca.mu.Unlock()
	if st.LastError == "" || strings.Contains(st.LastError, tok) {
		t.Fatalf("last error = %q", st.LastError)
	}
}

func TestThroughLimiter(t *testing.T) {
	e := newEnv(t)
	s := e.store("api.example.net")
	p, err := newPinnedTransport(e.ca.directoryURL(), inProcess{e.ca})
	if err != nil {
		t.Fatal(err)
	}
	p.bucket = newTokenBucket(50, 5)
	client := &http.Client{Transport: p}
	m := e.managerFrom(e.config(s, client, "api.example.net"))
	m.cycle(context.Background())
	if _, _, _, err := s.LoadCert("api.example.net"); err != nil {
		t.Fatalf("not issued through the pinned transport: %v", err)
	}
	// acmez got the caller's client, and the pinned transport is still
	// what reaches the CA.
	if m.client.HTTPClient != client || m.headers.inner != p {
		t.Fatal("the manager did not keep the given client and its limiter")
	}
}

func TestClockSkewLogged(t *testing.T) {
	e := newEnv(t)
	m, _ := e.manager("api.example.net")
	e.ca.set(func() { e.ca.dateOffset = 5 * time.Minute })
	m.cycle(context.Background())
	if !strings.Contains(e.logs.String(), "acme clock skew") {
		t.Fatalf("skew not logged:\n%s", e.logs)
	}
}

func TestNoSkewLogged(t *testing.T) {
	e := newEnv(t)
	m, _ := e.manager("api.example.net")
	m.cycle(context.Background())
	if strings.Contains(e.logs.String(), "acme clock skew") {
		t.Fatalf("skew logged without skew:\n%s", e.logs)
	}
}

func TestNewManagerRefusesClientWithoutTransport(t *testing.T) {
	e := newEnv(t)
	s := e.store("api.example.net")
	if _, err := NewManager(e.config(s, &http.Client{}, "api.example.net")); err == nil {
		t.Fatal("accepted a client with the default transport, which has no limiter")
	}
}

// A crash between the chain and key renames leaves the key in order.json
// only. Loading puts it back beside the chain, so a later order replacing
// order.json does not strand the served certificate.
func TestRecoveredKeyStored(t *testing.T) {
	e := newEnv(t)
	s := e.store("api.example.net")
	now := e.clock.Now()
	e.storeCert(s, "api.example.net", now.Add(-time.Hour), now.Add(day90))
	chain, key, _ := e.ca.issue("api.example.net", now, now.Add(day90))
	if err := s.SaveOrder("api.example.net", StoredOrder{URL: e.ca.base + "/order/1", Key: key, Created: now}); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(s.domainDir("api.example.net"), fileCert, chain); err != nil {
		t.Fatal(err)
	}
	e.managerFrom(e.config(s, e.ca.client(), "api.example.net"))
	_, otherKey, _ := e.ca.issue("api.example.net", now, now.Add(day90))
	if err := s.SaveOrder("api.example.net", StoredOrder{URL: e.ca.base + "/order/2", Key: otherKey, Created: now}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.LoadCert("api.example.net"); err != nil {
		t.Fatalf("certificate unloadable after the next order: %v", err)
	}
}

func TestStoredMetaRenewAtFallback(t *testing.T) {
	e := newEnv(t)
	s := e.store("api.example.net")
	now := e.clock.Now()
	chain, key, leaf := e.ca.issue("api.example.net", now.Add(-time.Hour), now.Add(day90))
	if err := s.SaveCert("api.example.net", chain, key, CertMeta{NotAfter: leaf.NotAfter}); err != nil {
		t.Fatal(err)
	}
	m := e.managerFrom(e.config(s, e.ca.client(), "api.example.net"))
	st := statusOf(t, m, "api.example.net")
	if st.RenewAt.IsZero() || !st.RenewAt.After(now) {
		t.Fatalf("renew_at = %v, want one computed from the lifetime", st.RenewAt)
	}
	m.cycle(context.Background())
	if n := e.ca.orderCount(); n != 0 {
		t.Fatalf("orders = %d, want 0", n)
	}
}

func parseLeaf(der []byte) (*x509.Certificate, error) { return x509.ParseCertificate(der) }

func TestResumeWithoutAnswerPlacesNoOrder(t *testing.T) {
	e := newEnv(t)
	m, s := e.manager("api.example.net")
	e.ca.set(func() { e.ca.dropAfterFinal = true })
	m.cycle(context.Background())
	// The stored order cannot be checked, so no new order may be placed in
	// its stead.
	e.ca.set(func() { e.ca.down, e.ca.orderGetErrors = false, 1 })
	e.clock.Advance(Backoff(1))
	m.cycle(context.Background())
	if n := e.ca.orderCount(); n != 1 {
		t.Fatalf("orders = %d, want 1", n)
	}
	if _, ok := s.LoadOrder("api.example.net"); !ok {
		t.Fatal("stored order dropped while its state was unknown")
	}
}

// seedOrders records orders placed before this run, as a previous process
// would have.
func (e *testEnv) seedOrders(s *Store, domain string, ago ...time.Duration) {
	e.t.Helper()
	var a Attempts
	for _, d := range ago {
		a.Orders = append(a.Orders, e.clock.Now().Add(-d))
	}
	if err := s.SaveAttempts(domain, a); err != nil {
		e.t.Fatal(err)
	}
}

func orderRequests(ca *fakeCA) int {
	return ca.count(func() int { return ca.newOrders + ca.refusedOrders })
}

func TestReplacesFallbackRespectsCeiling(t *testing.T) {
	e := newEnv(t)
	s := e.store("api.example.net")
	now := e.clock.Now()
	e.storeCert(s, "api.example.net", now.Add(-80*24*time.Hour), now.Add(10*24*time.Hour))
	e.seedOrders(s, "api.example.net", 40*time.Minute, 20*time.Minute)
	m := e.managerFrom(e.config(s, e.ca.client(), "api.example.net"))
	e.ca.set(func() { e.ca.refuseReplaces = 1 })
	m.cycle(context.Background())
	if n := orderRequests(e.ca); n != 1 {
		t.Fatalf("order requests = %d, want 1: the fallback would be a fourth order in the hour", n)
	}
	a, _ := s.LoadAttempts("api.example.net", e.clock.Now())
	if a.Failures != 1 || len(a.Orders) != 3 {
		t.Fatalf("attempts = %+v, want one failure and three orders", a)
	}
}

func TestReRegisterRespectsCeiling(t *testing.T) {
	e := newEnv(t)
	m, _ := e.manager("api.example.net")
	m.cycle(context.Background()) // registers and issues: one order
	e.ca.set(func() { e.ca.forgetAccounts = true })
	if err := os.Remove(filepath.Join(e.dir, IssuerDir(e.ca.directoryURL()), "api.example.net", fileCert)); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(time.Minute)
	s2 := e.store("api.example.net")
	e.seedOrders(s2, "api.example.net", 30*time.Minute, time.Minute)
	m2 := e.managerFrom(e.config(s2, e.ca.client(), "api.example.net"))
	m2.cycle(context.Background())
	if n := e.ca.orderCount(); n != 1 {
		t.Fatalf("orders = %d, want 1: the order after re-registering is over the ceiling", n)
	}
}

func TestStaleOrderDoesNotBlockRenewal(t *testing.T) {
	e := newEnv(t)
	m, s := e.manager("api.example.net")
	m.cycle(context.Background())
	cur, meta, _, err := s.LoadCert("api.example.net")
	if err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(meta.RenewAt.Sub(e.clock.Now()) + time.Minute)
	// order.json left behind for the certificate already served.
	keyPEM, _ := encodeKey(cur.PrivateKey)
	if err := s.SaveOrder("api.example.net", StoredOrder{URL: e.ca.base + "/order/1", Key: keyPEM, Created: e.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	m.cycle(context.Background())
	if n := e.ca.orderCount(); n != 2 {
		t.Fatalf("orders = %d, want 2: renewal blocked by a stale order", n)
	}
	if string(served(t, m, "api.example.net")) == string(cur.Certificate[0]) {
		t.Fatal("still serving the old certificate")
	}
	if _, ok := s.LoadOrder("api.example.net"); ok {
		t.Fatal("stale order not cleared")
	}
}

func TestResumeRenewal(t *testing.T) {
	e := newEnv(t)
	s := e.store("api.example.net")
	now := e.clock.Now()
	oldRaw := e.storeCert(s, "api.example.net", now.Add(-80*24*time.Hour), now.Add(10*24*time.Hour))
	m := e.managerFrom(e.config(s, e.ca.client(), "api.example.net"))
	e.ca.set(func() { e.ca.dropAfterFinal = true })
	m.cycle(context.Background())
	e.ca.set(func() { e.ca.down = false })
	e.clock.Advance(Backoff(1))
	m.cycle(context.Background())
	if n := e.ca.orderCount(); n != 1 {
		t.Fatalf("orders = %d, want 1 (resumed)", n)
	}
	if string(served(t, m, "api.example.net")) == string(oldRaw) {
		t.Fatal("resumed renewal not served")
	}
}

// interrupt leaves an order stored after finalize, with the CA reachable
// again but answering per setup.
func (e *testEnv) interrupt(m *Manager, setup func()) {
	e.ca.set(func() { e.ca.dropAfterFinal = true })
	m.cycle(context.Background())
	e.ca.set(func() {
		e.ca.down = false
		setup()
	})
}

func TestResumePlain404IsDefinitive(t *testing.T) {
	e := newEnv(t)
	m, s := e.manager("api.example.net")
	e.interrupt(m, func() { e.ca.orderGetPlain = true })
	e.clock.Advance(Backoff(1))
	m.cycle(context.Background())
	if n := e.ca.orderCount(); n != 2 {
		t.Fatalf("orders = %d, want 2: a new order in the same attempt", n)
	}
	// acmez quotes the body of a non-problem response; it must not be logged.
	if logs := e.logs.String(); strings.Contains(logs, "raw CA body") || !strings.Contains(logs, `"detail":"HTTP 404"`) {
		t.Fatalf("detail of a plain 404 not reduced to its status:\n%s", logs)
	}
	if _, _, _, err := s.LoadCert("api.example.net"); err != nil {
		t.Fatalf("not issued: %v", err)
	}
}

// A 2xx whose body cannot be read is a definitive answer: the order is
// given up and a new one placed in the same attempt.
func TestResumeMalformedAnswerIsDefinitive(t *testing.T) {
	e := newEnv(t)
	m, s := e.manager("api.example.net")
	e.interrupt(m, func() { e.ca.orderGetGarbage = 1 })
	e.clock.Advance(Backoff(1))
	m.cycle(context.Background())
	if n := e.ca.orderCount(); n != 2 {
		t.Fatalf("orders = %d, want 2: a new order in the same attempt", n)
	}
	if _, _, _, err := s.LoadCert("api.example.net"); err != nil {
		t.Fatalf("not issued: %v", err)
	}
}

// An outage over several attempts must not give up an order that may
// already hold a certificate: only the age limit applies to 5xx answers.
func TestResumeOutageKeepsOrder(t *testing.T) {
	e := newEnv(t)
	m, s := e.manager("api.example.net")
	e.interrupt(m, func() { e.ca.orderGetErrors = 1 })
	for i := 1; i <= 4; i++ {
		e.clock.Advance(25 * time.Hour)
		m.cycle(context.Background())
	}
	if n := orderRequests(e.ca); n != 1 {
		t.Fatalf("order requests = %d, want 1: an outage abandoned the stored order", n)
	}
	if _, ok := s.LoadOrder("api.example.net"); !ok {
		t.Fatal("stored order not kept")
	}
	e.ca.set(func() { e.ca.orderGetErrors = 0 })
	e.clock.Advance(25 * time.Hour)
	m.cycle(context.Background())
	if n := orderRequests(e.ca); n != 1 {
		t.Fatalf("order requests = %d, want 1: the stored order resumed", n)
	}
	if _, _, _, err := s.LoadCert("api.example.net"); err != nil {
		t.Fatalf("not issued: %v", err)
	}
}

// A 200 whose body the connection cuts short is no answer: the stored order
// is kept, not replaced by a new one.
func TestResumeCutBodyKeepsOrder(t *testing.T) {
	e := newEnv(t)
	m, s := e.manager("api.example.net")
	e.interrupt(m, func() { e.ca.orderGetCut = true })
	e.clock.Advance(Backoff(1))
	m.cycle(context.Background())
	if n := orderRequests(e.ca); n != 1 {
		t.Fatalf("order requests = %d, want 1: a cut body abandoned the stored order", n)
	}
	if _, ok := s.LoadOrder("api.example.net"); !ok {
		t.Fatal("stored order not kept")
	}
}

func TestResumeGivesUpAfterAWeek(t *testing.T) {
	e := newEnv(t)
	m, _ := e.manager("api.example.net")
	e.interrupt(m, func() { e.ca.orderGetErrors = 1 })
	e.clock.Advance(8 * 24 * time.Hour)
	m.cycle(context.Background())
	if n := e.ca.orderCount(); n != 2 {
		t.Fatalf("orders = %d, want 2", n)
	}
}

func TestResumeBadCertificateCleared(t *testing.T) {
	e := newEnv(t)
	m, s := e.manager("api.example.net")
	e.interrupt(m, func() {})
	o, ok := s.LoadOrder("api.example.net")
	if !ok {
		t.Fatal("no stored order")
	}
	_, otherKey, _ := e.ca.issue("api.example.net", e.clock.Now(), e.clock.Now().Add(day90))
	o.Key = otherKey
	if err := s.SaveOrder("api.example.net", o); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(Backoff(1))
	m.cycle(context.Background())
	if n := e.ca.orderCount(); n != 2 {
		t.Fatalf("orders = %d, want 2", n)
	}
	if _, _, _, err := s.LoadCert("api.example.net"); err != nil {
		t.Fatalf("not issued: %v", err)
	}
}

func TestResumeReadyOrder(t *testing.T) {
	e := newEnv(t)
	m, s := e.manager("api.example.net")
	e.ca.set(func() { e.ca.dropFinalize = true })
	m.cycle(context.Background())
	e.ca.set(func() { e.ca.down = false })
	e.clock.Advance(Backoff(1))
	m.cycle(context.Background())
	if n := e.ca.orderCount(); n != 1 {
		t.Fatalf("orders = %d, want 1 (the ready order finalized)", n)
	}
	if _, _, _, err := s.LoadCert("api.example.net"); err != nil {
		t.Fatalf("not issued: %v", err)
	}
}

func TestResumeProcessingOrder(t *testing.T) {
	e := newEnv(t)
	m, s := e.manager("api.example.net")
	e.ca.set(func() { e.ca.processingPolls = 2 })
	e.interrupt(m, func() {})
	e.clock.Advance(Backoff(1))
	m.cycle(context.Background())
	if n := e.ca.orderCount(); n != 1 {
		t.Fatalf("orders = %d, want 1 (the processing order polled)", n)
	}
	if _, _, _, err := s.LoadCert("api.example.net"); err != nil {
		t.Fatalf("not issued: %v", err)
	}
}

func TestRetryAfterSurvivesRestart(t *testing.T) {
	e := newEnv(t)
	m, _ := e.manager("api.example.net")
	e.ca.set(func() { e.ca.orderRetryAfter = "7200" })
	m.cycle(context.Background())
	e.ca.set(func() { e.ca.orderRetryAfter = "" })

	s2 := e.store("api.example.net")
	m2 := e.managerFrom(e.config(s2, e.ca.client(), "api.example.net"))
	if err := m2.Retry("api.example.net"); err != nil {
		t.Fatal(err)
	}
	m2.cycle(context.Background())
	if n := orderRequests(e.ca); n != 1 {
		t.Fatalf("order requests = %d, want 1: Retry after a restart overrode the CA", n)
	}
	a, _ := s2.LoadAttempts("api.example.net", e.clock.Now())
	if a.Failures != 0 || a.RetryAfter.IsZero() {
		t.Fatalf("attempts = %+v, want the backoff cleared and the CA's Retry-After kept", a)
	}
	e.clock.Advance(2 * time.Hour)
	m2.cycle(context.Background())
	if n := e.ca.orderCount(); n != 1 {
		t.Fatalf("orders = %d, want 1 once the Retry-After passed", n)
	}
}

func TestRetryAfterFromTheFailingResponse(t *testing.T) {
	e := newEnv(t)
	s := e.store("api.example.net")
	now := e.clock.Now()
	e.storeCert(s, "api.example.net", now.Add(-80*24*time.Hour), now.Add(10*24*time.Hour))
	m := e.managerFrom(e.config(s, e.ca.client(), "api.example.net"))
	// The refused replacement carries a Retry-After; the order that then
	// fails validation does not, and only that failure counts.
	e.ca.set(func() {
		e.ca.refuseReplaces, e.ca.replacesRA = 1, "86400"
		e.ca.failValidation["api.example.net"] = true
	})
	m.cycle(context.Background())
	a, _ := s.LoadAttempts("api.example.net", e.clock.Now())
	if !a.RetryAfter.IsZero() || !a.NextAttempt.Equal(e.clock.Now().Add(Backoff(1))) {
		t.Fatalf("attempts = %+v, want the plain backoff", a)
	}
}

func TestRetryDuringFailingAttempt(t *testing.T) {
	e := newEnv(t)
	m, _ := e.manager("api.example.net")
	tick := make(chan time.Time)
	cycles := make(chan struct{}, 16)
	m.tick = tick
	m.onCycle = func() { cycles <- struct{}{} }
	block := make(chan struct{})
	entered := make(chan struct{}, 1)
	e.ca.set(func() {
		e.ca.failValidation["api.example.net"] = true
		e.ca.blockOrder, e.ca.enteredOrder = block, entered
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	<-entered
	e.ca.set(func() { e.ca.blockOrder, e.ca.enteredOrder = nil, nil })
	if err := m.Retry("api.example.net"); err != nil {
		t.Fatal(err)
	}
	close(block)
	<-cycles // the failing attempt
	<-cycles // the Retry, applied after the failure
	if n := e.ca.orderCount(); n != 2 {
		t.Fatalf("orders = %d, want 2: the Retry was dropped", n)
	}
	cancel()
	<-done
}

// A shutdown during an attempt is not a failure: the order counts toward
// the ceilings, but the backoff does not climb, so restarts during first
// issuance cannot push it to a day.
func TestShutdownDuringAttemptNotAFailure(t *testing.T) {
	e := newEnv(t)
	m, s := e.manager("api.example.net")
	block := make(chan struct{})
	entered := make(chan struct{}, 1)
	e.ca.set(func() { e.ca.blockOrder, e.ca.enteredOrder = block, entered })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.attempt(ctx, "api.example.net"); close(done) }()
	<-entered
	cancel()
	close(block)
	<-done
	a, err := s.LoadAttempts("api.example.net", e.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if a.Failures != 0 || !a.NextAttempt.IsZero() || len(a.Orders) != 1 {
		t.Fatalf("attempts = %+v, want the order recorded and no failure", a)
	}
	if st := statusOf(t, m, "api.example.net"); st.LastError != "" {
		t.Fatalf("last error = %q, want none", st.LastError)
	}
}

func TestResumeRateLimitedKeepsOrder(t *testing.T) {
	e := newEnv(t)
	m, s := e.manager("api.example.net")
	e.interrupt(m, func() { e.ca.orderGetRA = "3600" })
	e.clock.Advance(Backoff(1))
	m.cycle(context.Background())
	if n := orderRequests(e.ca); n != 1 {
		t.Fatalf("order requests = %d, want 1: a rate-limited resume must not reorder", n)
	}
	if _, ok := s.LoadOrder("api.example.net"); !ok {
		t.Fatal("stored order not kept")
	}
	a, _ := s.LoadAttempts("api.example.net", e.clock.Now())
	if want := e.clock.Now().Add(time.Hour); !a.RetryAfter.Equal(want) {
		t.Fatalf("RetryAfter = %v, want %v", a.RetryAfter, want)
	}
}

func TestResumeCanceledKeepsOrder(t *testing.T) {
	e := newEnv(t)
	m, s := e.manager("api.example.net")
	e.interrupt(m, func() {})
	e.clock.Advance(Backoff(1))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m.attempt(ctx, "api.example.net")
	if _, ok := s.LoadOrder("api.example.net"); !ok {
		t.Fatal("stored order not kept")
	}
}

func TestReplacesRefusalRetryAfterKeptWhenCeilingStops(t *testing.T) {
	e := newEnv(t)
	s := e.store("api.example.net")
	now := e.clock.Now()
	e.storeCert(s, "api.example.net", now.Add(-80*24*time.Hour), now.Add(10*24*time.Hour))
	e.seedOrders(s, "api.example.net", 40*time.Minute, 20*time.Minute)
	m := e.managerFrom(e.config(s, e.ca.client(), "api.example.net"))
	e.ca.set(func() { e.ca.refuseReplaces, e.ca.replacesRA = 1, "7200" })
	m.cycle(context.Background())
	a, _ := s.LoadAttempts("api.example.net", e.clock.Now())
	if want := e.clock.Now().Add(2 * time.Hour); !a.RetryAfter.Equal(want) {
		t.Fatalf("RetryAfter = %v, want %v from the refusal", a.RetryAfter, want)
	}
}

func TestRateLimitsDoNotAbandonStoredOrder(t *testing.T) {
	e := newEnv(t)
	m, s := e.manager("api.example.net")
	e.interrupt(m, func() { e.ca.orderGetRA = "60" })
	for i := 1; i <= 4; i++ {
		e.clock.Advance(25 * time.Hour)
		m.cycle(context.Background())
	}
	if n := orderRequests(e.ca); n != 1 {
		t.Fatalf("order requests = %d, want 1: rate limits abandoned the stored order", n)
	}
	if _, ok := s.LoadOrder("api.example.net"); !ok {
		t.Fatal("stored order not kept")
	}
	// The CA's answer comes back: the same order is resumed.
	e.ca.set(func() { e.ca.orderGetRA = "" })
	e.clock.Advance(25 * time.Hour)
	m.cycle(context.Background())
	if n := orderRequests(e.ca); n != 1 {
		t.Fatalf("order requests = %d, want 1", n)
	}
	if _, _, _, err := s.LoadCert("api.example.net"); err != nil {
		t.Fatalf("stored order not resumed: %v", err)
	}
}

func TestRetryAfterParse(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for ra, want := range map[string]time.Duration{
		"120":                   2 * time.Minute,
		"99999999999999999999":  maxRetryAfter,
		"-99999999999999999999": 0,
		"soon":                  0,
		now.Add(time.Hour).Format(http.TimeFormat): time.Hour,
	} {
		h := &headerRecorder{raValue: ra, raDate: now}
		if got := h.retryAfter(now); got != want {
			t.Errorf("Retry-After %q = %v, want %v", ra, got, want)
		}
	}
}

func TestDescribeDropsRawBodies(t *testing.T) {
	raw := fmt.Errorf("attempt 1: https://ca.test/order/1: %w", errors.New(`HTTP 400: JSON-decoding problem details: unexpected EOF (raw='{"detail":"secret body')`))
	if typ, detail := describe(raw, 400, nil); typ != "" || detail != "HTTP 400" {
		t.Errorf("non-problem error response: %q %q", typ, detail)
	}
	p := acmez.Problem{Type: acmez.ProblemTypeRateLimited, Detail: "too many", Status: 429}
	if typ, detail := describe(p, 429, nil); typ != p.Type || detail != "too many" {
		t.Errorf("problem: %q %q", typ, detail)
	}
	// A local failure after a 4xx says what went wrong here, not there.
	if _, detail := describe(localf("storage: disk full"), 409, nil); detail != "storage: disk full" {
		t.Errorf("local error: %q", detail)
	}
	if _, detail := describe(errors.New("performing request: connection reset"), 0, nil); detail != "performing request: connection reset" {
		t.Errorf("no response: %q", detail)
	}
}

// The record standing in for a corrupt one is saved, so restarts within the
// hour do not restart the hour.
func TestLostRecordSaved(t *testing.T) {
	e := newEnv(t)
	s := e.store("api.example.net")
	p := filepath.Join(s.domainDir("api.example.net"), fileAttempts)
	if err := os.WriteFile(p, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	start := e.clock.Now()
	e.managerFrom(e.config(s, e.ca.client(), "api.example.net"))
	e.clock.Advance(30 * time.Minute)
	m := e.managerFrom(e.config(s, e.ca.client(), "api.example.net"))
	e.clock.Advance(31 * time.Minute)
	if at := statusOf(t, m, "api.example.net").NextAttempt; at.After(e.clock.Now()) {
		t.Fatalf("next attempt %v, want an order allowed now, an hour after %v: the restart restarted the hour", at, start)
	}
}

func TestRemovedHostsCountTowardIssuerCeiling(t *testing.T) {
	e := newEnv(t)
	for i := range hourlyTotal {
		host := fmt.Sprintf("old-%d.example.net", i)
		s := e.store(host)
		if err := s.SaveAttempts(host, Attempts{}.Ordered(e.clock.Now())); err != nil {
			t.Fatal(err)
		}
	}
	m, _ := e.manager("new.example.net")
	m.cycle(context.Background())
	if e.ca.orderCount() != 0 {
		t.Fatal("changing hosts reset the issuer ceiling")
	}
	e.clock.Advance(time.Hour)
	m.cycle(context.Background())
	if e.ca.orderCount() != 1 {
		t.Fatal("expired orders still block issuance")
	}
}

func TestRemovedHostRepairsSurviveRestart(t *testing.T) {
	for _, failure := range []string{"corrupt", "clock ahead"} {
		t.Run(failure, func(t *testing.T) {
			e := newEnv(t)
			start := e.clock.Now()
			for n := 0; n < hourlyTotal; n += hourlyPerDomain {
				host := fmt.Sprintf("old-%d.example.net", n)
				s := e.store(host)
				if failure == "corrupt" {
					if err := os.WriteFile(filepath.Join(s.domainDir(host), fileAttempts), []byte("{"), 0o600); err != nil {
						t.Fatal(err)
					}
					continue
				}
				var a Attempts
				for range min(hourlyPerDomain, hourlyTotal-n) {
					a = a.Ordered(start.Add(24 * time.Hour))
				}
				if err := s.SaveAttempts(host, a); err != nil {
					t.Fatal(err)
				}
			}
			const host = "new.example.net"
			for range 2 {
				m, _ := e.manager(host)
				if got := statusOf(t, m, host).NextAttempt; !got.Equal(start.Add(time.Hour)) {
					t.Fatalf("at %v, next order at %v, want %v", e.clock.Now(), got, start.Add(time.Hour))
				}
				e.clock.Advance(30 * time.Minute)
			}
			m, _ := e.manager(host)
			m.cycle(t.Context())
			if got := e.ca.orderCount(); got != 1 {
				t.Fatalf("orders after the original hour elapsed = %d, want 1", got)
			}
		})
	}
}

func TestRemovedHostRepairRequiresTrustedDirectory(t *testing.T) {
	e := newEnv(t)
	const oldHost, newHost = "old.example.net", "new.example.net"
	s := e.store(oldHost, newHost)
	dir := s.domainDir(oldHost)
	record := filepath.Join(dir, fileAttempts)
	if err := os.WriteFile(record, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o770); err != nil {
		t.Fatal(err)
	}
	if _, err := NewManager(e.config(s, e.ca.client(), newHost)); err == nil {
		t.Fatal("accepted a group-writable removed host directory")
	}
	if got, err := os.ReadFile(record); err != nil || string(got) != "{" {
		t.Fatalf("attempt record after refused startup = %q, %v", got, err)
	}
}

// Directories under the issuer root that hold no attempt record are not
// removed hosts with lost records: they place no orders and are not
// written to.
func TestStrayDirectoriesDoNotBlockIssuance(t *testing.T) {
	e := newEnv(t)
	root := filepath.Join(e.dir, IssuerDir(e.ca.directoryURL()))
	for i := range hourlyTotal {
		if err := os.MkdirAll(filepath.Join(root, fmt.Sprintf("stray-%d", i)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	m, _ := e.manager("new.example.net")
	m.cycle(context.Background())
	if e.ca.orderCount() != 1 {
		t.Fatalf("orders = %d, want 1: stray directories counted against the ceiling", e.ca.orderCount())
	}
	if _, err := os.Stat(filepath.Join(root, "stray-0", fileAttempts)); !os.IsNotExist(err) {
		t.Fatalf("attempt record written into a stray directory: %v", err)
	}
}
