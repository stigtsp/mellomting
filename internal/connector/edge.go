package connector

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mellomting/internal/auth"
	"mellomting/internal/backend"
	"mellomting/internal/backendmetrics"
	"mellomting/internal/config"
	"mellomting/internal/discovery"
	"mellomting/internal/routing"
)

const (
	// discoveryTimeout bounds the attach-time GET /v1/models.
	discoveryTimeout = 30 * time.Second
	// keyCheckInterval is how often attachments are re-checked against
	// the live key store.
	keyCheckInterval = 5 * time.Second
)

// HTTP/2 keepalive, used on both ends: a silent peer is detected and the
// connection closed. Variables only so tests can shorten them.
var (
	pingInterval = 15 * time.Second
	pingTimeout  = 15 * time.Second
)

// backendPrefix starts every attachment's backend name. Configured
// backends are named "auto-...", so the two never collide.
const backendPrefix = "connector-"

// IsBackendName reports whether a backend name is an attached connector's.
func IsBackendName(name string) bool { return strings.HasPrefix(name, backendPrefix) }

// Detach reasons, as logged and as the last state of an attachment.
const (
	reasonConnLost   = "connection closed or lost"     // connector hung up, network or keepalive failure
	reasonGoAway     = "connector detached gracefully" // GOAWAY: connector stopping, server down or models changed
	reasonKey        = "connector key no longer active"
	reasonShutdown   = "edge shutting down"
	reasonDiscovery  = "model discovery failed"
	reasonNoModels   = "no servable models"
	reasonClientInit = "backend client setup failed"
)

// Registry is the edge's table of attached connectors (PLAN §104).
type Registry struct {
	cfg              config.Connectors
	router           *routing.Router
	maxResponseBytes int
	log              *slog.Logger

	active atomic.Pointer[func(*auth.Key) bool]

	mu     sync.Mutex
	atts   map[string]*attachment
	seq    uint64
	closed bool
}

type attachment struct {
	name    string
	key     auth.Key // the record it authenticated with, for re-checks
	keyID   string
	keyName string
	ns      string
	remote  string
	// instance is the connector's stable identity for this server, from its
	// attach request; "" from a connector that sends none. Session affinity
	// ranks by it, so a reattach keeps the connector's sessions.
	instance string
	// host is the connector's machine, from HostHeader: what top groups its
	// servers and GPUs under. "" from a connector that sends none.
	host string
	// slots is the requests forwarded to it at once: connectors.max_concurrency,
	// or less when the connector asked for less.
	slots    int
	since    time.Time
	conn     *trackedConn
	tr       *http.Transport
	counters *counters

	// Set once discovery finishes; read under Registry.mu.
	client *backend.Client
	models []Model

	// metrics is the connector's latest report of its server's load.
	metrics atomic.Pointer[backendmetrics.Reading]

	reason   atomic.Pointer[string] // why the attachment ended, if it did
	draining atomic.Bool            // no new requests routed to it
	ready    chan struct{}          // closed once conn is set
}

// affinity is the attachment's identity for session affinity. A connector
// can claim any instance, but only among its own key's attachments: no
// other key's can serve the same model name (routing.ErrModelOwned).
func (a *attachment) affinity() string { return a.instance }

// InstanceHeader carries a connector's stable identity for one local server
// on its attach request.
const InstanceHeader = "Mellomting-Instance"

// HostHeader carries a connector's machine, as InstanceHeader's format: a
// hash of its machine ID, the same for each of its servers. It is only
// shown, grouped by key, so a key claiming another's host merges with
// nothing but its own attachments.
const HostHeader = "Mellomting-Host"

// ConcurrencyHeader carries the requests a connector's server takes at
// once (attach.max_concurrency, or what the server reports). The edge
// admits no more than that or its own connectors.max_concurrency: a connector
// can lower its share, never raise it.
const ConcurrencyHeader = "Mellomting-Concurrency"

