package acme

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	mrand "math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mholt/acmez/v3/acme"

	"mellomting/internal/version"
)

const (
	tickInterval   = 10 * time.Minute
	attemptTimeout = 5 * time.Minute
	finalizeMin    = 60 * time.Second
	ariTimeout     = time.Minute
	maxSkew        = time.Minute
	skewLogEvery   = time.Hour
	maxDetail      = 512

	// acmez polls every 250 ms by default and not at all on a Retry-After in
	// the past; the rate limiter would hold it, but there is no reason to
	// lean on that.
	pollInterval = 2 * time.Second
	pollTimeout  = 2 * time.Minute

	downloadTries = 3

	// A stored order older than this is given up, so one the CA never
	// resolves cannot block renewal for good.
	maxOrderAge = 7 * 24 * time.Hour
)

// Config is what the manager needs from serve.
type Config struct {
	Domains      []string // validated, lower-case; the first is the default certificate
	Email        string
	DirectoryURL string
	EABKeyID     string
	EABMACKey    []byte // raw key bytes, already base64url-decoded from mac_key_file
	Store        *Store
	// HTTPClient must be NewHTTPClient's client: its transport holds the
	// rate limit and host pinning. The manager wraps that transport in
	// place to observe response headers and builds no client of its own.
	HTTPClient *http.Client
	Log        *slog.Logger
	Now        func() time.Time
}

// DomainStatus is one domain's state for the admin socket.
type DomainStatus struct {
	Domain      string    `json:"domain"`
	NotAfter    time.Time `json:"not_after"`
	RenewAt     time.Time `json:"renew_at"`
	NextAttempt time.Time `json:"next_attempt"`
	LastError   string    `json:"last_error"`
}

// domainState is guarded by Manager.mu. Only the Run goroutine changes it,
// except retry, which Retry sets.
type domainState struct {
	// cert is the newest certificate from this issuer, possibly not yet
	// valid; nil when there is none (a previous issuer's certificate may
	// still be served, but does not count).
	cert      *tls.Certificate
	meta      CertMeta
	attempts  Attempts
	lastError string
	retry     bool
	nextARI   time.Time

	ceilingLogged time.Time
	expiryLogged  bool
}

type chalKey struct{ domain, token string }

// Manager obtains and renews certificates. One goroutine (Run) does all
// issuance, so there is never more than one order in flight; GetCertificate,
// KeyAuth, Status and Retry are safe from any goroutine.
type Manager struct {
	domains    []string
	store      *Store
	client     *acme.Client
	headers    *headerRecorder
	log        *slog.Logger
	now        func() time.Time
	email      string
	eab        *acme.EAB
	issuerHost string

	certs  atomic.Pointer[certTable]
	swapMu sync.Mutex

	mu      sync.Mutex
	state   map[string]*domainState
	retired Attempts
	chal    map[chalKey]string

	wake chan struct{}

	// Run goroutine only.
	account     *acme.Account
	lastSkewLog time.Time

	// Replaced by tests.
	tick    <-chan time.Time
	onCycle func()
	rnd     func(time.Duration) time.Duration
	pause   time.Duration
}

