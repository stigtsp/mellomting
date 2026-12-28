// Package backend is the bounded OpenAI-compatible upstream client
// (PLAN §15, §16, §17, §18, §22, §24).
//
// Guarantees:
//   - destination is checked against the backend network policy
//     (PLAN §16); every new connection re-validates the selected IP;
//   - MPTCP is explicitly disabled on the dialer (PLAN §61, §83);
//   - client-controlled auth/identity headers are never forwarded; the
//     backend credential is injected only from trusted configuration
//     (PLAN §17, §18);
//   - admission is bounded by max_concurrency + queue_size with a
//     queue_timeout (PLAN §22);
//   - responses are bounded: non-stream bodies by max_response_bytes,
//     headers by header_timeout; stream idleness is enforced by the
//     caller (PLAN §24).
package backend

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"mellomting/internal/config"
	"mellomting/internal/sandbox"
	"mellomting/internal/securefile"
)

// Sanitized error classes (PLAN §43). These never carry backend
// hostnames, bodies, or secrets into logs or client responses.
//
// Retry classification (PLAN §23): ErrConnect and ErrDialTimeout denote
// a connection failure before any response byte was observed; they are
// the client-side connection failures the proxy may retry or fall back,
// and they poison passive health. ErrHeaderTimeout is a distinct class —
// the connection was established but the first response byte did not
// arrive within header_timeout — and is deliberately NOT retried: it is
// a latency/capacity signal, and retrying would re-issue a full
// generation that cannot succeed within the header bound (X6). It also
// does not poison passive health. ErrQueueFull (no queue slot) and
// ErrQueueTimeout (a queue slot, but no concurrency slot within
// queue_timeout) are admission failures: fallback candidates, not
// health-poisoning. ErrTimeout covers bounded total/body timeouts, which
// are not on the PLAN §23 retry list.
var (
	ErrConnect       = errors.New("backend_connect")
	ErrDialTimeout   = errors.New("backend_dial_timeout")
	ErrHeaderTimeout = errors.New("backend_header_timeout")
	ErrTimeout       = errors.New("backend_timeout")
	ErrQueueFull     = errors.New("backend_queue_full")
	ErrQueueTimeout  = errors.New("backend_queue_timeout")
	ErrDraining      = errors.New("backend_draining")
	// ErrGone reports an attached backend whose connection was gone
	// before the request was sent: nothing reached it, so another
	// replica may take the request at no cost (PLAN §104).
	ErrGone     = errors.New("backend_gone")
	ErrPolicy   = errors.New("backend_network_policy")
	ErrTooLarge = errors.New("backend_response_too_large")
)

// Upstream is a non-2xx response from the backend. The body is buffered
// by the client and is never forwarded to the client verbatim; Detail
// carries the bounded, sanitized part of it that is safe to diagnose
// with.
type Upstream struct {
	Status int
	Detail Detail
}

// Error deliberately omits Detail. An error string is wrapped and
// re-logged by callers that know nothing of its provenance, so the
// diagnostic stays a field the proxy reads on purpose rather than text
// that rides along into any log line (PLAN §43).
func (e *Upstream) Error() string { return fmt.Sprintf("upstream status %d", e.Status) }

// Policy is the backend egress policy (PLAN §16).
type Policy struct {
	Mode  string // "loopback-only", "allowed-cidrs", or "any"
	CIDRs []*net.IPNet
}

func (p Policy) allow(ip net.IP) bool {
	switch p.Mode {
	case "any":
		return true
	case "allowed-cidrs":
		v4 := ip.To4()
		for _, c := range p.CIDRs {
			if c.Contains(ip) || (v4 != nil && c.Contains(v4)) {
				return true
			}
		}
		return false
	default: // "loopback-only"
		return ip.IsLoopback()
	}
}

// Resolver resolves hostnames to IP addresses. net.DefaultResolver
// satisfies it; tests inject a stub to exercise a hanging or failing
// resolver without touching the process-global default (T-M14).
type Resolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