// RefusalHeader is RefusalSupported on a 101, which tells the connector
// that this edge marks its refusals. On a 503 it is RefusalReplaceable when the
// connector would get a slot by draining an attachment it has; a 503
// without it, also from a limit that ran before the attach, means wait.
const (
	RefusalHeader      = "Mellomting-Attach-Refusal"
	RefusalSupported   = "supported"
	RefusalReplaceable = "replaceable"
)

// connectorConcurrency is the slots an attachment gets from the header's
// value: the lower of a valid value and the edge's own limit.
func connectorConcurrency(header string, limit int) int {
	n, err := strconv.Atoi(header)
	if err != nil || n < 1 || n >= limit {
		return limit
	}
	return n
}

// ValidInstance accepts what connectors send: 32 lowercase hex characters.
func ValidInstance(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// counters is what the edge observed on one attachment's transport.
type counters struct {
	requests atomic.Int64 // requests forwarded to the connector
	failures atomic.Int64 // transport-level failures (no response)
	active   atomic.Int64 // requests whose response body is still open
}

// Model is one model an attachment registered.
type Model struct {
	Name          string `json:"name"`
	ContextLength int    `json:"context_length,omitempty"`
}

// Record is one attachment as `mellomting top` and the admin socket
// show it. It carries no key material.
type Record struct {
	Name           string  `json:"name"`
	KeyName        string  `json:"key_name"`
	Namespace      string  `json:"namespace"`
	Remote         string  `json:"remote"`
	AgeMillis      int64   `json:"age_ms"`
	State          string  `json:"state"` // "discovering", "serving" or "draining"
	Models         []Model `json:"models,omitempty"`
	Admitted       int     `json:"admitted"`
	Queued         int     `json:"queued"`
	MaxConcurrency int     `json:"max_concurrency"`
	Streams        int64   `json:"streams"`
	Requests       int64   `json:"requests"`
	Failures       int64   `json:"failures"`
	// Host is the connector's machine (HostHeader), "" when it sent none.
	Host string `json:"host,omitempty"`
	// Metrics is the connector's report of its server's load (PLAN §104),
	// nil until the edge has read one.
	Metrics *backendmetrics.Reading `json:"metrics,omitempty"`
}

// NewRegistry builds an empty registry. maxResponseBytes is the server's
// buffered-response bound, applied to connectors like any backend.
func NewRegistry(cfg config.Connectors, router *routing.Router, maxResponseBytes int, log *slog.Logger) *Registry {
	if log == nil {
		log = slog.Default()
	}
	return &Registry{
		cfg:              cfg,
		router:           router,
		maxResponseBytes: maxResponseBytes,
		log:              log,
		atts:             make(map[string]*attachment),
	}
}

// SetActive installs the live key check: it reports whether the key
// record an attachment authenticated with is still in force unchanged.
func (g *Registry) SetActive(f func(*auth.Key) bool) { g.active.Store(&f) }

// fullLocked names the limit that refuses an attachment for keyID, or
// returns "" when one more fits. replaceable reports that draining one of
// the key's attachments would make it fit. g.mu must be held.
//
// Draining attachments do not count against the caps, so a connector can
// replace its attachment (a model change) while the old one's streams
// finish. They are still bounded: draining and live together may reach
// twice each cap, so a connector that never closes drained connections
// cannot pile them up.
func (g *Registry) fullLocked(keyID string) (limit string, replaceable bool) {
	if g.closed {
		return "edge shutting down", false
	}
	live, all, keyLive, keyAll := 0, 0, 0, 0
	for _, a := range g.atts {
		draining := a.draining.Load()
		all++
		if !draining {
			live++
		}
		if a.keyID == keyID {
			keyAll++
			if !draining {
				keyLive++
			}
		}
	}
	replaceable = keyLive > 0 && all < 2*g.cfg.MaxAttachments && keyAll < 2*g.cfg.MaxAttachmentsPerKey
	switch {
	case live >= g.cfg.MaxAttachments || all >= 2*g.cfg.MaxAttachments:
		return "connectors.max_attachments", replaceable
	case keyLive >= g.cfg.MaxAttachmentsPerKey || keyAll >= 2*g.cfg.MaxAttachmentsPerKey:
		return "connectors.max_attachments_per_key", replaceable
	}
	return "", false
}

// Client returns an attached connector's backend client.
func (g *Registry) Client(name string) (*backend.Client, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	a, ok := g.atts[name]
	if !ok || a.client == nil {
		return nil, false
	}
	return a.client, true
}

// Load reports an attached connector's admission state.
func (g *Registry) Load(name string) routing.Load {
	if c, ok := g.Client(name); ok {
		return routing.Load{Inflight: c.Inflight(), Admitted: c.Admitted(), Capacity: c.Capacity()}
	}
	return routing.Load{}
}

// Snapshot lists the attachments, oldest first.
func (g *Registry) Snapshot() []Record {
	now := time.Now()
	g.mu.Lock()
	out := make([]Record, 0, len(g.atts))
	for _, a := range g.atts {
		r := Record{
			Name:           a.name,
			KeyName:        a.keyName,
			Namespace:      a.ns,
			Remote:         a.remote,
			AgeMillis:      now.Sub(a.since).Milliseconds(),
			State:          "discovering",
			Models:         slices.Clone(a.models),
			MaxConcurrency: a.slots,
			Streams:        a.counters.active.Load(),
			Requests:       a.counters.requests.Load(),
			Failures:       a.counters.failures.Load(),
			Host:           a.host,
			Metrics:        fresh(a.metrics.Load(), now),
		}
		if a.client != nil {
			r.State = "serving"
			r.Admitted, r.Queued = a.client.Admitted(), a.client.Queued()
		}
		if a.draining.Load() {
			r.State = "draining"
		}
		out = append(out, r)
	}
	g.mu.Unlock()
	slices.SortFunc(out, func(x, y Record) int { return int(y.AgeMillis - x.AgeMillis) })
	return out
}

// DrainAll releases requests queued for any attached connector (graceful
// shutdown, PLAN §74).
func (g *Registry) DrainAll() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, a := range g.atts {
		if a.client != nil {
			a.client.Drain()
		}
	}
}