// NewManager loads what is stored: each domain's certificate and attempt
// record, and certificates from a previous directory URL, which are served
// until this issuer's arrive. It contacts no CA. It runs before the sandbox,
// with the rest of startup's reads.
func NewManager(cfg Config) (*Manager, error) {
	switch {
	case len(cfg.Domains) == 0:
		return nil, errors.New("acme: no domains")
	case cfg.Store == nil:
		return nil, errors.New("acme: no storage")
	case cfg.DirectoryURL == "":
		return nil, errors.New("acme: no directory URL")
	case cfg.HTTPClient == nil || cfg.HTTPClient.Transport == nil:
		// A nil transport is http.DefaultTransport: no rate limit, no pinning.
		return nil, errors.New("acme: the CA client must carry the rate-limited transport")
	}
	u, err := url.Parse(cfg.DirectoryURL)
	if err != nil {
		return nil, fmt.Errorf("acme: directory URL: %w", err)
	}
	m := &Manager{
		domains:    cfg.Domains,
		store:      cfg.Store,
		log:        cfg.Log,
		now:        cfg.Now,
		email:      cfg.Email,
		issuerHost: u.Host,
		state:      make(map[string]*domainState, len(cfg.Domains)),
		chal:       map[chalKey]string{},
		wake:       make(chan struct{}, 1),
		rnd:        randN,
		pause:      pollInterval,
	}
	if m.log == nil {
		m.log = slog.Default()
	}
	if m.now == nil {
		m.now = time.Now
	}
	if cfg.EABKeyID != "" {
		m.eab = &acme.EAB{KeyID: cfg.EABKeyID, MACKey: base64.RawURLEncoding.EncodeToString(cfg.EABMACKey)}
	}
	// acmez exposes neither the Date nor the Retry-After of a failed
	// response, so a thin wrapper inside the caller's client records them.
	// It sits outside the limiter, which still sees every request.
	m.headers = &headerRecorder{inner: cfg.HTTPClient.Transport}
	cfg.HTTPClient.Transport = m.headers
	m.client = &acme.Client{
		Directory:    cfg.DirectoryURL,
		HTTPClient:   cfg.HTTPClient,
		UserAgent:    version.Name + "/" + version.Version,
		PollInterval: pollInterval,
		PollTimeout:  pollTimeout,
		// Logger stays nil: its debug output includes full HTTP headers.
	}

	now := m.now()
	table := certTable{}
	var missing []string
	for _, d := range cfg.Domains {
		st := &domainState{}
		m.state[d] = st
		st.attempts = m.loadAttempts(d, now)
		cert, meta, recovered, err := cfg.Store.LoadCert(d)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				m.log.Warn("acme stored certificate unusable", "domain", d, "error", err)
			}
			missing = append(missing, d)
			continue
		}
		if legacyKey(cert.PrivateKey) {
			// Bring renewal forward without bypassing persisted limits.
			meta.RenewAt = now
		} else if meta.RenewAt.IsZero() {
			meta.RenewAt = RenewalTime(cert.Leaf.NotBefore, cert.Leaf.NotAfter, meta.ARI, m.rnd)
		}
		if recovered != nil {
			// The key is still only in order.json, which the next order
			// overwrites; store it beside its chain before that can happen.
			err := cfg.Store.saveKey(d, recovered)
			if err == nil {
				err = cfg.Store.SaveMeta(d, meta)
			}
			if err != nil {
				m.log.Warn("acme recovered certificate key not saved", "domain", d, "error", err)
			}
		}
		st.cert, st.meta = cert, meta
		if cert.Leaf.NotBefore.After(now) {
			cur := cfg.Store.fallback(d, now)
			table[d] = certEntry{cur: cur, next: cert}
			if cur == nil {
				missing = append(missing, d)
			}
		} else {
			table[d] = certEntry{cur: cert}
		}
	}
	// Keep the latest hourlyTotal orders from removed hosts. The issuer
	// directory may also contain backups without an attempts record.
	entries, err := os.ReadDir(cfg.Store.root)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() || m.state[e.Name()] != nil {
			continue
		}
		dir := cfg.Store.domainDir(e.Name())
		if _, err := os.Lstat(filepath.Join(dir, fileAttempts)); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		// OpenStore checks configured hosts. Check this directory too before
		// loadAttempts can write a repaired record into it.
		if err := requireDir(dir); err != nil {
			return nil, err
		}
		a := m.loadAttempts(e.Name(), now)
		for _, order := range a.Orders {
			if order.After(now.Add(-time.Hour)) {
				m.retired.Orders = append(m.retired.Orders, order)
			}
		}
		slices.SortFunc(m.retired.Orders, time.Time.Compare)
		if n := len(m.retired.Orders); n > hourlyTotal {
			m.retired.Orders = slices.Clone(m.retired.Orders[n-hourlyTotal:])
		}
	}
	for d, c := range cfg.Store.PreviousIssuerCerts(missing, now) {
		e := table[d]
		e.cur = c
		table[d] = e
	}
	m.certs.Store(&table)
	return m, nil
}

func (m *Manager) loadAttempts(d string, now time.Time) Attempts {
	a, err := m.store.LoadAttempts(d, now)
	save := err != nil
	if err != nil {
		m.log.Warn("acme attempt record unreadable; treating the last attempt as failed now and the hourly ceiling as reached", "domain", d, "error", err)
	}
	if b, changed := a.Bounded(now); changed {
		m.log.Warn("acme attempt record held times from a clock running ahead; bounded them", "domain", d)
		a, save = b, true
	}
	// Saved now: an unreadable record rebuilt at every start would
	// restart its hour each time, and a bounded one would warn again.
	if save {
		if err := m.store.SaveAttempts(d, a); err != nil {
			m.log.Warn("acme attempt record not saved", "domain", d, "error", err)
		}
	}
	return a
}

func randN(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return mrand.N(d)
}

// KeyAuth answers the port-80 handler for a pending HTTP-01 challenge.
func (m *Manager) KeyAuth(domain, token string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ka, ok := m.chal[chalKey{domain, token}]
	return ka, ok
}

// Status reports every configured domain in configuration order.
func (m *Manager) Status() []DomainStatus {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	all := m.allAttemptsLocked()
	out := make([]DomainStatus, 0, len(m.domains))
	for _, d := range m.domains {
		st := m.state[d]
		ds := DomainStatus{Domain: d, LastError: st.lastError}
		due := now
		if st.cert != nil {
			ds.NotAfter, ds.RenewAt = st.cert.Leaf.NotAfter, st.meta.RenewAt
			due = later(now, st.meta.RenewAt)
		} else if c := m.entry(d).cur; c != nil {
			ds.NotAfter = c.Leaf.NotAfter
		}
		at, _ := Allowed(now, st.attempts, all)
		ds.NextAttempt = later(due, at)
		out = append(out, ds)
	}
	return out
}

// Retry clears a domain's backoff schedule and wakes Run. The ceilings and
// the CA's Retry-After still apply. It only sets a flag: Run, which owns the
// store and all ordering, applies it, so a Retry during an order cannot
// start a second one.
func (m *Manager) Retry(domain string) error {
	m.mu.Lock()
	st, ok := m.state[domain]
	if ok {
		st.retry = true
	}
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("acme: %q is not a configured domain", domain)
	}
	select {
	case m.wake <- struct{}{}:
	default:
	}
	return nil
}

