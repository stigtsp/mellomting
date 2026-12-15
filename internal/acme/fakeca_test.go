package acme

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acmez "github.com/mholt/acmez/v3/acme"
)

// fakeClock is the time every test component shares: the manager's
// Config.Now, the fake CA's certificate validity and its Date header.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// inProcess is an http.RoundTripper that serves requests from a handler in
// the same process: the local sandbox refuses listening sockets. A handler
// that sets the dropHeader makes the request fail as a lost connection after
// it has been processed; one that sets cutHeader has its body cut short.
type inProcess struct{ h http.Handler }

const (
	dropHeader = "X-Fake-Drop"
	cutHeader  = "X-Fake-Cut"
)

type cutBody struct{ r io.Reader }

func (b cutBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func (t inProcess) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, r)
	if rec.Header().Get(dropHeader) != "" {
		return nil, errors.New("connection reset by peer")
	}
	resp := rec.Result()
	resp.Request = r
	if rec.Header().Get(cutHeader) != "" {
		resp.Body = io.NopCloser(cutBody{resp.Body})
	}
	return resp, nil
}

var caSeq atomic.Int64

// fakeCA implements enough of RFC 8555 to drive acmez: directory, nonces,
// accounts, orders, HTTP-01 authorizations, finalize, certificate download
// and RFC 9773 renewal info. JWS signatures are verified so the test proves
// the manager signs with the key it stored.
type fakeCA struct {
	t     *testing.T
	clock *fakeClock
	base  string

	caKey  *ecdsa.PrivateKey
	caCert *x509.Certificate
	caPEM  []byte

	// validate fetches the key authorization the way a validator would; set
	// to the manager's port-80 handler after the manager exists.
	validate http.Handler

	mu       sync.Mutex
	nonce    int
	accounts map[string]jwk // account URL -> key
	byThumb  map[string]string
	orders   map[int]*fakeOrder
	ari      map[string]*x509.Certificate

	// Knobs.
	noARI           bool
	failValidation  map[string]bool
	failType        string        // problem type of a failed validation; connection when empty
	orderGetErrors  int           // answer order fetches with 503 while positive
	orderGetPlain   bool          // answer order fetches with a plain-text 404
	orderGetGarbage int           // answer this many order fetches with 200 and a body that is not JSON
	orderGetRA      string        // answer order fetches with 429 rateLimited and this Retry-After
	orderGetCut     bool          // answer order fetches with 200 and a body the connection cuts short
	processingPolls int           // a finalized order reports processing this many times
	dropFinalize    bool          // drop finalize unprocessed, then every request until down is cleared
	replacesRA      string        // Retry-After sent with a refused replaces
	echoKeyAuth     bool          // put the expected key authorization in the failure detail
	notBeforeOffset time.Duration // issued certificates start this far from now
	lifetime        time.Duration
	refuseReplaces  int    // refuse this many orders that carry replaces, with alreadyReplaced
	refuseStatus    int    // status of a refused replaces instead of 409
	refuseType      string // problem type of a refused replaces instead of alreadyReplaced
	orderRetryAfter string // answer newOrder with 429 rateLimited and this Retry-After
	dropAfterFinal  bool   // process finalize, then drop every request until down is cleared
	down            bool
	forgetAccounts  bool // answer accountDoesNotExist once for any kid
	eabKid          string
	eabKey          []byte // raw MAC key; when set, newAccount requires a valid binding
	blockOrder      chan struct{}
	enteredOrder    chan struct{}
	dateOffset      time.Duration
	certLinks       bool // send Link rel="up" and rel="alternate" pointing back at the certificate
	dropNewOrders   int  // create this many orders, then drop the response
	badNonceOrders  int  // refuse this many newOrders with badNonce

	// Counters.
	requests      int
	newOrders     int // orders created
	refusedOrders int
	newAccounts   int
	certFetches   int
	replaces      []string
	inOrder       int
	maxInOrder    int
}

type fakeOrder struct {
	id         int
	acct       string
	domain     string
	token      string
	status     string // pending, ready, valid, invalid
	authz      string // pending, valid, invalid
	chalErr    *acmez.Problem
	leaf       []byte
	processing int
}

type jwk struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