// Close detaches every connector and refuses new ones.
func (g *Registry) Close() {
	g.mu.Lock()
	g.closed = true
	atts := make([]*attachment, 0, len(g.atts))
	for _, a := range g.atts {
		atts = append(atts, a)
	}
	g.mu.Unlock()
	for _, a := range atts {
		a.end(reasonShutdown)
	}
}

// Run re-checks attachments against the key store until ctx ends, so
// revoking, disabling or expiring a connector key detaches its connectors.
func (g *Registry) Run(ctx context.Context) {
	t := time.NewTicker(keyCheckInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			g.CheckKeys()
		}
	}
}

// CheckKeys detaches every connector whose key is no longer active. Run
// calls it periodically; the daemon also calls it right after a key
// store reload, so a revocation applies at once.
func (g *Registry) CheckKeys() {
	fp := g.active.Load()
	if fp == nil {
		return
	}
	active := *fp
	g.mu.Lock()
	var stale []*attachment
	for _, a := range g.atts {
		if !active(&a.key) {
			stale = append(stale, a)
		}
	}
	g.mu.Unlock()
	for _, a := range stale {
		a.end(reasonKey)
	}
}

// end records why the attachment ends (first reason wins) and closes its
// connection. A reservation not yet attached is ended as soon as its
// connection arrives.
func (a *attachment) end(reason string) {
	a.reason.CompareAndSwap(nil, &reason)
	go func() {
		<-a.ready
		if a.conn != nil { // nil for a cancelled reservation
			_ = a.conn.Close()
		}
	}()
}

// Reservation is an attachment slot claimed before the upgrade, so the
// edge answers 503 for a full cap instead of upgrading a connection it
// would then have to drop. Exactly one of Attach or Cancel follows.
type Reservation struct {
	g *Registry
	a *attachment
}