// Options configures one backend client.
type Options struct {
	Name string
	Cfg  config.Backend
	// Network is the egress policy (PLAN §16).
	Network Policy
	// MaxResponseBytes bounds buffered (non-stream and error) upstream
	// responses (PLAN §9.1). Live streams are bounded by the same cap on
	// emitted bytes in the proxy pump (FIX-12).
	MaxResponseBytes int
	Log              *slog.Logger
	// Admission is the slot pool this client admits through. Clients
	// for the same inference server pass the same one; nil gives the
	// client a pool of its own, sized from Cfg.
	Admission *Admission
	// Resolver overrides the DNS resolver used for outbound dials.
	// Defaults to net.DefaultResolver. Testing hook (T-M14).
	Resolver Resolver
	// RootCAs verifies https backends. It must be supplied by the
	// caller, because crypto/x509 otherwise reads the system trust
	// store on the first handshake — which happens after the sandbox is
	// applied, and the policy grants no path to it (PLAN §58). The
	// result would be an empty pool and every backend request failing
	// verification against a certificate that is in fact trusted.
	RootCAs *x509.CertPool
	// Transport, when set, carries every request instead of a dialing
	// transport: an attached connector (PLAN §104) is reached over the
	// connection it opened, never by dialing out, so the egress policy,
	// base URL host and connect timeout do not apply. The base URL only
	// supplies the scheme and path prefix.
	Transport http.RoundTripper
	// Untrusted marks a backend whose operator is not this daemon's
	// operator: an attached connector. The proxy bounds what such a backend
	// can claim (PLAN §104.6).
	Untrusted bool
}

// Client owns one backend's connection and admission state.
type Client struct {
	base             *url.URL
	apiKey           string
	requestTimeout   time.Duration
	streamIdle       time.Duration
	maxResponseBytes int
	// http is used for streaming requests: it applies
	// header_timeout through upload and receipt of response headers.
	http *http.Client
	// httpPlain is used for non-streaming requests: its header bound is
	// the completion bound (request_timeout), because for non-streaming
	// work headers arrive only when the whole completion is ready
	// (X6: a 30s+ generation must not be truncated by header_timeout).
	httpPlain *http.Client
	adm       *Admission
	untrusted bool
}

// Untrusted reports whether the backend is an attached connector, whose
// reported usage and headers the proxy must bound (PLAN §104.6).
func (c *Client) Untrusted() bool { return c.untrusted }

// Admission is the PLAN §22 slot pool of one inference server: at most
// max_concurrency requests in flight and queue_size waiting, however
// many clients admit through it.
type Admission struct {
	queue        chan struct{}
	conc         chan struct{}
	queueTimeout time.Duration
	// drain is closed once the daemon starts shutting down, releasing
	// every request parked in acquire. queue_timeout is far longer than
	// the shutdown grace period, so without this a restart under load
	// would sever queued requests mid-wait: their handlers never reach
	// the deferred accounting call, and their clients get a connection
	// reset instead of the sanitized 503 the drain exists to produce.
	drain     chan struct{}
	drainOnce sync.Once
}

// NewAdmission builds a slot pool from a backend's admission settings.
func NewAdmission(cfg config.Backend) *Admission {
	return &Admission{
		queue:        make(chan struct{}, max(cfg.QueueSize, 0)),
		conc:         make(chan struct{}, max(cfg.MaxConcurrency, 1)),
		queueTimeout: cfg.QueueTimeout.Duration(),
		drain:        make(chan struct{}),
	}
}

// Drain releases every request waiting for admission and makes later
// waits fail immediately (PLAN §74.2). Requests already forwarded are
// untouched: they are the ones the grace period is for. It is
// idempotent, and drains every client sharing this client's admission.
func (c *Client) Drain() {
	c.adm.drainOnce.Do(func() { close(c.adm.drain) })
}

// maxBackendResponseHeaderBytes bounds the backend response header size
// so a misbehaving backend cannot grow its headers unboundedly (T-L7).
const maxBackendResponseHeaderBytes = 64 << 10