func (k jwk) thumbprint() string {
	h := sha256.Sum256(fmt.Appendf(nil, `{"crv":%q,"kty":%q,"x":%q,"y":%q}`, k.Crv, k.Kty, k.X, k.Y))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

func (k jwk) public() (*ecdsa.PublicKey, error) {
	x, err := base64.RawURLEncoding.DecodeString(k.X)
	if err != nil {
		return nil, err
	}
	y, err := base64.RawURLEncoding.DecodeString(k.Y)
	if err != nil {
		return nil, err
	}
	curve := elliptic.P384()
	if k.Crv == "P-256" {
		curve = elliptic.P256()
	} else if k.Crv != "P-384" {
		return nil, fmt.Errorf("unknown curve %q", k.Crv)
	}
	return ecdsa.ParseUncompressedPublicKey(curve, append(append([]byte{4}, x...), y...))
}

func newFakeCA(t *testing.T, clock *fakeClock) *fakeCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "fake ACME root"},
		NotBefore:             clock.Now().Add(-365 * 24 * time.Hour),
		NotAfter:              clock.Now().Add(10 * 365 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
		SubjectKeyId:          []byte{1, 2, 3, 4},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	// acmez caches directories per URL for the life of the process, so each
	// fake gets its own host.
	return &fakeCA{
		t:              t,
		clock:          clock,
		base:           fmt.Sprintf("https://ca-%d.test", caSeq.Add(1)),
		caKey:          key,
		caCert:         cert,
		caPEM:          pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		accounts:       map[string]jwk{},
		byThumb:        map[string]string{},
		orders:         map[int]*fakeOrder{},
		ari:            map[string]*x509.Certificate{},
		failValidation: map[string]bool{},
		lifetime:       90 * 24 * time.Hour,
	}
}

func (ca *fakeCA) directoryURL() string { return ca.base + "/dir" }

func (ca *fakeCA) client() *http.Client { return &http.Client{Transport: inProcess{ca}} }

func (ca *fakeCA) count(f func() int) int {
	ca.mu.Lock()
	defer ca.mu.Unlock()
	return f()
}

func (ca *fakeCA) orderCount() int { return ca.count(func() int { return ca.newOrders }) }

func (ca *fakeCA) requestCount() int { return ca.count(func() int { return ca.requests }) }

func (ca *fakeCA) set(f func()) {
	ca.mu.Lock()
	defer ca.mu.Unlock()
	f()
}

// issue signs a certificate for domain directly, for tests that start with
// a stored certificate.
func (ca *fakeCA) issue(domain string, notBefore, notAfter time.Time) (chainPEM, keyPEM []byte, leaf *x509.Certificate) {
	return ca.issueCurve(domain, notBefore, notAfter, elliptic.P384())
}

func (ca *fakeCA) issueCurve(domain string, notBefore, notAfter time.Time, curve elliptic.Curve) (chainPEM, keyPEM []byte, leaf *x509.Certificate) {
	ca.t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		ca.t.Fatal(err)
	}
	der := ca.sign(ca.t, domain, &key.PublicKey, notBefore, notAfter)
	leaf, _ = x509.ParseCertificate(der)
	kder, _ := x509.MarshalPKCS8PrivateKey(key)
	chainPEM = append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), ca.caPEM...)
	return chainPEM, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder}), leaf
}

func (ca *fakeCA) sign(t testing.TB, domain string, pub any, notBefore, notAfter time.Time) []byte {
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		DNSNames:     []string{domain},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.caCert, pub, ca.caKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	if id, err := acmez.ARIUniqueIdentifier(leaf); err == nil {
		ca.ari[id] = leaf
	}
	return der
}