// Reserve claims an attachment slot for key, or names the limit that
// refuses it and whether draining one of the key's attachments would lift
// it. The caps are checked and the slot taken under one lock, so
// two connectors racing for the last slot cannot both be upgraded. hdr is
// the attach request's: InstanceHeader and HostHeader are kept only when
// ValidInstance, and ConcurrencyHeader only lowers the edge's limit.
func (g *Registry) Reserve(key *auth.Key, remote string, hdr http.Header) (res *Reservation, limit string, replaceable bool) {
	instance, host := hdr.Get(InstanceHeader), hdr.Get(HostHeader)
	if !ValidInstance(instance) {
		instance = ""
	}
	if !ValidInstance(host) {
		host = ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if limit, replaceable := g.fullLocked(key.ID); limit != "" {
		return nil, limit, replaceable // logged, rate-limited, by the caller
	}
	g.seq++
	a := &attachment{
		name:     fmt.Sprintf("%s%s-%d", backendPrefix, key.Name, g.seq),
		key:      *key,
		keyID:    key.ID,
		keyName:  key.Name,
		ns:       key.Connector,
		remote:   remote,
		instance: instance,
		host:     host,
		slots:    connectorConcurrency(hdr.Get(ConcurrencyHeader), g.cfg.MaxConcurrency),
		since:    time.Now(),
		counters: &counters{},
		ready:    make(chan struct{}),
	}
	g.atts[a.name] = a
	return &Reservation{g: g, a: a}, "", false
}

// Cancel releases a reservation whose upgrade did not happen.
func (r *Reservation) Cancel() {
	r.g.mu.Lock()
	delete(r.g.atts, r.a.name)
	r.g.mu.Unlock()
	close(r.a.ready) // releases an end that ran meanwhile
}

// Attach takes over the upgraded connection and serves it until it
// closes. br holds any bytes read past the handshake. It returns
// immediately; the attachment lives on its own goroutine.
func (r *Reservation) Attach(conn net.Conn, br *bufio.Reader) {
	g, a := r.g, r.a
	g.mu.Lock()
	a.conn = newTrackedConn(conn, br)
	g.mu.Unlock()
	close(a.ready)
	// The key was checked against the store snapshot this request was
	// authenticated under; a reload since then has already run its
	// CheckKeys, so check this attachment against the current one.
	g.CheckKeys()
	go g.serve(a)
}

func (g *Registry) serve(a *attachment) {
	defer g.detach(a)

	a.tr = newEdgeTransport(a.conn, func() {
		// Runs in the connection's read path, before any EOF: record
		// the reason (without closing; streams drain first) and leave
		// the routing change to its own goroutine.
		r := reasonGoAway
		a.reason.CompareAndSwap(nil, &r)
		go g.stopRouting(a)
	}, func() { g.stopRouting(a) })
	start := time.Now()
	// With a register list the server may advertise many more models
	// than it may register (an Ollama host lists everything it has
	// pulled): read up to the probe bound, filter, then apply max_models
	// to what is left (PLAN §104.4).
	readMax := g.cfg.MaxModels
	if len(a.key.Register) > 0 {
		readMax = probeMaxModels
	}
	models, err := discover(a.tr, readMax, a.conn.Done())
	if err == nil && len(a.key.Register) > 0 {
		models, err = g.filterRegister(a, models)
	}
	if err != nil {
		g.log.Warn("connector model discovery failed", "connector", a.name, "key", a.keyName, "remote", a.remote,
			"error", err, "max_models", g.cfg.MaxModels)
		// The errors are the edge's own (a status, a list over the
		// bound, a timeout), about the connector's own server.
		sendRefusal(a.tr, a.conn.Done(), &refusal{Reason: reasonDiscovery + ": " + err.Error()})
		a.end(reasonDiscovery)
		return
	}

	cfg := config.ConnectorBackend(g.cfg)
	cfg.MaxConcurrency = a.slots
	client, err := backend.New(backend.Options{
		Name:             a.name,
		Cfg:              cfg,
		Network:          backend.Policy{Mode: "loopback-only"},
		MaxResponseBytes: g.maxResponseBytes,
		Log:              g.log,
		Transport:        &countingTransport{rt: a.tr, c: a.counters},
		Untrusted:        true,
	})
	if err != nil {
		g.log.Error("connector client setup failed", "connector", a.name, "error", err)
		a.end(reasonClientInit)
		return
	}

	// The client is published before any route names this attachment:
	// the proxy resolves a selected backend through Client, and a route
	// without one would fail the request.
	g.mu.Lock()
	a.client = client
	g.mu.Unlock()

	var registered []Model
	ref := &refusal{Reason: reasonNoModels}
	for _, m := range models {
		public := m.public
		if public == "" {
			var err error
			public, err = config.ConnectorRegisteredName(a.ns, m.ID, "")
			if err != nil {
				g.log.Warn("connector model ignored", "connector", a.name, "model", m.ID, "error", err)
				ref.addModel(m.ID, err.Error())
				continue
			}
		}
		if err := g.router.AddDynamic(public, a.name, m.Model, a.keyID, a.affinity()); err != nil {
			g.log.Warn("connector model ignored", "connector", a.name, "model", public, "error", err)
			ref.addModel(public, routeRefusal(err))
			continue
		}
		registered = append(registered, Model{Name: public, ContextLength: m.ContextLength})
	}
	if a.draining.Load() {
		// GOAWAY arrived during discovery: stopRouting ran before the
		// routes, and perhaps the client, existed. It sets draining
		// first, so one of the two removes and drains them.
		g.router.RemoveDynamic(a.name)
		client.Drain()
	}
	g.mu.Lock()
	a.models = registered
	g.mu.Unlock()
	if len(registered) == 0 {
		g.log.Warn("connector attached with no servable models; closing", "connector", a.name, "key", a.keyName)
		if len(ref.Models) == 0 && len(a.key.Register) > 0 {
			ref.Reason += ": the server advertises none of the key's register list"
		}
		sendRefusal(a.tr, a.conn.Done(), ref)
		a.end(reasonNoModels)
		return
	}
	g.log.Info("connector attached",
		"connector", a.name, "key", a.keyName, "namespace", a.ns, "remote", a.remote,
		"models", modelSummary(registered), "max_concurrency", a.slots,
		"discovery_ms", time.Since(start).Milliseconds())

	<-a.conn.Done()
}

// stopRouting takes a draining attachment out of routing while its
// in-flight streams finish: the connector sent GOAWAY (a graceful detach) or
// the connection died, and the transport cannot open new streams on it.
func (g *Registry) stopRouting(a *attachment) {
	if a.draining.Swap(true) {
		return
	}
	g.router.RemoveDynamic(a.name)
	go g.releaseQueued(a)
	g.log.Info("connector draining; no new requests routed to it", "connector", a.name, "key", a.keyName,
		"open_streams", a.counters.active.Load())
}

// replaceGrace is how long a draining attachment's queued requests wait
// for a replacement: at an attachment cap the connector attaches it only
// after this one's GOAWAY.
const replaceGrace = 5 * time.Second

// releaseQueued lets go of the requests queued for a draining attachment,
// which could only fail once admitted, when they have somewhere to go.
func (g *Registry) releaseQueued(a *attachment) {
	g.mu.Lock()
	client, models := a.client, a.models
	g.mu.Unlock()
	if client == nil {
		return
	}
	elsewhere := func() bool {
		return !slices.ContainsFunc(models, func(m Model) bool { return !g.router.Has(m.Name) })
	}
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for grace := time.After(replaceGrace); !elsewhere(); {
		select {
		case <-tick.C:
			continue
		case <-a.conn.Done(): // detach drains it
			return
		case <-grace:
		}
		break
	}
	client.Drain()
}

func (g *Registry) detach(a *attachment) {
	a.end(reasonConnLost) // no-op for the reason if one was already set
	g.router.RemoveDynamic(a.name)
	g.mu.Lock()
	delete(g.atts, a.name)
	client := a.client
	g.mu.Unlock()
	if client != nil {
		client.Drain()
	}
	if a.tr != nil {
		a.tr.CloseIdleConnections()
	}
	g.log.Info("connector detached",
		"connector", a.name, "key", a.keyName, "remote", a.remote, "reason", *a.reason.Load(),
		"attached_for", time.Since(a.since).Round(time.Second).String(),
		"requests", a.counters.requests.Load(), "failures", a.counters.failures.Load(),
		"open_streams", a.counters.active.Load())
}

func modelSummary(ms []Model) string {
	parts := make([]string, len(ms))
	for i, m := range ms {
		parts[i] = m.Name
		if m.ContextLength > 0 {
			parts[i] += fmt.Sprintf("(ctx %d)", m.ContextLength)
		}
	}
	return strings.Join(parts, ",")
}

// countingTransport counts the requests the edge sends a connector, the
// ones that got no response, and the responses whose bodies are still
// open (live streams).
type countingTransport struct {
	rt http.RoundTripper
	c  *counters
}

func (t *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.c.requests.Add(1)
	resp, err := t.rt.RoundTrip(req)
	if err != nil {
		t.c.failures.Add(1)
		if errors.Is(err, errConnectorGone) {
			// The connection ended, or refused new streams with GOAWAY,
			// before this request was written.
			return nil, backend.ErrGone
		}
		return nil, err
	}
	sanitizeHeaders(resp.Header)
	t.c.active.Add(1)
	resp.Body = &countedBody{ReadCloser: resp.Body, c: t.c}
	return resp, nil
}

// maxConnectorRetryAfter caps the backoff a connector can ask clients for.
const maxConnectorRetryAfter = 60

// sanitizeHeaders bounds the response headers the proxy relays from a
// connector, whose operator is not the edge's (PLAN §104.6): only the
// content types an inference API answers with, and a short numeric
// Retry-After.
func sanitizeHeaders(h http.Header) {
	if ct := h.Get("Content-Type"); ct != "" {
		mt, _, _ := strings.Cut(ct, ";")
		switch strings.ToLower(strings.TrimSpace(mt)) {
		case "application/json", "text/event-stream":
		default:
			h.Set("Content-Type", "application/octet-stream")
		}
	}
	if ra := h.Get("Retry-After"); ra != "" {
		n, err := strconv.Atoi(strings.TrimSpace(ra))
		switch {
		case err != nil || n < 0:
			h.Del("Retry-After")
		case n > maxConnectorRetryAfter:
			h.Set("Retry-After", strconv.Itoa(maxConnectorRetryAfter))
		}
	}
}

type countedBody struct {
	io.ReadCloser
	c    *counters
	once sync.Once
}

func (b *countedBody) Close() error {
	b.once.Do(func() { b.c.active.Add(-1) })
	return b.ReadCloser.Close()
}

// maxStreamReceiveBuffer bounds what the edge buffers for one stream
// whose client stopped reading. The transport's default (4 MiB) let 128
// stalled clients grow the edge by about 900 MB and delay healthy
// streams; 256 KiB holds a slow client to a few hundred SSE events while
// flow control pushes back on the connector for that stream alone. The
// connection window stays at its default (1 GiB), above max_concurrency
// times this, so stalled streams cannot block the others.
const maxStreamReceiveBuffer = 256 << 10

// newEdgeTransport speaks prior-knowledge HTTP/2 over the connector's
// connection, with keepalive pings so a vanished connector is detected.
// goAway is called (synchronously, from the read path; it must not
// block) when the connector starts a graceful detach, gone once the
// connection can take no new requests for any reason.
func newEdgeTransport(c *trackedConn, goAway, gone func()) *http.Transport {
	t := &http.Transport{
		DialContext:            dialOnce(&goAwayConn{trackedConn: c, onGoAway: goAway}, gone),
		DisableCompression:     true,
		MaxResponseHeaderBytes: 64 << 10,
		// The connection is the connector; it must never be reaped as idle.
		IdleConnTimeout: 0,
		HTTP2: &http.HTTP2Config{
			SendPingTimeout:           pingInterval,
			PingTimeout:               pingTimeout,
			MaxReceiveBufferPerStream: maxStreamReceiveBuffer,
			// The protocol's minimum: no edge request needs a larger frame,
			// and the default (1 MiB) let a GOAWAY carry a megabyte of
			// debug data into the transport's error.
			MaxReadFrameSize: 16 << 10,
			// Keepalive pings only start once the connection reads
			// nothing, so a connector that keeps sending frames while it
			// stops reading would otherwise block every write, and the
			// requests queued behind it, for as long as it likes.
			WriteByteTimeout: pingInterval + pingTimeout,
		},
	}
	t.Protocols = new(http.Protocols)
	t.Protocols.SetUnencryptedHTTP2(true)
	return t
}

// advertised is one model a connector's server lists, with the public name
// a register entry assigns it ("" without a register list).
type advertised struct {
	discovery.Model
	public string
}

// filterRegister keeps the advertised models the attachment's key lists,
// in register order, each with its public name (PLAN §104.4). Unlisted
// models are dropped with one log line; a listed id the server does not
// advertise is logged and skipped. More matches than connectors.max_models
// fail discovery, as an over-long list does without a register list.
func (g *Registry) filterRegister(a *attachment, models []advertised) ([]advertised, error) {
	byID := make(map[string]advertised, len(models))
	for _, m := range models {
		byID[m.ID] = m
	}
	var kept []advertised
	var missing []string
	for _, r := range a.key.Register {
		m, ok := byID[r.ID]
		if !ok {
			missing = append(missing, r.ID)
			continue
		}
		public, err := config.ConnectorRegisteredName(a.ns, r.ID, r.As)
		if err != nil {
			g.log.Warn("connector model ignored", "connector", a.name, "model", r.ID, "error", err)
			continue
		}
		m.public = public
		kept = append(kept, m)
	}
	if len(missing) > 0 {
		g.log.Warn("connector server does not advertise listed models", "connector", a.name, "key", a.keyName, "models", missing)
	}
	if n := len(models) - len(kept); n > 0 {
		g.log.Info("connector models not in the key's register list ignored", "connector", a.name, "key", a.keyName, "count", n)
	}
	if len(kept) > g.cfg.MaxModels {
		return nil, fmt.Errorf("%d registered models exceed connectors.max_models", len(kept))
	}
	return kept, nil
}

// transportError describes a failed round trip to a connector in the edge's
// own words. The transport's errors can quote what the connector sent: a
// GOAWAY's debug data, a malformed header's value. They are logged and
// echoed back in the refusal, so only a fixed description and, for a
// GOAWAY, its error code are kept.
func transportError(op string, err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%s: timed out", op)
	case errors.Is(err, context.Canceled), errors.Is(err, errConnectorGone):
		return fmt.Errorf("%s: connection closed", op)
	}
	msg := err.Error()
	if !strings.Contains(msg, "GOAWAY") {
		return fmt.Errorf("%s: request failed", op)
	}
	// net/http formats "... ErrCode=PROTOCOL_ERROR, debug=..." with the
	// code before the connector's debug data; anything else is not a code.
	code := "unknown"
	if _, rest, ok := strings.Cut(msg, "ErrCode="); ok {
		c, _, _ := strings.Cut(rest, ",")
		if len(c) <= 32 && strings.Trim(c, "ABCDEFGHIJKLMNOPQRSTUVWXYZ_") == "" && c != "" {
			code = c
		}
	}
	return fmt.Errorf("%s: connector sent GOAWAY (%s)", op, code)
}

// discover asks the connector which models its server advertises.
// It gives up when the connection closes, or after discoveryTimeout.
func discover(rt http.RoundTripper, maxModels int, closed <-chan struct{}) ([]advertised, error) {
	ctx, cancel := context.WithTimeout(context.Background(), discoveryTimeout)
	defer cancel()
	go func() {
		select {
		case <-closed:
			cancel()
		case <-ctx.Done():
		}
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://connector.invalid/v1/models", nil)
	if err != nil {
		return nil, err
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		return nil, transportError("GET /v1/models", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET /v1/models: status %d", resp.StatusCode)
	}
	models, err := readModelList(resp.Body, maxModels)
	if err != nil {
		return nil, err
	}
	if len(models) == 0 {
		return nil, errors.New("GET /v1/models: no models")
	}
	out := make([]advertised, len(models))
	for i, m := range models {
		out[i] = advertised{Model: m}
	}
	return out, nil
}