// New builds a validated backend client (PLAN §15.1, §16, §17).
func New(o Options) (*Client, error) {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	policy, err := parsePolicy(o.Network)
	if err != nil {
		return nil, fmt.Errorf("backend %s: %w", o.Name, err)
	}
	resolver := o.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}

	u, err := ParseBaseURL(o.Cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("backend %s: %w", o.Name, err)
	}
	host, _ := splitHostPort(u)
	if o.Transport != nil {
		// No dial happens, so there is no address to check.
	} else if ip := net.ParseIP(host); ip != nil {
		if !policy.allow(ip) {
			return nil, fmt.Errorf("backend %s: %w", o.Name, ErrPolicy)
		}
	} else if policy.Mode != "any" {
		o.Log.Info("backend uses a DNS name; the resolved IP is validated per connection",
			"backend", o.Name, "host", host, "mode", policy.Mode)
	}

	var apiKey string
	if o.Cfg.APIKeyFile != "" {
		data, err := securefile.Read(o.Cfg.APIKeyFile, 4096)
		if err != nil {
			return nil, fmt.Errorf("backend %s: read api_key_file: %w", o.Name, err)
		}
		apiKey = strings.TrimSpace(string(data))
		if apiKey == "" {
			return nil, fmt.Errorf("backend %s: api_key_file is empty", o.Name)
		}
	}

	adm := o.Admission
	if adm == nil {
		adm = NewAdmission(o.Cfg)
	}
	maxConc := cap(adm.conc)

	t := &http.Transport{
		// Bound physical connections to the backend host by the
		// admission concurrency cap: at most maxConc requests are
		// in-flight to a backend, so more connections can never be
		// needed per pool (T-L7). Match the idle pool to the same cap:
		// Go's default MaxIdleConnsPerHost (2) makes MaxIdleConns alone
		// inert, tearing down and re-handshaking connections under
		// bursty load (M18).
		//
		// The X6 split below clones this template twice and each clone
		// owns an independent pool, so the per-backend socket ceiling is
		// 2*maxConc, not maxConc: admission caps requests globally, but
		// a workload mixing streaming and non-streaming requests spreads
		// them across both pools. Size the host fd budget accordingly
		// (§9.1). The cap is deliberately not halved, which would let
		// one pool starve while the other sits idle.
		MaxIdleConns:        maxConc,
		MaxIdleConnsPerHost: maxConc,
		MaxConnsPerHost:     maxConc,
		IdleConnTimeout:     90 * time.Second,
		// net/http can continue a dial after the request is canceled.
		TLSHandshakeTimeout: o.Cfg.ConnectTimeout.Duration(),
		DialContext:         DialContext(policy, o.Cfg.ConnectTimeout.Duration(), resolver),
		// PLAN §9.2 SHOULD: the proxy passes response bodies through
		// byte-identical; transparent gzip decoding would corrupt the
		// accounting byte count and SSE framing (T-L7).
		DisableCompression:     true,
		MaxResponseHeaderBytes: maxBackendResponseHeaderBytes,
	}
	if o.RootCAs != nil {
		t.TLSClientConfig = &tls.Config{RootCAs: o.RootCAs, MinVersion: tls.VersionTLS12}
	}
	// ResponseHeaderTimeout starts only after the upload completes.
	// Bound the entire round trip up to headers, even on a stalled write.
	tStream := t.Clone()
	// Non-streaming: headers arrive only when the completion is done
	// (X6). Bounding that wait by header_timeout truncates legitimate
	// long generations; the completion-appropriate bound is the total
	// request_timeout (the context deadline applies the same bound).
	tPlain := t.Clone()
	tPlain.ResponseHeaderTimeout = o.Cfg.RequestTimeout.Duration()
	var rtStream, rtPlain http.RoundTripper = tStream, tPlain
	if o.Transport != nil {
		// An injected transport has no ResponseHeaderTimeout of its own,
		// so the same split is applied around it: streams wait
		// header_timeout for headers, non-streaming requests the whole
		// request_timeout (X6).
		rtStream = o.Transport
		rtPlain = headerTimeout{rt: o.Transport, d: o.Cfg.RequestTimeout.Duration()}
	}

	return &Client{
		base:             u,
		apiKey:           apiKey,
		requestTimeout:   o.Cfg.RequestTimeout.Duration(),
		streamIdle:       o.Cfg.StreamIdleTimeout.Duration(),
		maxResponseBytes: o.MaxResponseBytes,
		// Redirects are never followed (X3): the backend must not be
		// able to steer the connection to another host/path, where the
		// Authorization header and body would be re-sent. A 3xx is
		// returned to Forward and classified as an upstream error.
		http: &http.Client{
			Transport: headerTimeout{rt: rtStream, d: o.Cfg.HeaderTimeout.Duration()},
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		httpPlain: &http.Client{
			Transport: rtPlain,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		adm:       adm,
		untrusted: o.Untrusted,
	}, nil
}

// parsePolicy validates a policy at startup (fail closed).
func parsePolicy(p Policy) (Policy, error) {
	switch p.Mode {
	case "loopback-only", "any":
		return p, nil
	case "allowed-cidrs":
		if len(p.CIDRs) == 0 {
			return Policy{}, errors.New("network policy allowed-cidrs needs cidrs")
		}
		return p, nil
	default:
		return Policy{}, fmt.Errorf("unsupported backend network mode %q", p.Mode)
	}
}

// ParseBaseURL applies PLAN §15.1 URL validation.
func ParseBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("malformed base_url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("base_url scheme must be http or https")
	}
	if u.Fragment != "" {
		return nil, errors.New("base_url must not contain a fragment")
	}
	if u.User != nil {
		return nil, errors.New("base_url must not contain userinfo")
	}
	if u.RawQuery != "" {
		return nil, errors.New("base_url must not contain a query string")
	}
	if u.Path != "" && u.Path != "/" {
		return nil, errors.New("base_url path must be empty or \"/\" (endpoint construction must stay unambiguous)")
	}
	if u.Hostname() == "" {
		return nil, errors.New("base_url must have a host")
	}
	// A trailing colon ("http://host:") parses as a present-but-empty
	// port. net.SplitHostPort accepts it, so the scheme-default fallback
	// in splitHostPort never fires and both the dialer and the Landlock
	// port policy are left with no port at all. Reject it rather than
	// resolve it (found by FuzzSplitHostPort).
	if _, port, err := net.SplitHostPort(u.Host); err == nil && port == "" {
		return nil, errors.New("base_url port must not be empty")
	}
	return u, nil
}