func (ca *fakeCA) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ca.mu.Lock()
	ca.requests++
	if ca.down {
		ca.mu.Unlock()
		w.Header().Set(dropHeader, "1")
		return
	}
	ca.nonce++
	w.Header().Set("Replay-Nonce", "nonce-"+strconv.Itoa(ca.nonce))
	w.Header().Set("Date", ca.clock.Now().Add(ca.dateOffset).Format(http.TimeFormat))
	ca.mu.Unlock()

	path := r.URL.Path
	switch {
	case path == "/dir" && r.Method == http.MethodGet:
		d := map[string]string{
			"newNonce":   ca.base + "/nonce",
			"newAccount": ca.base + "/new-account",
			"newOrder":   ca.base + "/new-order",
			"revokeCert": ca.base + "/revoke",
			"keyChange":  ca.base + "/key-change",
		}
		if !ca.noARI {
			d["renewalInfo"] = ca.base + "/ari"
		}
		writeJSON(w, http.StatusOK, d)
	case path == "/nonce":
		w.WriteHeader(http.StatusOK)
	case strings.HasPrefix(path, "/ari/") && r.Method == http.MethodGet:
		ca.renewalInfo(w, strings.TrimPrefix(path, "/ari/"))
	case r.Method == http.MethodPost:
		ca.post(w, r)
	default:
		problem(w, http.StatusNotFound, "malformed", "no such resource")
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func problem(w http.ResponseWriter, code int, typ, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": acmez.ProblemTypeNamespace + typ, "detail": detail, "status": code})
}

func (ca *fakeCA) renewalInfo(w http.ResponseWriter, id string) {
	ca.mu.Lock()
	leaf := ca.ari[id]
	ca.mu.Unlock()
	if leaf == nil {
		problem(w, http.StatusNotFound, "malformed", "unknown certificate")
		return
	}
	life := leaf.NotAfter.Sub(leaf.NotBefore)
	start := leaf.NotBefore.Add(life * 6 / 10)
	w.Header().Set("Retry-After", "21600")
	writeJSON(w, http.StatusOK, map[string]any{"suggestedWindow": map[string]time.Time{"start": start, "end": start.Add(24 * time.Hour)}})
}

type jwsMsg struct {
	Protected string `json:"protected"`
	Payload   string `json:"payload"`
	Signature string `json:"signature"`
}

type jwsHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	JWK *jwk   `json:"jwk"`
	URL string `json:"url"`
}

// post verifies the JWS and dispatches it. It returns the payload's account
// (by kid) or key (by jwk).
func (ca *fakeCA) post(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var m jwsMsg
	if err := json.Unmarshal(body, &m); err != nil {
		problem(w, http.StatusBadRequest, "malformed", "not a JWS")
		return
	}
	hb, _ := base64.RawURLEncoding.DecodeString(m.Protected)
	var h jwsHeader
	if err := json.Unmarshal(hb, &h); err != nil {
		problem(w, http.StatusBadRequest, "malformed", "bad protected header")
		return
	}
	payload, _ := base64.RawURLEncoding.DecodeString(m.Payload)
	ca.mu.Lock()
	var key jwk
	acct := h.Kid
	switch {
	case h.JWK != nil:
		key = *h.JWK
	case acct != "":
		k, ok := ca.accounts[acct]
		if !ok || ca.forgetAccounts {
			ca.forgetAccounts = false
			delete(ca.accounts, acct)
			ca.mu.Unlock()
			problem(w, http.StatusBadRequest, "accountDoesNotExist", "no such account")
			return
		}
		key = k
	}
	ca.mu.Unlock()
	pub, err := key.public()
	if err != nil {
		problem(w, http.StatusBadRequest, "badPublicKey", "bad key")
		return
	}
	if !validJWS(m, h.Alg, pub) {
		problem(w, http.StatusUnauthorized, "malformed", "bad signature")
		return
	}

	path := r.URL.Path
	switch {
	case path == "/new-account":
		ca.newAccount(w, key, payload)
	case path == "/key-change":
		ca.changeKey(w, acct, key, payload)
	case path == "/new-order":
		ca.newOrder(w, acct, payload)
	case strings.HasPrefix(path, "/authz/"):
		ca.withOrder(w, path, "/authz/", func(o *fakeOrder) { ca.writeAuthz(w, o) })
	case strings.HasPrefix(path, "/chall/"):
		ca.withOrder(w, path, "/chall/", func(o *fakeOrder) { ca.challenge(w, o, key) })
	case strings.HasPrefix(path, "/order/") && strings.HasSuffix(path, "/finalize"):
		ca.withOrder(w, strings.TrimSuffix(path, "/finalize"), "/order/", func(o *fakeOrder) { ca.finalize(w, o, payload) })
	case strings.HasPrefix(path, "/order/"):
		if ca.count(func() int { return ca.orderGetErrors }) > 0 {
			problem(w, http.StatusServiceUnavailable, "serverInternal", "try later")
			return
		}
		if ca.count(func() int { ca.orderGetGarbage--; return ca.orderGetGarbage + 1 }) > 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html>"))
			return
		}
		if ca.count(func() int { return b2i(ca.orderGetCut) }) > 0 {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(cutHeader, "1")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":`))
			return
		}
		ca.mu.Lock()
		ra := ca.orderGetRA
		ca.mu.Unlock()
		if ra != "" {
			w.Header().Set("Retry-After", ra)
			problem(w, http.StatusTooManyRequests, "rateLimited", "slow down")
			return
		}
		if ca.count(func() int { return b2i(ca.orderGetPlain) }) > 0 {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("gone: raw CA body"))
			return
		}
		ca.withOrder(w, path, "/order/", func(o *fakeOrder) { ca.writeOrder(w, http.StatusOK, o) })
	case strings.HasPrefix(path, "/cert/"):
		ca.withOrder(w, path, "/cert/", func(o *fakeOrder) {
			ca.mu.Lock()
			ca.certFetches++
			// The self-loop stops after a few rounds so a client that
			// follows it fails the test instead of running away.
			if ca.certLinks && ca.certFetches <= 3 {
				self := ca.base + path
				w.Header().Add("Link", "<"+self+`>;rel="up"`)
				w.Header().Add("Link", "<"+self+`>;rel="alternate"`)
			}
			ca.mu.Unlock()
			w.Header().Set("Content-Type", "application/pem-certificate-chain")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: o.leaf}), ca.caPEM...))
		})
	default:
		problem(w, http.StatusNotFound, "malformed", "no such resource")
	}
}