// Run checks every domain each tick, or when Retry wakes it, until ctx ends.
// It is the only goroutine that talks to the CA or writes the store.
func (m *Manager) Run(ctx context.Context) {
	tick := m.tick
	if tick == nil {
		t := time.NewTicker(tickInterval)
		defer t.Stop()
		tick = t.C
	}
	for {
		m.cycle(ctx)
		if m.onCycle != nil {
			m.onCycle()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick:
		case <-m.wake:
		}
	}
}

// cycle takes the domains in configuration order, one at a time.
func (m *Manager) cycle(ctx context.Context) {
	m.applyRetries()
	for _, d := range m.domains {
		if ctx.Err() != nil {
			return
		}
		m.refreshARI(ctx, d)
		m.checkExpiry(d)
		if m.due(d) {
			m.maybeAttempt(ctx, d)
		}
	}
}

func (m *Manager) applyRetries() {
	for _, d := range m.domains {
		m.mu.Lock()
		st := m.state[d]
		pending := st.retry
		if pending {
			st.retry = false
			st.attempts = st.attempts.Succeeded()
		}
		a := st.attempts
		m.mu.Unlock()
		if !pending {
			continue
		}
		m.log.Info("acme backoff cleared on request", "domain", d)
		if err := m.store.SaveAttempts(d, a); err != nil {
			m.log.Warn("acme attempt record not saved", "domain", d, "error", err)
		}
	}
}

func (m *Manager) checkExpiry(d string) {
	c := m.entry(d).pick(m.now())
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.state[d]
	if c == nil || m.now().Before(c.Leaf.NotAfter) {
		st.expiryLogged = false
		return
	}
	if !st.expiryLogged {
		st.expiryLogged = true
		m.log.Error("acme certificate expired; still serving it while renewal retries", "domain", d, "not_after", c.Leaf.NotAfter)
	}
}

func (m *Manager) due(d string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.state[d]
	return st.cert == nil || !m.now().Before(st.meta.RenewAt)
}

func (m *Manager) allAttemptsLocked() []Attempts {
	all := []Attempts{m.retired}
	for _, d := range m.domains {
		all = append(all, m.state[d].attempts)
	}
	return all
}

func (m *Manager) maybeAttempt(ctx context.Context, d string) {
	now := m.now()
	m.mu.Lock()
	st := m.state[d]
	at, ok := Allowed(now, st.attempts, m.allAttemptsLocked())
	ceiling := !ok && at.After(later(st.attempts.NextAttempt, st.attempts.RetryAfter))
	logCeiling := ceiling && !st.ceilingLogged.Equal(at)
	if logCeiling {
		st.ceilingLogged = at
	}
	m.mu.Unlock()
	if logCeiling {
		m.log.Error("acme order ceiling reached; waiting", "domain", d, "next_attempt", at)
	}
	if ok {
		m.attempt(ctx, d)
	}
}

// attemptRun collects the challenge secrets of one attempt, so that a CA
// problem detail quoting them can be redacted before it is logged.
type attemptRun struct {
	secrets []string
}

func (m *Manager) attempt(parent context.Context, d string) {
	ctx, cancel := context.WithTimeout(parent, attemptTimeout)
	defer cancel()
	m.headers.reset()
	run := &attemptRun{}

	// The attempt is on disk before the CA hears of it, so a restart loop or
	// a failing disk cannot turn into a stream of orders.
	if err := m.recordOrder(d); err != nil {
		m.fail(d, err, run)
		return
	}
	m.mu.Lock()
	old := m.state[d].cert
	m.mu.Unlock()

	res, err := m.obtain(ctx, parent, d, old, run)
	m.checkSkew()
	if err != nil && errors.Is(err, context.Canceled) && parent.Err() != nil {
		// A shutdown, not a failure: the order already counts toward the
		// ceilings, and restarts must not climb the backoff.
		m.log.Info("acme attempt interrupted by shutdown", "domain", d)
		return
	}
	if err != nil {
		m.fail(d, err, run)
		return
	}
	m.install(d, res)
}

// recordOrder writes an order time to attempts.json, and only then updates
// memory.
func (m *Manager) recordOrder(d string) error {
	m.mu.Lock()
	a := m.state[d].attempts.Ordered(m.now())
	m.mu.Unlock()
	if err := m.store.SaveAttempts(d, a); err != nil {
		return localf("storage: recording the attempt: %w", err)
	}
	m.mu.Lock()
	m.state[d].attempts = a
	m.mu.Unlock()
	m.headers.grantOrder()
	return nil
}

type issued struct {
	cert       *tls.Certificate
	chain, key []byte
	ari        *Window
}

func (m *Manager) obtain(ctx, parent context.Context, d string, old *tls.Certificate, run *attemptRun) (*issued, error) {
	acct, err := m.ensureAccount(ctx)
	if err != nil {
		return nil, err
	}
	res, err := m.order(ctx, parent, d, old, acct, run)
	if p, ok := problemOf(err); ok && p.Type == acme.ProblemTypeAccountDoesNotExist {
		// A private CA that was reset: register the same key again, once.
		m.log.Warn("acme account unknown to the CA; registering again", "issuer", m.issuerHost)
		m.account = nil
		if acct, err = m.register(ctx, acct.PrivateKey); err != nil {
			return nil, err
		}
		// The order that follows is a second one in this attempt.
		if err := m.admit(d); err != nil {
			return nil, err
		}
		res, err = m.order(ctx, parent, d, old, acct, run)
	}
	return res, err
}