func splitHostPort(u *url.URL) (string, string) {
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		// Scheme default, shared with the Landlock sandbox so the two
		// can never disagree about the granted port (T-Q6).
		port, _ = sandbox.DefaultPortForScheme(u.Scheme)
		return u.Hostname(), port
	}
	return host, port
}

// DialContext returns a DialContext that enforces the egress policy on
// every new connection (PLAN §16.2: revalidate each new connection) and
// disables MPTCP (PLAN §61). The whole dial — DNS resolution included —
// is bounded by the connect timeout (T-M14): a silent resolver must not
// pin an admission slot indefinitely, and a slow resolver must surface
// as a dial timeout (never a plain ErrConnect that would misclassify the
// failure and feed passive-health poisoning).
func DialContext(p Policy, connectTimeout time.Duration, resolver Resolver) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if network != "tcp" && network != "tcp4" && network != "tcp6" {
			return nil, fmt.Errorf("unexpected network %q", network)
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, ErrConnect
		}
		timeout := connectTimeout
		if timeout == 0 {
			timeout = 30 * time.Second
		}
		// The deadline covers name resolution and the TCP connect (T-M14).
		dialCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		var targets []net.IP
		if ip := net.ParseIP(host); ip != nil {
			if p.allow(ip) {
				targets = append(targets, ip)
			}
		} else {
			ips, err := resolver.LookupIPAddr(dialCtx, host)
			if err != nil {
				if isTimeout(err) {
					return nil, ErrDialTimeout
				}
				return nil, ErrConnect
			}
			for _, ip := range ips {
				if p.allow(ip.IP) {
					targets = append(targets, ip.IP)
				}
			}
		}
		if len(targets) == 0 {
			return nil, ErrPolicy
		}
		// A name can resolve to an address its server does not listen on,
		// as localhost does with ::1 for an IPv4-only server. Try each
		// address, and report the first failure: it is the preferred one.
		var first error
		for i, ip := range targets {
			conn, err := dialShare(dialCtx, net.JoinHostPort(ip.String(), port), len(targets)-i)
			if err == nil {
				return conn, nil
			}
			if first == nil {
				first = dialError(err)
			}
			if dialCtx.Err() != nil {
				break
			}
		}
		return nil, first
	}
}