func validJWS(m jwsMsg, alg string, pub *ecdsa.PublicKey) bool {
	data := []byte(m.Protected + "." + m.Payload)
	var digest []byte
	switch {
	case alg == "ES256" && pub.Curve == elliptic.P256():
		h := sha256.Sum256(data)
		digest = h[:]
	case alg == "ES384" && pub.Curve == elliptic.P384():
		h := sha512.Sum384(data)
		digest = h[:]
	default:
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(m.Signature)
	n := len(digest)
	return err == nil && len(sig) == 2*n && ecdsa.Verify(pub, digest, new(big.Int).SetBytes(sig[:n]), new(big.Int).SetBytes(sig[n:]))
}

func (ca *fakeCA) changeKey(w http.ResponseWriter, acct string, old jwk, payload []byte) {
	var inner jwsMsg
	var header jwsHeader
	var req struct {
		Account string
		OldKey  jwk
	}
	if err := json.Unmarshal(payload, &inner); err != nil {
		ca.t.Error(err)
		return
	}
	h, _ := base64.RawURLEncoding.DecodeString(inner.Protected)
	b, _ := base64.RawURLEncoding.DecodeString(inner.Payload)
	if json.Unmarshal(h, &header) != nil || header.JWK == nil || header.URL != ca.base+"/key-change" ||
		json.Unmarshal(b, &req) != nil || req.Account != acct || req.OldKey != old {
		problem(w, 400, "malformed", "invalid rollover")
		return
	}
	next := *header.JWK
	pub, err := next.public()
	if err != nil || !validJWS(inner, header.Alg, pub) {
		problem(w, 400, "malformed", "invalid inner signature")
		return
	}
	ca.set(func() {
		delete(ca.byThumb, old.thumbprint())
		ca.byThumb[next.thumbprint()] = acct
		ca.accounts[acct] = next
	})
	w.WriteHeader(http.StatusOK)
}

func (ca *fakeCA) newAccount(w http.ResponseWriter, key jwk, payload []byte) {
	var req struct{ OnlyReturnExisting bool }
	if json.Unmarshal(payload, &req) == nil && req.OnlyReturnExisting {
		ca.mu.Lock()
		u := ca.byThumb[key.thumbprint()]
		ok := u != "" && ca.accounts[u] == key
		ca.mu.Unlock()
		if !ok {
			problem(w, 400, "accountDoesNotExist", "no such account")
			return
		}
		w.Header().Set("Location", u)
		writeJSON(w, http.StatusOK, map[string]string{"status": "valid"})
		return
	}
	if ca.eabKey != nil {
		if err := ca.checkEAB(payload, key); err != nil {
			problem(w, http.StatusUnauthorized, "externalAccountRequired", err.Error())
			return
		}
	}
	ca.mu.Lock()
	tp := key.thumbprint()
	u, ok := ca.byThumb[tp]
	if !ok || ca.accounts[u] == (jwk{}) {
		ca.newAccounts++
		u = fmt.Sprintf("%s/acct/%d", ca.base, ca.newAccounts)
		ca.byThumb[tp] = u
		ca.accounts[u] = key
	}
	ca.mu.Unlock()
	w.Header().Set("Location", u)
	writeJSON(w, http.StatusCreated, map[string]string{"status": "valid"})
}

func (ca *fakeCA) newOrder(w http.ResponseWriter, acct string, payload []byte) {
	var req struct {
		Identifiers []acmez.Identifier `json:"identifiers"`
		Replaces    string             `json:"replaces"`
	}
	if err := json.Unmarshal(payload, &req); err != nil || len(req.Identifiers) != 1 {
		problem(w, http.StatusBadRequest, "malformed", "one identifier expected")
		return
	}
	ca.mu.Lock()
	ca.inOrder++
	ca.maxInOrder = max(ca.maxInOrder, ca.inOrder)
	block, entered := ca.blockOrder, ca.enteredOrder
	ca.mu.Unlock()
	defer ca.set(func() { ca.inOrder-- })
	if entered != nil {
		entered <- struct{}{}
	}
	if block != nil {
		<-block
	}

	ca.mu.Lock()
	defer ca.mu.Unlock()
	ca.replaces = append(ca.replaces, req.Replaces)
	if ca.orderRetryAfter != "" {
		ca.refusedOrders++
		w.Header().Set("Retry-After", ca.orderRetryAfter)
		problem(w, http.StatusTooManyRequests, "rateLimited", "too many certificates, see https://letsencrypt.org/docs/rate-limits/")
		return
	}
	if req.Replaces != "" && ca.refuseReplaces > 0 {
		ca.refuseReplaces--
		ca.refusedOrders++
		if ca.replacesRA != "" {
			w.Header().Set("Retry-After", ca.replacesRA)
		}
		status, typ := http.StatusConflict, "alreadyReplaced"
		if ca.refuseStatus != 0 {
			status, typ = ca.refuseStatus, ca.refuseType
		}
		problem(w, status, typ, "replacement refused")
		return
	}
	if ca.badNonceOrders > 0 {
		ca.badNonceOrders--
		ca.refusedOrders++
		problem(w, http.StatusBadRequest, "badNonce", "stale nonce")
		return
	}
	ca.newOrders++
	if ca.dropNewOrders > 0 {
		ca.dropNewOrders--
		w.Header().Set(dropHeader, "1")
	}
	o := &fakeOrder{
		id:     ca.newOrders,
		acct:   acct,
		domain: req.Identifiers[0].Value,
		token:  randToken(),
		status: "pending",
		authz:  "pending",
	}
	ca.orders[o.id] = o
	ca.writeOrderLocked(w, http.StatusCreated, o)
}

// checkEAB verifies the external account binding as RFC 8555 §7.3.4
// describes it: an HS256 JWS by the pre-shared key over the account key.
func (ca *fakeCA) checkEAB(payload []byte, key jwk) error {
	var req struct {
		EAB *jwsMsg `json:"externalAccountBinding"`
	}
	if err := json.Unmarshal(payload, &req); err != nil || req.EAB == nil {
		return errors.New("binding missing")
	}
	hb, _ := base64.RawURLEncoding.DecodeString(req.EAB.Protected)
	var h struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
		URL string `json:"url"`
	}
	if err := json.Unmarshal(hb, &h); err != nil || h.Alg != "HS256" || h.Kid != ca.eabKid || h.URL != ca.base+"/new-account" {
		return errors.New("binding header")
	}
	mac := hmac.New(sha256.New, ca.eabKey)
	mac.Write([]byte(req.EAB.Protected + "." + req.EAB.Payload))
	sig, _ := base64.RawURLEncoding.DecodeString(req.EAB.Signature)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return errors.New("binding MAC")
	}
	pb, _ := base64.RawURLEncoding.DecodeString(req.EAB.Payload)
	var bound jwk
	if json.Unmarshal(pb, &bound) != nil || bound.thumbprint() != key.thumbprint() {
		return errors.New("binding names another key")
	}
	return nil
}

func randToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (ca *fakeCA) withOrder(w http.ResponseWriter, path, prefix string, f func(*fakeOrder)) {
	id, err := strconv.Atoi(strings.TrimPrefix(path, prefix))
	ca.mu.Lock()
	o := ca.orders[id]
	ca.mu.Unlock()
	if err != nil || o == nil {
		problem(w, http.StatusNotFound, "malformed", "no such resource")
		return
	}
	f(o)
}

func (ca *fakeCA) writeOrder(w http.ResponseWriter, code int, o *fakeOrder) {
	ca.mu.Lock()
	defer ca.mu.Unlock()
	ca.writeOrderLocked(w, code, o)
}

func (ca *fakeCA) writeOrderLocked(w http.ResponseWriter, code int, o *fakeOrder) {
	status := o.status
	if status == "valid" && o.processing > 0 {
		o.processing--
		status = "processing"
	}
	v := map[string]any{
		"status":         status,
		"expires":        ca.clock.Now().Add(7 * 24 * time.Hour),
		"identifiers":    []acmez.Identifier{{Type: "dns", Value: o.domain}},
		"authorizations": []string{fmt.Sprintf("%s/authz/%d", ca.base, o.id)},
		"finalize":       fmt.Sprintf("%s/order/%d/finalize", ca.base, o.id),
	}
	if status == "valid" {
		v["certificate"] = fmt.Sprintf("%s/cert/%d", ca.base, o.id)
	}
	w.Header().Set("Location", fmt.Sprintf("%s/order/%d", ca.base, o.id))
	writeJSON(w, code, v)
}