// ensureAccount returns the account, registering one if needed. The key is
// written before registering, so a failing disk cannot register an account
// per attempt; a key that exists but cannot be read ends the attempt rather
// than being replaced.
func (m *Manager) ensureAccount(ctx context.Context) (acme.Account, error) {
	if m.account != nil {
		return *m.account, nil
	}
	key, accountURL, err := m.store.LoadAccount()
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return acme.Account{}, localf("storage: account key: %w", err)
		}
		k, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
		if err != nil {
			return acme.Account{}, err
		}
		if err := m.store.SaveAccountKey(k); err != nil {
			return acme.Account{}, localf("storage: saving the account key: %w", err)
		}
		key = k
	}
	if legacyKey(key) {
		return m.rollAccount(ctx, acme.Account{PrivateKey: key, Location: accountURL})
	}
	if accountURL != "" {
		a := acme.Account{PrivateKey: key, Location: accountURL}
		m.account = &a
		return a, nil
	}
	return m.register(ctx, key)
}

func (m *Manager) register(ctx context.Context, key any) (acme.Account, error) {
	signer, ok := key.(*ecdsa.PrivateKey)
	if !ok {
		return acme.Account{}, errors.New("account key is not ECDSA")
	}
	a := acme.Account{PrivateKey: signer, TermsOfServiceAgreed: true}
	if m.email != "" {
		a.Contact = []string{"mailto:" + m.email}
	}
	if m.eab != nil {
		if err := a.SetExternalAccountBinding(ctx, m.client, *m.eab); err != nil {
			return acme.Account{}, fmt.Errorf("external account binding: %w", err)
		}
	}
	a, err := m.client.NewAccount(ctx, a)
	if err != nil {
		return acme.Account{}, err
	}
	if a.Location == "" {
		return acme.Account{}, errors.New("CA returned no account URL")
	}
	a.PrivateKey = signer
	if err := m.store.SaveAccountURL(a.Location); err != nil {
		// Harmless beyond a log line: registering the same key again
		// returns this account.
		m.log.Warn("acme account URL not saved", "error", err)
	}
	m.log.Info("acme account registered", "issuer", m.issuerHost)
	m.account = &a
	return a, nil
}

// admit checks the ceilings again and records an order, for a second
// order within one attempt.
func (m *Manager) admit(d string) error {
	now := m.now()
	m.mu.Lock()
	at, ok := Allowed(now, m.state[d].attempts, m.allAttemptsLocked())
	m.mu.Unlock()
	if !ok {
		return localf("order ceiling reached; next order possible at %s", at.Format(time.RFC3339))
	}
	return m.recordOrder(d)
}

// order resumes a stored order, or places a new one and carries it through
// validation, finalize and download.
func (m *Manager) order(ctx, parent context.Context, d string, old *tls.Certificate, acct acme.Account, run *attemptRun) (*issued, error) {
	if res, err, done := m.resume(ctx, parent, d, old, acct); done {
		return res, err
	}
	dir, err := m.client.GetDirectory(ctx)
	if err != nil {
		return nil, err
	}
	if err := m.headers.setOrderURL(dir.NewOrder); err != nil {
		return nil, err
	}

	o := acme.Order{Identifiers: []acme.Identifier{{Type: "dns", Value: d}}}
	if old != nil {
		if id, err := acme.ARIUniqueIdentifier(old.Leaf); err == nil {
			o.Replaces = id
		}
	}
	placed, err := m.client.NewOrder(ctx, acct, o)
	if o.Replaces != "" && m.refusesReplacement(err) {
		p, _ := problemOf(err)
		m.log.Warn("acme CA refused the replacement; ordering once without it", "domain", d, "problem", p.Type, "status", p.Status)
		// A ceiling that stops the second order leaves the refusal as the
		// last response, so fail still records its Retry-After.
		if err := m.admit(d); err != nil {
			return nil, err
		}
		o.Replaces = ""
		placed, err = m.client.NewOrder(ctx, acct, o)
	}
	if err != nil {
		return nil, err
	}
	if placed.Location == "" {
		return nil, localf("CA returned no order URL")
	}
	for _, az := range placed.Authorizations {
		if err := m.authorize(ctx, d, acct, az, run); err != nil {
			return nil, err
		}
	}

	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		return nil, err
	}
	keyPEM, err := encodeKey(key)
	if err != nil {
		return nil, err
	}
	// Stored before finalizing: a crash or lost response after this point
	// resumes the order instead of placing another.
	if err := m.store.SaveOrder(d, StoredOrder{URL: placed.Location, Key: keyPEM, Created: m.now()}); err != nil {
		return nil, localf("storage: saving the order: %w", err)
	}
	return m.finalize(ctx, parent, d, acct, placed, key, keyPEM)
}

// refusesReplacement reports whether a newOrder carrying replaces failed in
// a way an order without it may not. CAs disagree on how they say no: 409
// alreadyReplaced, 403 unauthorized when another account (or this one before
// it was registered again) issued the old certificate, 404 when a reset
// private CA has never seen it. So any 4xx counts except those that say
// "later", which the second order would only repeat sooner, and an unknown
// account, which obtain answers by registering again.
func (m *Manager) refusesReplacement(err error) bool {
	p, ok := problemOf(err)
	if !ok || p.Type == acme.ProblemTypeAccountDoesNotExist {
		return false
	}
	return p.Type == acme.ProblemTypeAlreadyReplaced ||
		(p.Status >= 400 && p.Status < 500 && m.classify(err) == classDefinitive)
}