// minDialShare is the least time one of several addresses gets, as in
// net.Dialer.
const minDialShare = 2 * time.Second

// dialShare dials one address with an equal share of the time ctx has
// left for it and the addresses after it, so one that never answers
// leaves time for the next.
func dialShare(ctx context.Context, target string, left int) (net.Conn, error) {
	if deadline, ok := ctx.Deadline(); ok && left > 1 {
		share := max(time.Until(deadline)/time.Duration(left), minDialShare)
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, share)
		defer cancel()
	}
	var d net.Dialer
	d.SetMultipathTCP(false) // PLAN §61, §83
	return d.DialContext(ctx, "tcp", target)
}

// isTimeout reports whether an error is a resolution/dial timeout or
// deadline expiry (T-M14). DNS errors carry their own timeout flag;
// context deadlines and net.Error timeouts are also covered.
func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if de, ok := errors.AsType[*net.DNSError](err); ok {
		return de.IsTimeout || de.IsTemporary
	}
	ne, ok := errors.AsType[net.Error](err)
	return ok && ne.Timeout()
}

func dialError(err error) error {
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return ErrDialTimeout
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrDialTimeout
	}
	return ErrConnect
}

// Request is one sanitized outbound request (PLAN §18). Headers must be
// allow-listed by the proxy; Mellomting-owned
// headers (Host, Authorization, X-Api-Key, *Forwarded*) are never part of
// a Request.
type Request struct {
	Method string
	Path   string // e.g. "/v1/chat/completions"
	Body   []byte
	// RetainBody holds the request byte budget for one outgoing body until
	// the transport closes it. Rewinds receive independent holds.
	RetainBody    func() func()
	Headers       map[string][]string
	Stream        bool
	AnthropicBeta bool // only the literal beta=true query, never client credentials
	// Admitted, when set, is called once this request holds a backend
	// concurrency slot and is about to be sent upstream. Waiting for a
	// slot and waiting for the model are both "slow" from outside and
	// have opposite causes — a saturated backend against a slow
	// generation — so an observer needs to be told where the boundary
	// is. It runs on the caller's goroutine and must not block.
	Admitted func()
}

// Result is the upstream response. Body is live only for 2xx stream
// responses; everything else is fully buffered in BodyBytes and the
// original stream is closed. For a live stream Body the admission slot
// is held for the lifetime of the response: Close must be called to
// release it (PLAN §22: per-backend concurrency bounds streams too).
type Result struct {
	Status    int
	Header    http.Header
	Body      io.ReadCloser
	BodyBytes []byte
	hold      *hold // admission slot; transferred to the Result for streams
	closeOnce sync.Once
}

// Close releases the stream, if any, and the admission slot that is
// held for a live stream response. It is idempotent.
func (r *Result) Close() {
	// once, not a nil check: the admission slot must be released exactly
	// once even if two goroutines close concurrently, or the second
	// release would hand out a slot nobody holds.
	r.closeOnce.Do(func() {
		if r.Body != nil {
			r.Body.Close()
		}
		if r.hold != nil {
			r.hold.release()
			r.hold = nil
		}
	})
}

// hold is the admission handle (PLAN §22) of a request admitted by acquire:
// it carries the concurrency token the request keeps for its lifetime.
// Inflight counts it as one active request once acquire has returned;
// until then a queue-admitted request still holds its queue token too
// (see the Inflight note on the transient double count).
type hold struct{ a *Admission }