func (ca *fakeCA) writeAuthz(w http.ResponseWriter, o *fakeOrder) {
	ca.mu.Lock()
	defer ca.mu.Unlock()
	ch := map[string]any{
		"type":   "http-01",
		"url":    fmt.Sprintf("%s/chall/%d", ca.base, o.id),
		"token":  o.token,
		"status": o.authz,
	}
	if o.chalErr != nil {
		ch["error"] = o.chalErr
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"identifier": acmez.Identifier{Type: "dns", Value: o.domain},
		"status":     o.authz,
		"challenges": []any{ch},
	})
}

// challenge validates synchronously, so the manager's next authorization
// fetch already sees the result and acmez never sleeps a poll interval.
func (ca *fakeCA) challenge(w http.ResponseWriter, o *fakeOrder, key jwk) {
	want := o.token + "." + key.thumbprint()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, challengePrefix+o.token, nil)
	req.Host = o.domain
	ca.validate.ServeHTTP(rec, req)
	got := rec.Body.String()
	ca.mu.Lock()
	switch {
	case ca.failValidation[o.domain] || rec.Code != http.StatusOK || got != want:
		o.authz, o.status = "invalid", "invalid"
		detail := "Invalid response from http://" + o.domain + challengePrefix + o.token
		if ca.echoKeyAuth {
			detail += ": expected \"" + want + "\""
		}
		typ := ca.failType
		if typ == "" {
			typ = acmez.ProblemTypeConnection
		}
		o.chalErr = &acmez.Problem{Type: typ, Detail: detail, Status: 400}
	default:
		o.authz, o.status = "valid", "ready"
	}
	status := o.authz
	ca.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"type": "http-01", "url": fmt.Sprintf("%s/chall/%d", ca.base, o.id), "token": o.token, "status": status})
}

func (ca *fakeCA) finalize(w http.ResponseWriter, o *fakeOrder, payload []byte) {
	var req struct {
		CSR string `json:"csr"`
	}
	_ = json.Unmarshal(payload, &req)
	der, err := base64.RawURLEncoding.DecodeString(req.CSR)
	if err != nil {
		problem(w, http.StatusBadRequest, "badCSR", "csr")
		return
	}
	csr, err := x509.ParseCertificateRequest(der)
	if err != nil || csr.CheckSignature() != nil {
		problem(w, http.StatusBadRequest, "badCSR", "csr")
		return
	}
	ca.mu.Lock()
	if ca.dropFinalize {
		ca.dropFinalize, ca.down = false, true
		ca.mu.Unlock()
		w.Header().Set(dropHeader, "1")
		return
	}
	if o.status != "ready" {
		ca.mu.Unlock()
		problem(w, http.StatusForbidden, "orderNotReady", "order is "+o.status)
		return
	}
	if len(csr.DNSNames) != 1 || csr.DNSNames[0] != o.domain || csr.Subject.CommonName != "" {
		ca.mu.Unlock()
		problem(w, http.StatusBadRequest, "badCSR", "names")
		return
	}
	nb := ca.clock.Now().Add(ca.notBeforeOffset)
	o.leaf = ca.sign(ca.t, o.domain, csr.PublicKey, nb, nb.Add(ca.lifetime))
	o.status = "valid"
	o.processing = ca.processingPolls
	drop := ca.dropAfterFinal
	if drop {
		ca.dropAfterFinal = false
		ca.down = true
	}
	ca.mu.Unlock()
	if drop {
		w.Header().Set(dropHeader, "1")
		return
	}
	ca.writeOrder(w, http.StatusOK, o)
}

// logBuffer collects log output safely across goroutines.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