// finalize sends the CSR and downloads the certificate. Finalize gets at
// least finalizeMin even late in the attempt.
func (m *Manager) finalize(ctx, parent context.Context, d string, acct acme.Account, o acme.Order, key *ecdsa.PrivateKey, keyPEM []byte) (*issued, error) {
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{DNSNames: []string{d}}, key)
	if err != nil {
		return nil, err
	}
	budget := finalizeMin
	if dl, ok := ctx.Deadline(); ok {
		budget = max(budget, time.Until(dl))
	}
	fctx, cancel := context.WithTimeout(parent, budget)
	defer cancel()
	final, err := m.client.FinalizeOrder(fctx, acct, o, csr)
	if err != nil {
		return nil, err
	}
	if final.Certificate == "" {
		return nil, localf("CA returned no certificate URL")
	}
	return m.download(fctx, d, acct, final.Certificate, keyPEM)
}

// errNotResumable marks a stored order the CA no longer offers a
// certificate for.
var errNotResumable = localf("stored order cannot be resumed")

// resume tries the stored order. When done is false there is none worth
// keeping (it is cleared) and a new order follows within the same attempt;
// when true the attempt ends with res and err. Only a definitive answer
// clears the order: a rate limit, an outage or a shutdown says nothing about
// it, and a new order then could be a duplicate. An order older than
// maxOrderAge is given up so it cannot block renewal for good.
func (m *Manager) resume(ctx, parent context.Context, d string, old *tls.Certificate, acct acme.Account) (res *issued, err error, done bool) {
	so, ok := m.store.LoadOrder(d)
	if !ok {
		return nil, nil, false
	}
	// An old CSR cannot be changed once finalized. Leave the stored
	// key available for crash recovery until a new order replaces it.
	if k, err := parseKey(so.Key); err == nil && legacyKey(k) {
		return nil, nil, false
	}
	if m.now().Sub(so.Created) > maxOrderAge {
		m.log.Warn("acme giving up on a stored order", "domain", d, "created", so.Created)
		m.clearOrder(d)
		return nil, nil, false
	}
	res, err = m.resumeOrder(ctx, parent, d, acct, so)
	switch {
	case err == nil && old != nil && bytes.Equal(res.cert.Leaf.Raw, old.Leaf.Raw):
		// Left behind when clearing it failed: it holds what is already
		// served, so renewing needs a new order.
		m.log.Info("acme stored order holds the served certificate; placing a new order", "domain", d)
		m.clearOrder(d)
		return nil, nil, false
	case err == nil:
		return res, nil, true
	case isProblemType(err, acme.ProblemTypeAccountDoesNotExist):
		return nil, err, true
	case m.classify(err) == classDefinitive:
		_, detail := describe(err, m.headers.lastStatus(), nil)
		m.log.Info("acme stored order not reusable; placing a new order", "domain", d, "detail", detail)
		m.clearOrder(d)
		return nil, nil, false
	}
	return nil, err, true
}

func (m *Manager) resumeOrder(ctx, parent context.Context, d string, acct acme.Account, so StoredOrder) (*issued, error) {
	o, err := m.client.GetOrder(ctx, acct, acme.Order{Location: so.URL})
	if err != nil {
		return nil, err
	}
	if !o.Expires.IsZero() && !o.Expires.After(m.now()) {
		return nil, errNotResumable
	}
	m.log.Info("acme resuming a stored order", "domain", d, "status", o.Status)
	switch o.Status {
	case acme.StatusReady:
		key, err := parseKey(so.Key)
		if err != nil {
			return nil, localf("stored order key: %w", err)
		}
		return m.finalize(ctx, parent, d, acct, o, key, so.Key)
	case acme.StatusProcessing:
		if o, err = m.pollOrder(ctx, acct, o); err != nil {
			return nil, err
		}
	}
	if o.Status != acme.StatusValid || o.Certificate == "" {
		return nil, errNotResumable
	}
	return m.download(ctx, d, acct, o.Certificate, so.Key)
}

// pollOrder waits for a processing order to settle, within the attempt.
func (m *Manager) pollOrder(ctx context.Context, acct acme.Account, o acme.Order) (acme.Order, error) {
	for o.Status == acme.StatusProcessing {
		select {
		case <-ctx.Done():
			return o, ctx.Err()
		case <-time.After(m.pause):
		}
		var err error
		if o, err = m.client.GetOrder(ctx, acct, o); err != nil {
			return o, err
		}
	}
	return o, nil
}

func (m *Manager) clearOrder(d string) {
	if err := m.store.ClearOrder(d); err != nil {
		m.log.Warn("acme stored order not removed", "domain", d, "error", err)
	}
}