func (h *hold) release() {
	<-h.a.conc
}

// acquire implements PLAN §22 admission. A concurrency slot is taken
// immediately when one is free, so idle capacity is never gated by the
// queue (a request is admitted whenever a concurrency slot OR a queue
// slot is available, not only when a queue slot is). Only when
// concurrency is saturated does the request take a queue slot to wait,
// bounded by queue_size and queue_timeout. Failures are bounded and never
// wait indefinitely.
func (c *Client) acquire(ctx context.Context) (*hold, error) {
	a := c.adm
	select {
	case <-a.drain:
		return nil, ErrDraining
	default:
	}
	select {
	case a.conc <- struct{}{}:
		return &hold{a: a}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	// Concurrency is saturated: take a queue slot to wait for one. The
	// queue token is released when acquire returns (admitted or not), so
	// it gates only waiters, never in-flight requests.
	select {
	case a.queue <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
		// Prefer a concurrent client disconnect to a queue refusal.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, ErrQueueFull
	}
	defer func() { <-a.queue }()

	timer := time.NewTimer(a.queueTimeout)
	defer timer.Stop()
	select {
	case a.conc <- struct{}{}:
		return &hold{a: a}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-a.drain:
		return nil, ErrDraining
	case <-timer.C:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, ErrQueueTimeout
	}
}

// Forward issues one bounded request to the backend (PLAN §15, §18, §24).
func (c *Client) Forward(ctx context.Context, req Request) (*Result, error) {
	h, err := c.acquire(ctx)
	if err != nil {
		return nil, err
	}
	if req.Admitted != nil {
		req.Admitted()
	}

	// Plain requests have one total deadline. A requested stream gets a
	// body deadline only if the response turns out to be buffered.
	var cancelBuffered context.CancelCauseFunc
	if c.requestTimeout > 0 {
		if req.Stream {
			ctx, cancelBuffered = context.WithCancelCause(ctx)
		} else {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, c.requestTimeout)
			defer cancel()
		}
	}
	resp, err := c.send(ctx, req)
	if err != nil {
		if cancelBuffered != nil {
			cancelBuffered(nil)
		}
		h.release()
		return nil, err
	}
	result := &Result{Status: resp.StatusCode, Header: resp.Header}
	if req.Stream && resp.StatusCode == http.StatusOK && isEventStream(resp) {
		result.Body, result.hold = resp.Body, h
		if cancelBuffered != nil {
			result.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: func() { cancelBuffered(nil) }}
		}
		return result, nil
	}

	defer resp.Body.Close()
	defer h.release()
	if cancelBuffered != nil {
		defer cancelBuffered(nil)
		timer := time.AfterFunc(c.requestTimeout, func() { cancelBuffered(ErrTimeout) })
		defer timer.Stop()
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(c.maxResponseBytes)+1))
	if err != nil {
		if cancelBuffered != nil && context.Cause(ctx) == ErrTimeout {
			return nil, ErrTimeout
		}
		return nil, bodyReadError(err)
	}
	if len(data) > c.maxResponseBytes {
		return nil, ErrTooLarge
	}
	result.BodyBytes = data
	// Redirects are terminal upstream errors; never relay their Location.
	if resp.StatusCode >= 300 {
		return result, &Upstream{Status: resp.StatusCode, Detail: upstreamDetail(data)}
	}
	return result, nil
}