func (m *Manager) authorize(ctx context.Context, d string, acct acme.Account, authzURL string, run *attemptRun) error {
	az, err := m.client.GetAuthorization(ctx, acct, authzURL)
	if err != nil {
		return err
	}
	if az.Status == acme.StatusValid {
		return nil
	}
	if az.Identifier.Type != "dns" || !strings.EqualFold(az.Identifier.Value, d) {
		return errors.New("CA returned an authorization for an identifier that was not ordered")
	}
	var ch *acme.Challenge
	for i := range az.Challenges {
		if az.Challenges[i].Type == acme.ChallengeTypeHTTP01 {
			ch = &az.Challenges[i]
			break
		}
	}
	if ch == nil || ch.Token == "" {
		return errors.New("CA offered no http-01 challenge")
	}
	k := chalKey{d, ch.Token}
	run.secrets = append(run.secrets, ch.KeyAuthorization, ch.Token)
	m.mu.Lock()
	m.chal[k] = ch.KeyAuthorization
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.chal, k)
		m.mu.Unlock()
	}()
	if _, err := m.client.InitiateChallenge(ctx, acct, *ch); err != nil {
		return err
	}
	// Fetched once before polling: acmez sleeps a full interval before its
	// first poll of a pending authorization.
	if az, err = m.client.GetAuthorization(ctx, acct, authzURL); err != nil {
		return err
	}
	_, err = m.client.PollAuthorization(ctx, acct, az)
	return err
}

// download fetches and checks the certificate, retrying transient failures
// within the attempt; the order stays stored until the certificate is.
func (m *Manager) download(ctx context.Context, d string, acct acme.Account, certURL string, keyPEM []byte) (*issued, error) {
	var chains []acme.Certificate
	var err error
	for i := range downloadTries {
		if i > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(m.pause):
			}
		}
		chains, err = m.client.GetCertificateChain(ctx, acct, certURL)
		if err == nil && len(chains) == 0 {
			err = localf("CA returned no certificate chain")
		}
		if err == nil || m.classify(err) == classDefinitive {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	c := chains[0]
	cert, err := checkIssued(d, c.ChainPEM, keyPEM, m.now())
	if err != nil {
		return nil, localError{err: err}
	}
	res := &issued{cert: cert, chain: c.ChainPEM, key: keyPEM}
	// acmez fetches ARI with the chain when the directory offers it.
	if ri := c.RenewalInfo; ri != nil && ri.HasWindow() {
		res.ari = &Window{Start: ri.SuggestedWindow.Start, End: ri.SuggestedWindow.End}
	}
	return res, nil
}

// install stores a new certificate, then serves it. If storing fails it is
// served from memory and not re-ordered before its renewal time.
func (m *Manager) install(d string, res *issued) {
	now := m.now()
	leaf := res.cert.Leaf
	meta := CertMeta{NotAfter: leaf.NotAfter, ARI: res.ari, RenewAt: RenewalTime(leaf.NotBefore, leaf.NotAfter, res.ari, m.rnd)}
	var err error
	if cur := m.entry(d).pick(now); leaf.NotBefore.After(now) && cur != nil {
		err = m.store.saveFallback(d, cur)
	}
	if err == nil {
		err = m.store.SaveCert(d, res.chain, res.key, meta)
	}
	if err != nil {
		m.log.Error("acme certificate not saved; serving it from memory", "domain", d, "error", err)
	} else {
		m.clearOrder(d)
	}

	m.mu.Lock()
	st := m.state[d]
	st.cert, st.meta = res.cert, meta
	st.attempts = st.attempts.Succeeded()
	st.lastError, st.retry = "", false
	st.nextARI = NextARICheck(now, 0, m.rnd)
	a := st.attempts
	m.mu.Unlock()
	if err := m.store.SaveAttempts(d, a); err != nil {
		m.log.Warn("acme attempt record not saved", "domain", d, "error", err)
	}

	if leaf.NotBefore.After(now) {
		m.setCert(d, certEntry{cur: m.entry(d).pick(now), next: res.cert})
		m.log.Warn("acme certificate starts in the future; serving it from its start time",
			"domain", d, "not_before", leaf.NotBefore)
	} else {
		m.setCert(d, certEntry{cur: res.cert})
	}
	m.log.Info("acme certificate obtained", "domain", d, "issuer", m.issuerHost,
		"not_after", leaf.NotAfter, "renew_at", meta.RenewAt)
}

// fail records a failed attempt. The schedule comes from Attempts.Failed;
// the CA's Retry-After, when the response that failed had one, is kept as
// well. A Retry that arrived during the attempt stays pending, so the next
// cycle applies it.
func (m *Manager) fail(d string, err error, run *attemptRun) {
	now := m.now()
	typ, detail := describe(err, m.headers.lastStatus(), run.secrets)
	// The recorder is reset when the attempt starts, and a local failure
	// follows a 2xx or no CA request at all, so any Retry-After here is the
	// failing response's. The one exception, a ceiling stopping the replaces
	// fallback, keeps the refusal's on purpose.
	ra := m.headers.retryAfter(now)
	operator := OperatorClass(typ)
	msg := detail
	if typ != "" {
		msg = typ + ": " + detail
	}

	m.mu.Lock()
	st := m.state[d]
	st.attempts = st.attempts.Failed(now, ra, operator)
	st.lastError = msg
	renewal := st.cert != nil
	a := st.attempts
	m.mu.Unlock()
	if err := m.store.SaveAttempts(d, a); err != nil {
		m.log.Warn("acme attempt record not saved", "domain", d, "error", err)
	}

	level, text := slog.LevelWarn, "acme attempt failed"
	switch {
	case operator:
		level, text = slog.LevelError, "acme attempt failed; the CA's answer needs the operator"
	case renewal:
		level, text = slog.LevelError, "acme attempt failed after the renewal time"
	}
	attrs := []any{"domain", d, "detail", detail, "failures", a.Failures, "next_attempt", a.NextAttempt}
	if typ != "" {
		attrs = append(attrs, "problem", typ)
	}
	m.log.Log(context.Background(), level, text, attrs...)
}

// refreshARI fetches the CA's renewal window for this issuer's certificate
// when due, and moves the renewal time only when the window changed.
func (m *Manager) refreshARI(ctx context.Context, d string) {
	now := m.now()
	m.mu.Lock()
	st := m.state[d]
	cert := st.cert
	skip := cert == nil || legacyKey(cert.PrivateKey) || now.Before(st.nextARI)
	m.mu.Unlock()
	if skip {
		return
	}
	actx, cancel := context.WithTimeout(ctx, ariTimeout)
	defer cancel()
	m.headers.reset()
	info, err := m.client.GetRenewalInfo(actx, cert.Leaf)
	m.checkSkew()
	now = m.now()
	if err != nil {
		next := NextARICheck(now, 0, m.rnd)
		if errors.Is(err, acme.ErrUnsupported) {
			next = now.Add(day)
		} else {
			_, detail := describe(err, m.headers.lastStatus(), nil)
			m.log.Warn("acme renewal info unavailable", "domain", d, "detail", detail)
		}
		m.mu.Lock()
		st.nextARI = next
		m.mu.Unlock()
		return
	}
	var ra time.Duration
	if info.RetryAfter != nil {
		// acmez resolves Retry-After against the real clock.
		ra = time.Until(*info.RetryAfter)
	}
	w := Window{Start: info.SuggestedWindow.Start, End: info.SuggestedWindow.End}

	m.mu.Lock()
	st.nextARI = NextARICheck(now, ra, m.rnd)
	changed := st.cert == cert && (st.meta.ARI == nil || !st.meta.ARI.Start.Equal(w.Start) || !st.meta.ARI.End.Equal(w.End))
	if changed {
		st.meta.ARI = &w
		st.meta.RenewAt = RenewalTime(cert.Leaf.NotBefore, cert.Leaf.NotAfter, &w, m.rnd)
	}
	meta := st.meta
	m.mu.Unlock()
	if !changed {
		return
	}
	m.log.Info("acme renewal window changed", "domain", d, "renew_at", meta.RenewAt)
	if err := m.store.SaveMeta(d, meta); err != nil {
		m.log.Warn("acme renewal time not saved", "domain", d, "error", err)
	}
}

func (m *Manager) checkSkew() {
	date := m.headers.lastDate()
	if date.IsZero() {
		return
	}
	now := m.now()
	skew := date.Sub(now)
	if skew.Abs() <= maxSkew || (!m.lastSkewLog.IsZero() && now.Sub(m.lastSkewLog) < skewLogEvery) {
		return
	}
	m.lastSkewLog = now
	m.log.Error("acme clock skew: the CA's Date header and the local clock disagree", "skew", skew.Round(time.Second).String())
}

func problemOf(err error) (acme.Problem, bool) {
	if p, ok := errors.AsType[acme.Problem](err); ok {
		return p, true
	}
	// FinalizeOrder wraps the order's *Problem.
	if p, ok := errors.AsType[*acme.Problem](err); ok && p != nil {
		return *p, true
	}
	return acme.Problem{}, false
}

func isProblemType(err error, typ string) bool {
	p, ok := problemOf(err)
	return ok && p.Type == typ
}

// localError marks a failure of Mellomting's own (storage, a certificate
// that fails its checks, a ceiling) rather than a CA response, so the last
// response's status says nothing about it.
type localError struct {
	err error
}

func (e localError) Error() string { return e.err.Error() }
func (e localError) Unwrap() error { return e.err }

func localf(format string, args ...any) error {
	return localError{err: fmt.Errorf(format, args...)}
}

// errClass is what an error says about trying again.
type errClass int

const (
	// classDefinitive: an answer retrying will not change, a 4xx from the
	// CA, a local failure, or a 2xx whose body could not be used.
	classDefinitive errClass = iota
	// classLater: the CA said "not now": rate limiting, a request timeout
	// or a stale nonce.
	classLater
	// classTransient: the CA could not answer, a timeout, a 5xx, no
	// response at all, or a shutdown.
	classTransient
)

// classify sorts err by the problem document when there is one, else by the
// status of the last response. Treating "later" or "transient" as final
// would give up a stored order and reorder at once, against the CA's
// Retry-After.
func (m *Manager) classify(err error) errClass {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return classTransient
	}
	if _, ok := errors.AsType[localError](err); ok {
		return classDefinitive
	}
	var status int
	if p, ok := problemOf(err); ok {
		if p.Type == acme.ProblemTypeRateLimited || p.Type == acme.ProblemTypeBadNonce {
			return classLater
		}
		// Status 0: a problem carried inside an order or authorization.
		status = p.Status
	} else if status = m.headers.lastStatus(); status == 0 {
		return classTransient
	}
	switch {
	case status == http.StatusTooManyRequests || status == http.StatusRequestTimeout:
		return classLater
	case status >= 500:
		return classTransient
	}
	return classDefinitive
}