func (c *Client) send(ctx context.Context, req Request) (*http.Response, error) {
	path := req.Path
	if c.base.Path != "" {
		path = c.base.Path + strings.TrimLeft(req.Path, "/")
	}
	u := &url.URL{Scheme: c.base.Scheme, Host: c.base.Host, Path: path}

	if req.AnthropicBeta {
		u.RawQuery = "beta=true"
	}
	outReq, err := http.NewRequestWithContext(ctx, req.Method, u.String(), bytes.NewReader(req.Body))
	if err != nil {
		return nil, ErrConnect
	}
	if req.RetainBody != nil && len(req.Body) > 0 {
		upload := &uploadSource{data: req.Body, retain: req.RetainBody}
		outReq.GetBody = upload.open
		outReq.Body, _ = upload.open()
		defer upload.forget()
	}
	for k, vs := range req.Headers {
		for _, v := range vs {
			outReq.Header.Add(k, v)
		}
	}
	if c.apiKey != "" {
		outReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	httpClient := c.http
	if !req.Stream {
		httpClient = c.httpPlain
	}
	resp, err := httpClient.Do(outReq)
	if err != nil {
		return nil, requestError(err, req.Stream)
	}
	// Inference never upgrades protocols. An informational or malformed
	// status cannot be the final response written to the client.
	if resp.StatusCode < http.StatusOK {
		resp.Body.Close()
		return nil, errors.New("backend did not return a final status")
	}
	return resp, nil
}

// GetBody can rewind while Client.Do is running. After it returns, the
// response may retain the request, but only still-open readers need its bytes.
type uploadSource struct {
	mu     sync.Mutex
	data   []byte
	retain func() func()
}

func (u *uploadSource) open() (io.ReadCloser, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.data == nil {
		return nil, net.ErrClosed
	}
	return &uploadBody{source: u, reader: bytes.NewReader(u.data), release: u.retain()}, nil
}

func (u *uploadSource) forget() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.data, u.retain = nil, nil
}

type uploadBody struct {
	source  *uploadSource
	reader  *bytes.Reader
	release func()
}

func (b *uploadBody) Read(p []byte) (int, error) {
	b.source.mu.Lock()
	defer b.source.mu.Unlock()
	if b.reader == nil {
		return 0, net.ErrClosed
	}
	return b.reader.Read(p)
}

// Close may race a read or be called twice. Drop the backing slice before
// releasing its budget, even when the response keeps this body reachable.
func (b *uploadBody) Close() error {
	b.source.mu.Lock()
	defer b.source.mu.Unlock()
	if b.reader != nil {
		b.reader = nil
		b.release()
		b.release = nil
	}
	return nil
}

// isEventStream reports whether the backend is sending a Server-Sent
// Events body.
func isEventStream(resp *http.Response) bool {
	ct := resp.Header.Get("Content-Type")
	return strings.HasPrefix(strings.ToLower(ct), "text/event-stream")
}

// requestError classifies an http.Client.Do error (no response headers
// observed) into a sanitized class (PLAN §43, §23). Mellomting's own
// dialer sentinels pass through unchanged so their retry semantics
// survive the http.Client's url.Error wrapping. The http client
// surfaces both its header bound and the request context deadline as a
// net.Error with Timeout() true (context.DeadlineExceeded itself
// implements net.Error), so the stream flag selects the correct class:
// a streaming request's header bound (ResponseHeaderTimeout =
// header_timeout) is ErrHeaderTimeout, while a non-streaming request's
// total deadline (request_timeout) is ErrTimeout (T-T5).
func requestError(err error, stream bool) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, ErrConnect) || errors.Is(err, ErrPolicy) || errors.Is(err, ErrDialTimeout) || errors.Is(err, ErrGone) {
		return err
	}
	if ne, ok := errors.AsType[net.Error](err); ok {
		if ne.Timeout() {
			if stream {
				return ErrHeaderTimeout
			}
			return ErrTimeout
		}
	}
	return ErrConnect
}

// bodyReadError classifies a buffered body read failure (headers were
// observed). A dropped connection is a connection failure (PLAN §23
// retry candidate); a timeout is the total/body timeout that is not on
// the retry list.
func bodyReadError(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrTimeout
	}
	if ue, ok := errors.AsType[*url.Error](err); ok {
		err = ue.Err
	}
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return ErrTimeout
	}
	return ErrConnect
}

// Inflight reports the current admission load (PLAN §19, §22): queued
// waiters plus active requests. It is an approximate snapshot for
// least-inflight routing and is always >= 0. A waiter that has just been
// admitted holds its queue token and its concurrency token until acquire
// returns, so it is transiently double counted for a few instructions;
// the window is too brief to matter for a routing decision. For live
// streams the slot is held until Result.Close, so Inflight stays
// accurate for the full generation, not just the header exchange.
func (c *Client) Inflight() int {
	return len(c.adm.queue) + len(c.adm.conc)
}