// describe turns an error into a problem type and a detail fit for a log
// line and the admin socket: challenge secrets redacted, capped at
// maxDetail. status is the last response's. acmez quotes the raw body of an
// error response that is not a problem document, so such an error is
// reduced to its status; only a problem's own type and detail are kept.
func describe(err error, status int, secrets []string) (typ, detail string) {
	switch p, ok := problemOf(err); {
	case ok && (p.Type != "" || p.Detail != ""):
		typ, detail = p.Type, p.Detail
	case status >= 400 && !errors.As(err, new(localError)):
		return "", "HTTP " + strconv.Itoa(status)
	default:
		detail = err.Error()
	}
	for _, s := range secrets {
		if s != "" {
			detail = strings.ReplaceAll(detail, s, "[redacted]")
		}
	}
	return typ, capDetail(detail, maxDetail)
}

// errOrderNotGranted is a newOrder request beyond the one recorded order
// allows. acmez re-sends a POST whose response was lost, and re-signs one
// refused for a 5xx, so the first may have created an order nobody knows of.
var errOrderNotGranted = errors.New("acme: newOrder not sent again: the previous one's outcome is unknown and only one order was recorded")

// headerRecorder wraps the CA client's transport to keep what acmez does
// not pass on: the Date of the last response, for the clock-skew check, and
// the status and Retry-After of the last round trip, which belong to the
// response that failed when a call fails. It also lets through one newOrder
// POST per grant, so the ceilings, which count recorded orders, count every
// order the CA may have created.
type headerRecorder struct {
	inner http.RoundTripper

	mu         sync.Mutex
	date       time.Time
	status     int // 0 after a round trip with no response, or one cut short
	raValue    string
	raDate     time.Time
	orderURL   string
	orderGrant bool
}

// grantOrder allows the next newOrder POST; recordOrder calls it once the
// order is on disk.
func (h *headerRecorder) grantOrder() {
	h.mu.Lock()
	h.orderGrant = true
	h.mu.Unlock()
}

func (h *headerRecorder) setOrderURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || raw == "" {
		return localf("CA directory has no usable newOrder URL")
	}
	h.mu.Lock()
	h.orderURL = u.String()
	h.mu.Unlock()
	return nil
}

func (h *headerRecorder) RoundTrip(r *http.Request) (*http.Response, error) {
	h.mu.Lock()
	newOrder := r.Method == http.MethodPost && h.orderURL != "" && r.URL.String() == h.orderURL
	if newOrder {
		if !h.orderGrant {
			h.status, h.raValue, h.raDate = 0, "", time.Time{}
			h.mu.Unlock()
			return nil, errOrderNotGranted
		}
		h.orderGrant = false
	}
	h.mu.Unlock()

	resp, err := h.inner.RoundTrip(r)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.status, h.raValue, h.raDate = 0, "", time.Time{}
	if err != nil {
		return resp, err
	}
	if newOrder && resp.StatusCode >= 400 && resp.StatusCode < 500 {
		// A 4xx created nothing, so acmez may send it again: after a
		// badNonce it must.
		h.orderGrant = true
	}
	date, _ := http.ParseTime(resp.Header.Get("Date"))
	if !date.IsZero() {
		h.date = date
	}
	h.status, h.raDate = resp.StatusCode, date
	if resp.StatusCode >= 400 {
		h.raValue = resp.Header.Get("Retry-After")
	}
	// acmez follows every rel="up" and rel="alternate" Link of a
	// certificate download, recursively and without a depth or loop limit,
	// so a misconfigured CA linking a certificate to itself would loop.
	// Mellomting serves the first chain, which RFC 8555 §7.4.2 delivers
	// whole as PEM, and acmez reads Link for nothing else.
	resp.Header.Del("Link")
	resp.Body = &recordedBody{ReadCloser: resp.Body, h: h}
	return resp, nil
}

// recordedBody clears the recorded status when the body is cut short: a
// 200 whose body was lost is no answer from the CA, and classify must not
// read it as one. acmez reads each body in full before its next request, so
// the status cleared is this response's. An oversized body did arrive, and
// keeps its status.
type recordedBody struct {
	io.ReadCloser
	h *headerRecorder
}

func (b *recordedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF && !errors.Is(err, errBodyTooLarge) {
		b.h.mu.Lock()
		b.h.status = 0
		b.h.mu.Unlock()
	}
	return n, err
}

func (h *headerRecorder) lastStatus() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.status
}

func (h *headerRecorder) reset() {
	h.mu.Lock()
	h.date, h.status, h.raValue, h.raDate = time.Time{}, 0, "", time.Time{}
	h.mu.Unlock()
}

func (h *headerRecorder) lastDate() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.date
}

// retryAfter parses the recorded Retry-After: delay seconds, or an HTTP
// date measured against the response's own Date so local skew does not
// distort it.
func (h *headerRecorder) retryAfter(now time.Time) time.Duration {
	h.mu.Lock()
	ra, ref := h.raValue, h.raDate
	h.mu.Unlock()
	if ra == "" {
		return 0
	}
	if s, err := strconv.Atoi(ra); err == nil {
		// Clamped before multiplying, which could otherwise overflow.
		return time.Duration(min(max(s, 0), int(maxRetryAfter/time.Second))) * time.Second
	} else if errors.Is(err, strconv.ErrRange) && strings.Trim(ra, "0123456789") == "" {
		// Delay seconds too large for an int is still a delay, the longest.
		return maxRetryAfter
	}
	t, err := http.ParseTime(ra)
	if err != nil {
		return 0
	}
	if ref.IsZero() {
		ref = now
	}
	return max(0, t.Sub(ref))
}