// Admitted reports the requests holding an admission slot.
func (c *Client) Admitted() int { return len(c.adm.conc) }

// AffinityHeader carries a relayed request's session token from an edge
// to an attached connector: equal for requests of one session, and unrelated
// to the client's session ID and key. A connector placing requests across
// several local servers can keep a session on one; it strips the header
// before the server.
const AffinityHeader = "Mellomting-Affinity"

// Capacity reports the admission slots, max_concurrency.
func (c *Client) Capacity() int { return cap(c.adm.conc) }

// Queued reports the requests waiting for an admission slot.
func (c *Client) Queued() int { return len(c.adm.queue) }

// StreamIdleTimeout is the backend stream-idle bound (PLAN §24).
func (c *Client) StreamIdleTimeout() time.Duration { return c.streamIdle }

// PolicyFromConfig builds the egress policy from validated configuration
// and fail-closed validates it. Callers that need a Policy before
// constructing a Client (serve, discovery) use this rather than parsing
// the CIDR list themselves, so the parse and the validation never drift
// apart.
func PolicyFromConfig(bn config.BackendNetwork) (Policy, error) {
	p := Policy{Mode: bn.Mode}
	for _, cidr := range bn.CIDRs {
		_, ipnet, err := net.ParseCIDR(cidr)
		if err != nil {
			// No config-key prefix: discovery builds a policy from
			// --backend flags, where naming a config key the operator
			// never wrote would be misleading. serve's caller reports
			// the same failure against a config file it can name.
			return Policy{}, fmt.Errorf("backend network CIDR %q is not a CIDR", cidr)
		}
		p.CIDRs = append(p.CIDRs, ipnet)
	}
	return parsePolicy(p)
}

// headerTimeout bounds the wait for response headers on a transport
// that does not do it itself, the way http.Transport's
// ResponseHeaderTimeout does: past d the request is canceled and fails
// with a timeout error, which Forward classifies like any header
// timeout. Once headers arrive the bound no longer applies; the body
// is governed by the stream idle and request bounds.
type headerTimeout struct {
	rt http.RoundTripper
	d  time.Duration
}

func (h headerTimeout) RoundTrip(req *http.Request) (*http.Response, error) {
	if h.d <= 0 {
		return h.rt.RoundTrip(req)
	}
	ctx, cancel := context.WithCancel(req.Context())
	timer := time.AfterFunc(h.d, cancel)
	resp, err := h.rt.RoundTrip(req.WithContext(ctx))
	if !timer.Stop() {
		// The timer fired: whatever came back is late.
		if resp != nil {
			_ = resp.Body.Close()
		}
		cancel()
		return nil, errHeaderTimeout
	}
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

// errHeaderTimeout reports a response whose headers did not arrive in
// time. It is a net.Error timeout, like http.Transport's own.
var errHeaderTimeout error = headerTimeoutError{}

type headerTimeoutError struct{}

func (headerTimeoutError) Error() string   { return "timeout awaiting response headers" }
func (headerTimeoutError) Timeout() bool   { return true }
func (headerTimeoutError) Temporary() bool { return true }

// cancelOnClose releases the request context when the body is closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// Probe GETs one of the server's own endpoints, such as /metrics, and
// returns the status and at most limit bytes of body. It runs outside
// admission and records nothing in passive health: it observes the
// server, it is not a request on anyone's behalf. The configured
// credential is sent, and redirects are refused as for requests.
func (c *Client) Probe(ctx context.Context, path string, limit int64) (int, []byte, error) {
	return c.Ask(ctx, http.MethodGet, path, nil, limit)
}

// Ask is Probe with a method and, when body is not nil, a JSON body: the
// form Ollama's /api/show takes.
func (c *Client) Ask(ctx context.Context, method, path string, body []byte, limit int64) (int, []byte, error) {
	u := c.base.Clone()
	u.Path = path
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.httpPlain.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	return resp.StatusCode, data, err
}
