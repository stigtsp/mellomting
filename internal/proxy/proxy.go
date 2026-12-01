// Package proxy implements the authenticated inference pipeline
// (PLAN §10, §12, §13, §19, §21, §24, §31, §43): shallow-parsed request
// bodies, model rewriting, bounded buffering, backend admission, SSE
// streaming with idleness bounds, Responses API affinity, and sanitized
// client-facing errors.
//
// Nothing the client sent is trusted beyond the allow-listed fields
// (PLAN §12); nothing the backend returns is forwarded verbatim into an
// error (PLAN §43); prompts and responses are never logged (PLAN §24,
// §43).
package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"mellomting/internal/accounting"
	"mellomting/internal/apierr"
	"mellomting/internal/auth"
	"mellomting/internal/backend"
	"mellomting/internal/config"
	"mellomting/internal/inflight"
	"mellomting/internal/routing"
	"mellomting/internal/stats"
)

// Req is one authenticated request as seen by the proxy.
type Req struct {
	W         http.ResponseWriter
	R         *http.Request
	Key       *auth.Key
	RequestID string
	Remote    string
	// ResponseID is set for /v1/responses/{id} operations.
	ResponseID string
}

// operation describes one allow-listed backend operation (PLAN §11.1).
// routeKind says where an operation's target comes from. The two are
// exhaustive and mutually exclusive, so one field states what two
// complementary booleans used to.
type routeKind int

const (
	// routeByModel resolves the backend from the body's "model" field.
	routeByModel routeKind = iota
	// routeByResponseID resolves it from the response ID in the path,
	// through the affinity table (retrieve/cancel).
	routeByResponseID
)

type operation struct {
	path     string // backend path
	method   string
	route    routeKind
	capture  bool // record created response IDs (responses create)
	endpoint string
	// modelType is the one model type this operation serves. The
	// agreement check is an allow-list, not a pair of exclusions: a
	// type added later is refused on every operation until one names
	// it, which fails closed (SYSTEMONE_PLAN §D2).
	modelType string
	// capField and altCapField name the generative output-limit request
	// fields (PLAN §36). An operation is generative exactly when
	// capField is set, so that is the single spelling of the predicate:
	// a separate flag could contradict it.
	capField    string
	altCapField string
}

// generative reports whether the operation streams output tokens and so
// carries an output cap (PLAN §36).
func (o operation) generative() bool { return o.capField != "" }

// consumesUsage reports whether the usage block in a response counts
// tokens this request consumed. Retrieval and cancellation return an
// existing response's cumulative usage, which was logged and accounted
// when it was generated, so for them no usage is extracted at all: the
// request log, the usage record, and quota replay then agree.
func (o operation) consumesUsage() bool { return o.route == routeByModel }

// serves reports whether a model of type mt may be served here. An
// attached model has no type (""): its server's model list does not say
// whether it generates, embeds or decides, so it reaches every operation
// and the server refuses the ones it does not serve (SYSTEMONE_PLAN §D13).
func (o operation) serves(mt string) bool {
	if mt == "" {
		return true
	}
	return mt == o.modelType
}

// typeMismatch is the 400 a model of the wrong type gets on this
// operation: the message names the type the operation serves.
func (o operation) typeMismatch() *apiError {
	switch o.modelType {
	case "embedding":
		return &errNotEmbed
	case "decision":
		return &errNotDecide
	default:
		return &errNotGenerate
	}
}

var (
	opChat       = operation{path: "/v1/chat/completions", method: "POST", route: routeByModel, endpoint: "chat.completions", modelType: "generation", capField: "max_completion_tokens", altCapField: "max_tokens"}
	opLegacy     = operation{path: "/v1/completions", method: "POST", route: routeByModel, endpoint: "completions", modelType: "generation", capField: "max_tokens"}
	opEmbed      = operation{path: "/v1/embeddings", method: "POST", route: routeByModel, endpoint: "embeddings", modelType: "embedding"}
	opResp       = operation{path: "/v1/responses", method: "POST", route: routeByModel, capture: true, endpoint: "responses", modelType: "generation", capField: "max_output_tokens"}
	opRespGet    = operation{path: "/v1/responses", method: "GET", route: routeByResponseID, endpoint: "responses", modelType: "generation"}
	opRespCancel = operation{path: "/v1/responses", method: "POST", route: routeByResponseID, endpoint: "responses", modelType: "generation"}
	// opDecide serves decision models (SYSTEMONE_PLAN §D1). It has no
	// capField, so it is non-generative: no output cap, no stream-usage
	// injection, and "stream": true is refused before anything is
	// forwarded.
	opDecide = operation{path: "/v1/systemone", method: "POST", route: routeByModel, endpoint: "systemone", modelType: "decision"}
)

// Proxy wires configuration, routing, and backend clients together.
type Proxy struct {
	router     *routing.Router
	clients    map[string]*backend.Client
	cfg        *config.Config
	log        *slog.Logger
	affinity   *affinity
	budget     *budget
	quota      *accounting.Quota  // token windows (PLAN §39); nil = disabled
	acc        *accounting.Writer // JSONL writer (PLAN §42); nil = disabled
	usageOptIn bool               // stream_options.include_usage injection is not disabled (§38)
	inflight   *inflight.Registry // live-request view for `mellomting top`; nil = untracked
	stats      *stats.Store       // throughput history for `mellomting top`; nil = unrecorded
	draining   atomic.Bool
	// agents resolves attached-agent backends (PLAN §104); nil when
	// agents are disabled.
	agents AgentClients
}

// AgentClients resolves the backend clients of attached agents, which
// come and go after startup (PLAN §104). It is an interface, with one
// implementation (agent.Registry), only to keep proxy from importing the
// agent package, which builds on proxy's neighbours.
type AgentClients interface {
	Client(name string) (*backend.Client, bool)
	DrainAll()
}

// SetAgents installs the attached-agent client lookup. It is called once
// at startup, before the proxy serves.
func (p *Proxy) SetAgents(a AgentClients) { p.agents = a }

// SetStats records finished requests into st for `mellomting top`. It
// is called once at startup; nil records nothing.
func (p *Proxy) SetStats(st *stats.Store) { p.stats = st }

// client returns the configured or attached backend client by name.
func (p *Proxy) client(name string) (*backend.Client, bool) {
	if c, ok := p.clients[name]; ok {
		return c, true
	}
	if p.agents != nil {
		return p.agents.Client(name)
	}
	return nil, false
}

// New builds a Proxy. clients is the backend-name -> client table built
// from the same configuration. quota and acc enable token-usage quota and
// JSONL accounting respectively; passing nil for both disables accounting.
func New(cfg *config.Config, router *routing.Router, clients map[string]*backend.Client, log *slog.Logger, quota *accounting.Quota, acc *accounting.Writer, live *inflight.Registry) (*Proxy, error) {
	if log == nil {
		log = slog.Default()
	}
	if cfg == nil || router == nil || (len(clients) == 0 && !cfg.Agents.Enabled) {
		return nil, fmt.Errorf("proxy: configuration, router, and clients are required")
	}
	total := int64(cfg.Server.MaxBufferedRequestBytes) * int64(cfg.Server.MaxInflightRequests)
	if total <= 0 {
		total = 1 << 20
	}
	return &Proxy{
		router:     router,
		clients:    clients,
		cfg:        cfg,
		log:        log,
		affinity:   newAffinity(cfg.Responses.AffinityTTL.Duration(), cfg.Responses.MaxAffinityEntries),
		budget:     newBudget(total),
		quota:      quota,
		acc:        acc,
		usageOptIn: cfg.Accounting.EnsureStreamUsage == nil || *cfg.Accounting.EnsureStreamUsage,
		inflight:   live,
	}, nil
}

// ensureStreamUsage decides whether a stream asks the backend for a
// usage object (PLAN §38): whenever something will consume it — the
// JSONL, or this key's token budget, without which the stream would
// settle the whole output cap against the budget. It is decided per
// request from the live key record: a budget can arrive with a SIGHUP
// reload long after startup (PLAN §30, §39).
func (p *Proxy) ensureStreamUsage(k *auth.Key) bool {
	return p.usageOptIn && (p.cfg.Accounting.Enabled ||
		k.Limits.TokensPerHour > 0 || k.Limits.TokensPerDay > 0)
}

// BeginDraining makes the proxy reject new inferences during graceful
// shutdown (PLAN §74 step 2), and releases the requests already waiting
// for backend admission. The flag alone only stops new arrivals; a
// request parked on queue_timeout would still outlast the grace period
// and be severed unaccounted.
func (p *Proxy) BeginDraining() {
	p.draining.Store(true)
	for _, c := range p.clients {
		c.Drain()
	}
	if p.agents != nil {
		p.agents.DrainAll()
	}
}

// Draining reports whether new inferences are rejected.
func (p *Proxy) Draining() bool { return p.draining.Load() }

// ChatCompletions implements POST /v1/chat/completions (PLAN §11.1).
func (p *Proxy) ChatCompletions(q *Req) { p.dispatch(q, opChat) }

// Completions implements POST /v1/completions (PLAN §11.1).
func (p *Proxy) Completions(q *Req) { p.dispatch(q, opLegacy) }

// Embeddings implements POST /v1/embeddings (PLAN §11.1).
func (p *Proxy) Embeddings(q *Req) { p.dispatch(q, opEmbed) }

// Decide implements POST /v1/systemone (PLAN §11.1, SYSTEMONE_PLAN
// §D1): a decision model called under the same authentication, limits,
// accounting and live view as every other inference call.
func (p *Proxy) Decide(q *Req) { p.dispatch(q, opDecide) }

// ResponsesCreate implements POST /v1/responses (PLAN §11.1, §21).
func (p *Proxy) ResponsesCreate(q *Req) { p.dispatch(q, opResp) }

// ResponsesRetrieve implements GET /v1/responses/{id} (PLAN §11.1, §21).
func (p *Proxy) ResponsesRetrieve(q *Req, id string) { q.ResponseID = id; p.dispatch(q, opRespGet) }

// ResponsesCancel implements POST /v1/responses/{id}/cancel (PLAN §11.1, §21).
func (p *Proxy) ResponsesCancel(q *Req, id string) { q.ResponseID = id; p.dispatch(q, opRespCancel) }

// result is the structured outcome logged per request (PLAN §43).
type result struct {
	status   int
	class    string // sanitized error class; "ok" on success
	model    string
	backend  string
	bytesIn  int
	bytesOut int
	retries  int
	// attempts counts the attempts that reached a backend's client, and
	// fallbacks those of them made on a different backend than the one
	// before. retries counts only same-backend repeats, as the access
	// log and accounting always have.
	attempts, fallbacks int
	// queued is the time spent waiting for backend admission, summed
	// over attempts. Without it a slow request reads the same whether
	// the server was saturated or the model was slow to answer.
	queued time.Duration

	// Accounting inputs. Carrying them here rather than in loop locals
	// is what lets the deferred call be the only accounting call site,
	// so every one of dispatch's exit paths settles exactly once by
	// construction instead of by remembering to.
	usage       accounting.Usage
	usageStatus accounting.UsageStatus
	reservation int64
	// untrusted is set when the backend that answered is an attached
	// agent. Recorded at forwarding time: by accounting time the agent
	// may already be gone.
	untrusted bool
	// quotaCeiling is agents.max_quota_tokens, for an untrusted one.
	quotaCeiling int64
	// modelKnown is whether a route knew the model when the request was
	// routed. Decided then: an agent detaching mid-stream must not cost
	// its model's name in the record.
	modelKnown bool
}

// dispatch runs the full pipeline for one allow-listed operation.
func (p *Proxy) dispatch(q *Req, o operation) {
	// Only a backend's success sets the usage status; every other exit
	// had none due.
	out := result{status: 500, class: "internal_error", bytesIn: -1, usageStatus: accounting.UsageNone}
	start := time.Now()
	// The live view of this request, for `mellomting top`. Every exit
	// path runs the deferred End, so the registry holds exactly the
	// requests still in the daemon.
	live := p.inflight.Begin(q.RequestID, q.Key.ID, q.Key.Name, q.Remote, userAgent(q.R), o.method+" "+o.path)
	defer live.End()
	defer func() {
		if out.status == 0 {
			out.status = 500
			out.class = "internal_error"
		}
		p.log.Info("request",
			"request_id", q.RequestID,
			"key_id", q.Key.ID,
			"key_name", q.Key.Name,
			"remote", q.Remote,
			"user_agent", userAgent(q.R),
			"endpoint", o.method+" "+o.path,
			"public_model", logModel(out.model),
			"backend", out.backend,
			"status", out.status,
			"duration_ms", time.Since(start).Milliseconds(),
			"bytes_in", out.bytesIn,
			"bytes_out", out.bytesOut,
			"tokens_in", out.usage.Input,
			"tokens_out", out.usage.Output,
			"tokens_total", out.usage.Total,
			"usage_status", string(out.usageStatus),
			"retry_count", out.retries,
			"queue_ms", out.queued.Milliseconds(),
			"error_class", out.class,
		)
		// Every request is accounted exactly once, here (PLAN §41).
		// Rejections (draining 503, 415/400/404 validation, 429 quota,
		// the upstream-error return) produce a zero-usage record so
		// rejection patterns stay queryable in usage.jsonl (FIX-26);
		// their non-2xx status means account settles nothing, so a
		// reject never touches quota.
		p.account(q, o, start, out)
		p.record(q, out, time.Since(start), live)
	}()

	fail := func(e apiError) {
		out.status, out.class = e.status, e.class
		// Every proxy 429 carries Retry-After (T-Q12). A caller that
		// already set one — the terminal path forwarding the upstream's
		// value — keeps it; otherwise the conservative default applies.
		if e.status == http.StatusTooManyRequests && q.W.Header().Get("Retry-After") == "" {
			q.W.Header().Set("Retry-After", apierr.DefaultRetryAfter)
		}
		apierr.Write(q.W, e.status, e.typ, e.code, e.msg)
	}

	// 1. Draining admission (PLAN §74.2).
	if p.Draining() {
		fail(errDraining)
		return
	}

	// 2. Request body (bounded; PLAN §12.1). Authentication already
	// happened before body acquisition (PLAN §10). The byte budget must
	// stay reserved for as long as the body is in memory, so the release
	// is deferred here rather than inside readBody.
	var stream bool
	var publicModel string
	body, release, bodyErr := p.readBody(q, o)
	defer release()
	if bodyErr != nil {
		fail(*bodyErr)
		return
	}
	if o.method == "POST" {
		out.bytesIn = len(body)
		live.Read(len(body))
	}
	// The body is in: what follows is routing and admission, not
	// waiting on the client.
	live.Phase(inflight.PhaseRouting)

	// 3. Resolve where the request goes and under which policy
	// (PLAN §12, §13, §31), then 3.5 apply the output cap, stream-usage
	// injection, and quota admission (PLAN §36, §38, §39).
	t, targetErr := p.resolveTarget(q, o, body)
	if targetErr != nil {
		out.model = t.model
		out.modelKnown = p.router.Has(out.model)
		fail(*targetErr)
		return
	}
	publicModel, stream = t.model, t.stream
	fixedBackend, outPath := t.backend, t.path
	out.model = publicModel
	out.modelKnown = p.router.Has(out.model)

	ob, prepErr := p.prepare(q, o, t)
	if prepErr != nil {
		fail(*prepErr)
		return
	}
	reservation, injectedUsage := ob.reservation, ob.injectedUsage

	// 4. Forward under the bounded pre-stream retry/fallback budget
	// (PLAN §22, §23, §93). The request may make at most retry.max_attempts
	// attempts in total across all backends (a global bound: no
	// multiplicative amplification). A fallback to an untried eligible
	// backend is immediate; repeating a backend that already failed
	// waits the jittered exponential backoff. Nothing is retried once
	// any byte has reached the client (PLAN §24).
	maxAttempts := max(p.cfg.Retry.MaxAttempts, 1)
	uctx, ucancel := context.WithCancel(q.R.Context())
	defer ucancel()

	headers := passthroughHeaders(q.R)
	if ob.fields != nil || len(ob.body) > 0 {
		headers["Content-Type"] = []string{"application/json"}
	}

	tried := make([]string, 0, maxAttempts)

	var lastErr error
	var lastFailed string
	var lastRetryAfter string // upstream Retry-After on the final result (T-Q12)
	// markClientCanceled flags the request outcome as the client going
	// away before any response byte was sent (PLAN §43). No response is
	// possible, so the log uses 499 (client closed request) rather than
	// implying a server-side failure.
	markClientCanceled := func() {
		out.status = 499
		out.class = "client_canceled"
		out.bytesOut = 0
	}
	// Picks of an attached backend that detached after selection. Nothing
	// reached it, so they cost no attempt; each one is excluded from
	// further selection, and the count is bounded regardless.
	var prevAttempt string
	countAttempt := func(name string) {
		if out.attempts > 0 && name != prevAttempt {
			out.fallbacks++
		}
		out.attempts++
		prevAttempt = name
	}
	gone := 0
	skipGone := func(name string) bool {
		if gone++; gone > maxGonePicks {
			return false
		}
		tried = append(tried, name)
		if lastFailed == name {
			// The in-place repeat below must not pick it again.
			lastFailed = ""
		}
		return true
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if q.R.Context().Err() != nil {
			markClientCanceled()
			return
		}

		// Selection (PLAN §19, §22): prefer an untried eligible
		// backend; when every candidate is unavailable (cooldown or
		// excluded) a retryable last failure may be repeated in place.
		backendName := fixedBackend
		if backendName == "" {
			t, serr := p.router.Select(publicModel, tried)
			if serr != nil {
				if lastErr != nil && classifyBackendError(lastErr).retryable && lastFailed != "" {
					backendName = lastFailed
				} else if attempt == 0 {
					fail(errNoBackend)
					return
				} else {
					break // budget exhausted below
				}
			} else {
				backendName = t.Backend
			}
		}
		// The single encode of the outbound body, once per attempt: the
		// upstream model differs across replicas, so it cannot be hoisted
		// out of the loop. A response-ID route has no decoded body and is
		// relayed byte-for-byte.
		client, haveClient := p.client(backendName)
		up, haveUpstream := "", true
		if ob.fields != nil {
			up, haveUpstream = p.router.UpstreamForModel(publicModel, backendName)
		}
		if !haveClient || !haveUpstream {
			// Configured backends never go away, so a miss on one is a
			// routing invariant failure. An attached one detaches at any
			// time (PLAN §104).
			if _, static := p.clients[backendName]; static || p.agents == nil {
				fail(errInternal)
				return
			}
			if fixedBackend != "" {
				// The stored response lived on that attachment.
				fail(goneResponse(o))
				return
			}
			if !skipGone(backendName) {
				fail(errNoBackend)
				return
			}
			attempt--
			continue
		}

		bd := ob.body
		if ob.fields != nil {
			var rerr error
			if bd, rerr = encodeOutbound(ob.fields, up); rerr != nil {
				// A missing upstream model is a routing invariant
				// failure, not a malformed client body: report it as
				// internal so the class an operator greps for is not
				// bad_request.
				if errors.Is(rerr, errNoUpstreamModel) {
					fail(errInternal)
				} else {
					fail(errNotNormal)
				}
				return
			}
		}

		// Same-backend repeat: exponential backoff with optional full
		// jitter (PLAN §23). Fallback to a different backend waits on
		// nothing.
		if attempt > 0 && backendName == lastFailed {
			out.retries++
			if !p.sleepBackoff(q.R.Context(), attempt) {
				markClientCanceled()
				return
			}
		}

		out.backend = backendName
		out.untrusted = client.Untrusted()
		out.quotaCeiling = p.cfg.Agents.MaxQuotaTokens

		live.Target(publicModel, p.serverName(backendName))
		live.Phase(inflight.PhaseQueued)
		attemptStart := time.Now()
		var admittedAt time.Time
		res, err := client.Forward(uctx, backend.Request{
			Method:  o.method,
			Path:    outPath,
			Body:    bd,
			Headers: headers,
			Stream:  stream,
			// The slot is held: what follows is the model thinking,
			// not this daemon queueing.
			Admitted: func() {
				admittedAt = time.Now()
				live.Phase(inflight.PhaseWaiting)
			},
		})
		// An attempt that was never admitted spent all of it queued.
		queued := time.Since(attemptStart)
		if !admittedAt.IsZero() {
			queued = admittedAt.Sub(attemptStart)
		}
		out.queued += queued
		if err != nil {
			if errors.Is(err, context.Canceled) && q.R.Context().Err() != nil {
				// The client went away; no response is sent or possible.
				markClientCanceled()
				return
			}
			if client.Untrusted() && (errors.Is(err, backend.ErrGone) ||
				errors.Is(err, backend.ErrDraining) && !p.draining.Load()) {
				// The attachment detached, or began draining, before
				// this request was sent: try another replica. Only the
				// daemon's own shutdown reports draining.
				if fixedBackend != "" {
					fail(goneResponse(o))
					return
				}
				if !skipGone(backendName) {
					fail(errNoBackend)
					return
				}
				attempt--
				continue
			}
			countAttempt(backendName)
			lastErr = err
			lastFailed = backendName
			p.logBackendFailure(q.RequestID, backendName, err, queued, time.Since(attemptStart))
			// Remember the upstream Retry-After only when this attempt
			// is the rate limit it belongs to, and forget any earlier
			// one (T-Q12). It is consumed against the FINAL error's
			// class, so a value carried forward from an earlier
			// attempt would let one backend's 503 set the Retry-After
			// on a different backend's terminal 429 — an hour of
			// client backoff on the strength of an unrelated reply.
			lastRetryAfter = ""
			if res != nil {
				if up, ok := errors.AsType[*backend.Upstream](err); ok &&
					up.Status == http.StatusTooManyRequests {
					lastRetryAfter = res.Header.Get("Retry-After")
				}
			}
			if f := classifyBackendError(err); f.retryable {
				// Connection-level failures poison the passive-health
				// state for subsequent requests (PLAN §70).
				if f.poisonsHealth {
					p.router.RecordFailure(backendName)
				}
				tried = append(tried, backendName)
				continue
			}
			break
		}
		// A response was received: the backend is up again.
		p.router.RecordSuccess(backendName)
		countAttempt(backendName)
		// No attempt follows a response, so the request body is garbage
		// from here on. Holding its reservation for the rest of a stream
		// let a few long generations keep every other request out of the
		// byte budget.
		release()

		// 5/6. Success (PLAN §18: only allow-listed headers pass through).
		// Branch on whether a LIVE stream body exists, not on the
		// client's stream flag: a stream request answered with a 2xx
		// other than 200 is buffered (res.Body is nil) and is relayed
		// as a normal response instead of being read as a stream (X4:
		// reading a nil body from a spawned goroutine killed the
		// process).
		if res.Body != nil {
			live.Phase(inflight.PhaseStreaming)
			var usage accounting.Usage
			status, bytesOut, cls := p.pump(q, res, o, ucancel, backendName, publicModel, &usage, injectedUsage, live)
			out.status, out.bytesOut, out.class = status, bytesOut, cls

			out.usage, out.usageStatus = usage, accounting.StatusOf(usage)
			out.reservation = reservation
			return
		}
		res.Close()
		live.Phase(inflight.PhaseSending)
		live.Wrote(len(res.BodyBytes))
		out.status = res.Status
		out.class = "ok"
		out.bytesOut = len(res.BodyBytes)

		if o.consumesUsage() {
			usage := accounting.ParseUsage(res.BodyBytes, o.endpoint)
			out.usage, out.usageStatus = usage, accounting.StatusOf(usage)
			out.reservation = reservation
		}
		ct := "application/json"
		if v := res.Header.Get("Content-Type"); v != "" {
			ct = v
		}
		q.W.Header().Set("Content-Type", ct)
		q.W.WriteHeader(res.Status)
		p.writeBuffered(q.W, res.BodyBytes)
		if o.capture {
			if id := topLevelID(res.BodyBytes); isValidResponseID(id) {
				p.affinity.Put(q.Key.ID, id, backendName, publicModel)
			}
		}
		return
	}

	// Budget exhausted or a non-retryable failure: emit the sanitized
	// class of the last error (PLAN §43, §72). Exactly one error object
	// is emitted per terminal error (X7), which one classification and
	// one fail now make structural.
	if lastErr != nil {
		f := classifyBackendError(lastErr)
		if f.resp == errUpstreamRateLimited && lastRetryAfter != "" {
			// Forward the upstream's own Retry-After; fail supplies the
			// conservative default when it sent none (T-Q12).
			q.W.Header().Set("Retry-After", lastRetryAfter)
		}
		fail(p.relayUpstreamDetail(f.resp, q.RequestID, lastFailed, lastErr))
		return
	}
	// Only skipped detached picks: there is no upstream error to report.
	fail(errNoBackend)
}

// maxGonePicks bounds the detached picks one request may skip. Each is a
// distinct attachment, so this only matters if they churn faster than
// requests route.
const maxGonePicks = 16

// goneResponse is the answer when the attachment holding a stored
// response has detached: the response is unreachable, which reads as not
// found (PLAN §31), not as a server fault.
func goneResponse(o operation) apiError {
	if o.route == routeByModel {
		return errPrevNotFound
	}
	return errRespNotFound
}

// writeBuffered relays a buffered response body under a client
// write-idle bound (X9) — the non-streaming twin of pump.
//
// A client that reads the headers then stops reading must not hold the
// inflight slot forever. stream_write_timeout is the same bound the
// streaming pump applies per event (PLAN §9.1); where unusable (e.g.
// HTTP/2, unsupported here in v1) the client context remains the
// disconnect signal. The deadline is reset around each chunk
// (FIX-19/N5), so a large response is bounded by idleness rather than
// total time: a slow-but-steady client is never cut off for reading too
// long, while a fully stalled one still is.
func (p *Proxy) writeBuffered(w http.ResponseWriter, body []byte) {
	const writeChunk = 32 << 10
	ctrl := http.NewResponseController(w)
	clientIdle := p.cfg.Server.StreamWriteTimeout.Duration()
	deadlineOK := ctrl.SetWriteDeadline(time.Now().Add(clientIdle)) == nil

	var werr error
	for off := 0; off < len(body) && werr == nil; off += writeChunk {
		if deadlineOK {
			deadlineOK = ctrl.SetWriteDeadline(time.Now().Add(clientIdle)) == nil
		}
		_, werr = w.Write(body[off:min(off+writeChunk, len(body))])
	}
	// Clear the deadline only when the write completed, so it cannot leak
	// into the next keep-alive request on this connection. When the write
	// errored (stalled reader, deadline fired) the deadline is left
	// expired: net/http's finishRequest flush then fails fast and the
	// connection is closed instead of blocking forever on a full socket
	// buffer, which would leak a goroutine and fd per stalled client (X9).
	if deadlineOK && werr == nil {
		_ = ctrl.SetWriteDeadline(time.Time{})
	}
}

// target is what phase 3 resolves: which model's policy governs the
// request, and where it goes.
type target struct {
	model   string // public model name; empty for response-ID routes
	stream  bool
	backend string // pinned backend; empty lets the router choose
	path    string // backend path for this request
	// fields is the body decoded once, shared by every later stage and
	// re-encoded exactly once per attempt. It is nil for response-ID
	// routes, whose body is relayed byte-for-byte.
	fields map[string]json.RawMessage
	body   []byte // raw body, relayed when fields is nil
}

// resolveTarget performs the shallow parse, the ACL and model-type
// checks, and the affinity lookup (PLAN §12, §13, §21, §31). It returns
// a sanitized error for the caller to emit; it writes nothing itself.
//
// On failure the returned target still carries whatever model was
// parsed, so the request log and usage record can name it.
func (p *Proxy) resolveTarget(q *Req, o operation, body []byte) (target, *apiError) {
	t := target{body: body, path: o.path}

	if o.route == routeByModel {
		fields, publicModel, stream, err := shallowParse(body)
		t.fields, t.model, t.stream = fields, publicModel, stream
		switch {
		case errors.Is(err, errJSON):
			return t, &errBadJSON
		case errors.Is(err, errMissingModel):
			return t, &errNoModel
		case errors.Is(err, errModelNotString):
			return t, &errModelType
		}
		// OpenAI never streams non-generative endpoints (FIX-03/N3):
		// accepting "stream": true here would otherwise let a misrouted
		// SSE response charge zero tokens. Fail closed with a 4xx before
		// any accounting or forwarding happens.
		if stream && !o.generative() {
			return t, &errNoStream
		}
		// Do not reveal whether the model exists (PLAN §31): unknown and
		// not-allowed read identically.
		if !q.Key.Allows(publicModel) || !p.router.Has(publicModel) {
			return t, &errModelDenied
		}
		// Endpoint/model-type agreement (N12): each operation serves
		// exactly one model type, and any other type is refused. An
		// allow-list rather than exclusions, so a type added later is
		// refused everywhere until an operation names it — that fails
		// closed (SYSTEMONE_PLAN §D2). The model is known to exist
		// here, so this is a 400, not a 404.
		if !o.serves(p.router.TypeOf(publicModel)) {
			return t, o.typeMismatch()
		}
		if o.capture {
			if prev, ok := stringField(t.fields, "previous_response_id"); ok {
				b, m, ok := p.affinity.Get(q.Key.ID, prev)
				// The owning backend is authoritative (PLAN §21.3) and
				// pinning it skips routing, so the continuation must
				// name the model the ACL and output cap were checked
				// against. A mismatch reads as a miss (PLAN §31).
				if !ok || m != publicModel {
					return t, &errPrevNotFound
				}
				t.backend = b
			}
		}
		return t, nil
	}

	// Responses retrieve/cancel (PLAN §21.1, §21.3): route only to the
	// backend that owns the response for THIS key. A different key must
	// not be able to retrieve or cancel another key's response even if
	// it knows the ID, so on an affinity miss we fail closed rather than
	// forward on backend reachability. Entries outlive a reload, so the
	// ACL is re-checked against the model the response was created under.
	b, m, ok := p.affinity.Get(q.Key.ID, q.ResponseID)
	if !ok || !q.Key.Allows(m) {
		return t, &errRespNotFound
	}
	t.backend = b

	// The ID is restricted to a safe charset here as defense in depth
	// (the route layer also validates it) so it can never inject a path
	// or host into the backend URL. The path is built here rather than
	// by mutating the operation, which is an immutable table entry the
	// request log reads as the route's identity.
	if !isValidResponseID(q.ResponseID) {
		return t, &errRespBadID
	}
	t.path = "/v1/responses/" + q.ResponseID
	if o.method == http.MethodPost {
		t.path += "/cancel"
	}
	return t, nil
}

// outbound is the body as it will be sent, plus what accounting needs to
// know about it.
type outbound struct {
	fields        map[string]json.RawMessage // nil for response-ID routes
	body          []byte                     // raw body, relayed when fields is nil
	reservation   int64
	injectedUsage bool
}

// prepare applies the generative output cap (PLAN §36) and stream-usage
// injection (PLAN §38), then admits the request against the token quota
// (PLAN §39). These are client-facing and deterministic, so they run once
// before the retry budget; the model field is rewritten per attempt
// later.
func (p *Proxy) prepare(q *Req, o operation, t target) (outbound, *apiError) {
	ob := outbound{body: t.body}
	if o.route != routeByModel {
		return ob, nil
	}

	cap := 0
	if m, ok := p.cfg.Models[t.model]; ok {
		cap = m.Policy.MaxOutputTokens
	}
	reservation, injected, err := prepareOutbound(
		t.fields, o, cap, t.stream, p.ensureStreamUsage(q.Key), p.cfg.Accounting.UnknownUsageReservation)
	switch {
	case errors.Is(err, errCapExceeded):
		return ob, &errOutputCapExceeded
	case errors.Is(err, errCapInvalid):
		return ob, &errOutputLimitInvalid
	case errors.Is(err, errChoicesInvalid):
		return ob, &errChoicesNotPositive
	case err != nil:
		return ob, &errNotNormal
	}
	ob = outbound{fields: t.fields, reservation: reservation, injectedUsage: injected}

	if p.quota != nil {
		if ok, _ := p.quota.Admit(q.Key.ID, windowLimits(q.Key.Limits), reservation, time.Now()); !ok {
			return ob, &errQuota
		}
	}
	return ob, nil
}

// readBody acquires the byte budget and reads the bounded request body
// (T-X12, PLAN §12.1).
//
// The budget is reserved BEFORE the body is read and decoded: a body
// whose known size cannot fit is rejected with a clean 503 before a
// single byte is allocated, and the reservation covers the shallow-parse
// and rewrite decode/re-encode peak, so the aggregate bound
// (MaxBufferedRequestBytes × MaxInflightRequests) actually holds. An
// unknown-size (chunked) body reserves the worst case up front and
// releases the unused remainder after the read, so the concurrent budget
// is never over-subscribed while a large body is being read (FIX-15).
//
// The returned release must be deferred by the caller for the lifetime
// of the request; it is never nil.
func (p *Proxy) readBody(q *Req, o operation) ([]byte, func(), *apiError) {
	var reserve int64
	keyID := q.Key.ID
	release := func() {
		if reserve > 0 {
			p.budget.Release(keyID, reserve)
			reserve = 0
		}
	}
	if o.method != "POST" {
		return nil, release, nil
	}

	enc := q.R.Header.Get("Content-Encoding")
	if enc != "" && !strings.EqualFold(enc, "identity") {
		return nil, release, &errUnsupported
	}

	maxBody := int64(p.cfg.Server.MaxBodyBytes)
	share := keyShare(p.budget.total, q.Key.Limits.ConcurrentRequests, p.cfg.Server.MaxInflightRequests)
	if cl := q.R.ContentLength; cl > 0 && cl <= maxBody {
		if !p.budget.Acquire(keyID, share, cl) {
			return nil, release, &errOverloaded
		}
		reserve = cl
	} else if cl < 0 {
		if !p.budget.Acquire(keyID, share, maxBody) {
			return nil, release, &errOverloaded
		}
		reserve = maxBody
	}

	body, err := readBodyLimited(q.R, p.cfg.Server.MaxBodyBytes)
	if errors.Is(err, errBodyTooLarge) {
		return nil, release, &errBodyTooBig
	}
	if err != nil {
		return nil, release, &errBodyUnread
	}
	if n := int64(len(body)); n < reserve {
		// Body smaller than the reservation (an unknown-size request
		// reserved the worst case): release the excess now.
		p.budget.Release(keyID, reserve-n)
		reserve = n
	}
	return body, release, nil
}

// sleepBackoff sleeps the retry backoff for attempt n (1-based retries)
// with full jitter when enabled, bounded by retry.max_backoff
// (PLAN §23). It returns false if the client context ended while
// waiting.
func (p *Proxy) sleepBackoff(ctx context.Context, attempt int) bool {
	d := p.cfg.Retry.InitialBackoff.Duration()
	max := p.cfg.Retry.MaxBackoff.Duration()
	for i := 1; i < attempt && d < max; i++ {
		d *= 2
		if d > max {
			d = max
		}
	}
	if d > max {
		d = max
	}
	if p.cfg.Retry.JitterEnabled() && d > 0 {
		d = time.Duration(rand.Int64N(int64(d)))
	}
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// pump relays an upstream SSE stream to the client (PLAN §24): event
// order is preserved, each event is emitted promptly as it is parsed
// (no whole-response buffering), upstream read-idle is bounded by
// stream_idle_timeout, client write-idle is bounded by
// stream_write_timeout, and any terminal path cancels the upstream
// context.
func (p *Proxy) pump(q *Req, res *backend.Result, o operation, ucancel context.CancelFunc, backendName, publicModel string, usage *accounting.Usage, injectedUsage bool, live *inflight.Request) (int, int, string) {
	defer res.Close()
	defer ucancel() // tear down the upstream on every exit path.
	flusher, _ := q.W.(http.Flusher)
	w := q.W
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	q.W.WriteHeader(200)

	// Client write-idle deadline (PLAN §9.1, §24). On HTTP/1 the
	// underlying conn honours it; on HTTP/2 (unsupported here for the
	// ingress listener in v1) SetWriteDeadline reports unusable and the
	// client context remains the disconnect signal.
	ctrl := http.NewResponseController(w)
	// Upstream read-idle bound (PLAN §24, §15). The per-backend
	// stream_idle_timeout governs this backend's streams (T-M3); the
	// server-level value remains the fallback for unknown backends, and
	// the client write-idle below falls back to it too.
	idle := p.cfg.Server.StreamIdleTimeout.Duration()
	if c, ok := p.client(backendName); ok {
		if bIdle := c.StreamIdleTimeout(); bIdle > 0 {
			idle = bIdle
		}
	}
	clientIdle := p.cfg.Server.StreamWriteTimeout.Duration()
	if clientIdle <= 0 {
		clientIdle = idle
	}
	writeDeadlineUsable := true

	parser := newSSEParser(res.Body)

	// One reader for the whole stream, rather than a goroutine, channel
	// and timer per event. The reader waits for a token before each
	// read, so it never runs ahead of the relay: exactly one event is
	// resident at a time, as with the per-event goroutine, and the idle
	// timer below bounds the read itself rather than the read plus the
	// previous event's relay.
	//
	// done is closed on every exit path below, so the reader can never
	// block forever on a send the pump abandoned — an idle timeout
	// leaves it parked in a select, not leaked. The reader may still be
	// inside a network read when the pump leaves; the deferred ucancel
	// tears the upstream down, which unblocks it.
	type evResult struct {
		out []byte
		err error
	}
	events := make(chan evResult)
	want := make(chan struct{}, 1)
	done := make(chan struct{})
	defer close(done)
	go func() {
		// Panic containment (PLAN §5.1 robustness envelope): a
		// misbehaving backend body must never take the process down.
		// This goroutine is spawned by the handler, so net/http's
		// per-connection recover cannot reach it; a panic is converted
		// into a stream error instead. The recover covers the whole
		// stream rather than one event.
		defer func() {
			if rec := recover(); rec != nil {
				select {
				case events <- evResult{err: errStreamPanic}:
				case <-done:
				}
			}
		}()
		for {
			select {
			case <-want:
			case <-done:
				return
			}
			out, err := parser.nextEvent()
			select {
			case events <- evResult{out: out, err: err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()

	// Go 1.23+ timer channels are unbuffered, so Stop and Reset need no
	// drain dance to avoid a stale tick.
	readTimer := time.NewTimer(idle)
	defer readTimer.Stop()

	var bytesOut int
	captured := false
	for {
		if err := q.R.Context().Err(); err != nil {
			return 200, bytesOut, "client_canceled"
		}

		// Read the next event, enforcing upstream stream idle
		// (PLAN §24).
		var (
			ev    []byte
			rerr  error
			abort bool
		)
		// Reset before asking for the read, so the bound covers the
		// whole read and never starts late.
		readTimer.Reset(idle)
		want <- struct{}{}
		select {
		case r := <-events:
			ev, rerr = r.out, r.err
		case <-readTimer.C:
			abort = true
		}
		readTimer.Stop()
		if abort {
			// Headers are already committed; the client sees a
			// truncated stream. The class carries the cause.
			return 200, bytesOut, "backend_stream_error"
		}
		if rerr == io.EOF {
			return 200, bytesOut, "ok"
		}
		if rerr != nil {
			// Upstream was cancelled because the client went away.
			if errors.Is(rerr, context.Canceled) && q.R.Context().Err() != nil {
				return 200, bytesOut, "client_canceled"
			}
			return 200, bytesOut, "backend_stream_error"
		}
		if len(ev) == 0 {
			continue
		}

		// The event's data payload is extracted once and shared by the
		// affinity capture and the usage capture below; it used to be
		// parsed out twice per event on Responses streams.
		data, hasData := dataField(ev)

		// Capture response IDs for affinity (PLAN §21.2). A backend
		// may return an unbounded or malformed id; only a bounded,
		// safe ID can ever be retrieved/cancelled by a client, so
		// anything else is skipped rather than stored whole (T-L5).
		if o.capture && !captured && hasData {
			if id := responseIDFromData(data); isValidResponseID(id) {
				p.affinity.Put(q.Key.ID, id, backendName, publicModel)
				captured = true
			}
		}

		// Capture token usage (PLAN §37-38) and swallow the synthetic
		// final usage-only chunk when it was injected on the client's
		// behalf (PLAN §38) so the client sees no semantic change.
		if hasData {
			if u := accounting.ParseStreamChunk(data); u.Present {
				*usage = u
				live.Tokens(u.Total)
			}
			// Deliberately not gated on the usage above having parsed:
			// a usage-only chunk whose usage object carries no field we
			// read (an empty object, or a backend reporting zero) is
			// still a chunk the client never asked for, and swallowing
			// it is what keeps the injected include_usage invisible
			// (PLAN §38).
			if injectedUsage && isUsageOnlyChunk(data) {
				// The usage above is recorded; do not relay the chunk.
				continue
			}
		}

		// Relay the event verbatim (PLAN §24), bounding client
		// write-idle via the conn write deadline where usable.
		if writeDeadlineUsable {
			if err := ctrl.SetWriteDeadline(time.Now().Add(clientIdle)); err != nil {
				writeDeadlineUsable = false
			}
		}
		// Cumulative emitted-byte bound (PLAN §4, FIX-12): the buffered
		// path is bounded by server.max_response_bytes, and a live SSE
		// stream is bounded by the same cap, so a backend emitting small
		// events forever cannot stream unbounded data. On breach the
		// stream is terminated with backend_stream_error (headers are
		// already committed; the class carries the cause).
		if budget := p.cfg.Server.MaxResponseBytes; budget > 0 && bytesOut+len(ev) > budget {
			return 200, bytesOut, "backend_stream_error"
		}
		if _, werr := w.Write(ev); werr != nil {
			return 200, bytesOut, "client_write_error"
		}
		bytesOut += len(ev)
		live.Wrote(len(ev))
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// shallowParse inspects the routing/policy fields of a JSON body and
// returns a normalized body with unknown fields preserved verbatim
// (PLAN §12).
func shallowParse(body []byte) (fields map[string]json.RawMessage, model string, stream bool, err error) {
	if len(body) == 0 {
		return nil, "", false, errMissingModel
	}
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, "", false, errJSON
	}
	// A JSON `null` unmarshals into a nil map without error; every later
	// stage writes to this map, and writing to a nil map panics (T-L6).
	if fields == nil {
		return nil, "", false, errJSON
	}
	rawModel, ok := fields["model"]
	if !ok {
		return nil, "", false, errMissingModel
	}
	if err := json.Unmarshal(rawModel, &model); err != nil || model == "" {
		return nil, "", false, errModelNotString
	}
	if rawStream, ok := fields["stream"]; ok {
		var b bool
		if err := json.Unmarshal(rawStream, &b); err == nil {
			stream = b
		}
	}
	return fields, model, stream, nil
}

// encodeOutbound sets the upstream model on the decoded body and
// re-encodes it. This is the single canonicalizing marshal of the
// request: a duplicate "model" key decodes last-wins and re-encodes to
// one key, so a backend can never resolve a second one the ACL never
// saw. Forwarding the client's bytes verbatim would reopen that.
func encodeOutbound(fields map[string]json.RawMessage, upstream string) ([]byte, error) {
	// The map is shared across retry attempts, so the model is set on
	// every call rather than only when an upstream name is supplied:
	// leaving it untouched would forward the previous attempt's upstream
	// model to a different backend. An empty upstream cannot occur —
	// routing.New rejects a backend without one — so it is a programming
	// error rather than a fallback.
	if upstream == "" {
		return nil, errNoUpstreamModel
	}
	enc, err := json.Marshal(upstream)
	if err != nil {
		return nil, err
	}
	fields["model"] = enc
	// json.Marshal escapes <, > and & even inside a json.RawMessage, so
	// the default encoder does not pass a body through unchanged
	// (PLAN §12): it rewrites every angle bracket in a prompt to
	// \u003c. The decoded string is identical, so a backend's chat
	// template sees the same text either way — but the bytes are not,
	// and on the markup- and code-heavy prompts coding agents send the
	// body nearly doubles, which the backend then has to read and parse
	// before it can start the prefill this proxy is waiting on.
	//
	// The escaping exists to make JSON safe to embed in HTML. This body
	// goes to an inference API, never to a browser.
	var buf bytes.Buffer
	out := json.NewEncoder(&buf)
	out.SetEscapeHTML(false)
	if err := out.Encode(fields); err != nil {
		return nil, err
	}
	// Encode appends exactly one newline after the value.
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// isValidResponseID restricts a response ID to a safe alphabet and
// length (never a path separator, never a control byte). `.` is rejected
// (T-M2): the ID becomes one path segment of the outbound URL, and dot
// segments are not cleaned by url.URL{Path: …}, so `.`/`..` must never be
// allowed to reach the backend verbatim.
func isValidResponseID(id string) bool {
	if len(id) == 0 || len(id) > 256 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '_' || r == '-':
		default:
			return false
		}
	}
	return true
}

// stringField extracts a top-level string field.
func stringField(fields map[string]json.RawMessage, field string) (string, bool) {
	raw, ok := fields[field]
	if !ok {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil || s == "" {
		return "", false
	}
	return s, true
}

// maxLoggedModelLen bounds the client-supplied model name written to a
// log record or an accounting JSONL record so a hostile client cannot
// journal an unbounded string (T-L3). The value is a public model name,
// so a short bound suffices. Records with a huge model would otherwise
// exceed the accounting read bound and be skipped as unreadable waste
// (FIX-26 eval / FIX-28).
const maxLoggedModelLen = 128

// maxUserAgentBytes bounds the client-supplied User-Agent in a log
// line. The header is attacker-controlled and otherwise bounded only by
// max_header_bytes, which is far more than a log wants per request.
const maxUserAgentBytes = 200

// userAgent renders the client's User-Agent for the operational log
// (PLAN §43). The value is whatever the client sent, so it is bounded
// and stripped of control characters: a log read in a terminal must not
// carry an escape sequence that rewrites what an operator sees.
func userAgent(r *http.Request) string {
	if r == nil {
		return ""
	}
	ua := r.Header.Get("User-Agent")
	if len(ua) > maxUserAgentBytes {
		ua = ua[:maxUserAgentBytes]
	}
	return strings.Map(func(c rune) rune {
		if unicode.IsControl(c) {
			return -1
		}
		return c
	}, ua)
}

// logModel truncates a client-supplied model name for structured logs
// and accounting records.
func logModel(m string) string {
	if len(m) > maxLoggedModelLen {
		return m[:maxLoggedModelLen]
	}
	return m
}

// topLevelID extracts the "id" field of a non-stream Responses body.
func topLevelID(body []byte) string {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return ""
	}
	id, _ := stringField(fields, "id")
	return id
}

// responseIDFromData extracts a response ID from a streaming data
// payload (PLAN §21.2: response.created or equivalent).
func responseIDFromData(data string) string {
	var obj struct {
		Type     string          `json:"type"`
		ID       string          `json:"id"`
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal([]byte(data), &obj); err != nil {
		return ""
	}
	// Prefer the nested response object.
	if len(obj.Response) > 0 {
		var nested struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(obj.Response, &nested); err == nil && nested.ID != "" {
			return nested.ID
		}
	}
	if obj.ID != "" {
		return obj.ID
	}
	return ""
}

// errBodyTooLarge is returned by readBodyLimited.
var errBodyTooLarge = errors.New("body too large")

// readBodyLimited reads a request body with a hard size bound
// (PLAN §12.1).
func readBodyLimited(r *http.Request, max int) ([]byte, error) {
	if r.ContentLength > int64(max) {
		return nil, errBodyTooLarge
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, int64(max)+1))
	if err != nil {
		return nil, err
	}
	if len(body) > max {
		return nil, errBodyTooLarge
	}
	return body, nil
}

// passthroughHeaders returns the allow-listed end-to-end headers
// (PLAN §18). Client-controlled auth/identity headers are excluded.
func passthroughHeaders(r *http.Request) map[string][]string {
	out := map[string][]string{}
	if ua := r.Header.Get("User-Agent"); ua != "" {
		out["User-Agent"] = []string{ua}
	}
	if acc := r.Header.Get("Accept"); acc != "" {
		out["Accept"] = []string{acc}
	}
	return out
}

var (
	errJSON           = errors.New("invalid json")
	errMissingModel   = errors.New("missing model")
	errModelNotString = errors.New("model not a string")
	errCapExceeded    = errors.New("output limit exceeds policy cap")
	errCapInvalid     = errors.New("output limit must be a non-negative integer")
	errChoicesInvalid = errors.New("n and best_of must be positive integers")
	// errStreamPanic is the sentinel a recovered pump-goroutine panic
	// becomes: the client already has committed stream headers, so the
	// only honest outcome is a truncated stream classified as an
	// upstream error (never a process kill).
	errStreamPanic = errors.New("stream reader panicked")
	// errNoUpstreamModel guards a routing invariant: routing.New refuses
	// a backend without an upstream_model, so a selected backend always
	// has one.
	errNoUpstreamModel = errors.New("backend has no upstream model")
)

// prepareOutbound applies the generative output cap (PLAN §36) and, for
// streams, injects stream_options.include_usage (PLAN §38). ensureUsage
// selects whether stream-usage injection is enabled for this deployment.
//
// It mutates the decoded body in place and returns the token reservation
// to charge when usage is unknown (PLAN §39), plus whether usage was
// injected on the client's behalf. configuredReservation is
// accounting.unknown_usage_reservation; when 0 the model's configured
// output cap is the reservation. The reservation is never the client's
// own output limit, so a small max_tokens cannot shrink the conservative
// charge.
//
// The model field is left untouched here; encodeOutbound sets it per
// attempt because the upstream model can differ across backends.
func prepareOutbound(fields map[string]json.RawMessage, o operation, cap int, stream, ensureUsage bool, configuredReservation int64) (reservation int64, injectedUsage bool, err error) {
	if o.capField == "" && !(stream && ensureUsage) {
		// Neither the output cap nor stream-usage injection applies
		// (e.g. embeddings, or usage injection disabled). The
		// unknown-usage reservation still does: returning 0 here would
		// let such a request settle nothing against the quota.
		return configuredReservation, false, nil
	}

	// Output cap (PLAN §36): never silently raise a client limit; reject
	// when the client asks for more than the configured cap; inject the
	// cap when the client supplied no output limit. Both the primary and
	// the alternate field are validated independently (T-M1), so an
	// over-cap value in either is caught; a negative or malformed limit
	// fails closed (errCapInvalid); an explicit 0 is forwarded unchanged
	// rather than silently raised.
	var limitSet bool
	mult := 1
	if o.capField != "" && cap > 0 {
		// Each of n choices (and each of best_of candidates) may use the
		// whole output limit, so the cap is shared between them: without
		// this, n=8 generated eight times max_output_tokens.
		var merr error
		if mult, merr = choiceCount(fields, o.endpoint); merr != nil {
			return 0, false, merr
		}
		cap /= mult
		if cap == 0 {
			return 0, false, errCapExceeded
		}
		present, _, terr := tokenLimit(fields, o.capField, cap)
		if terr != nil {
			return 0, false, terr
		}
		if present {
			limitSet = true
		}
		if o.altCapField != "" {
			present, _, terr := tokenLimit(fields, o.altCapField, cap)
			if terr != nil {
				return 0, false, terr
			}
			if present {
				limitSet = true
			}
		}
		if !limitSet {
			enc, _ := json.Marshal(int64(cap))
			fields[o.capField] = enc
		}
	}
	reservation = int64(cap) * int64(mult)
	if configuredReservation > 0 {
		reservation = configuredReservation
	}

	// Stream usage injection (PLAN §38): known OpenAI-compatible
	// Chat/Completions requests. Responses API emits usage in-band, so no
	// injection there. injectedUsage is true only when the proxy actually
	// wrote include_usage; a client-set value (true or false) is preserved
	// and never counted as injected, so the pump does not swallow a chunk
	// the client asked for or one the proxy did not inject (FIX-09).
	if stream && ensureUsage {
		switch o.endpoint {
		case "chat.completions", "completions":
			injectedUsage = injectStreamUsage(fields)
		}
	}

	return reservation, injectedUsage, nil
}

// choiceCount is how many outputs one request generates: the larger of
// n (chat and legacy completions) and best_of (legacy completions), 1
// when neither is set. A value that is not a positive integer is refused
// here; the backend would refuse it too, but after the cap check had
// trusted it.
func choiceCount(fields map[string]json.RawMessage, endpoint string) (int, error) {
	names := []string{"n"}
	switch endpoint {
	case "chat.completions":
	case "completions":
		names = append(names, "best_of")
	default:
		return 1, nil
	}
	count := 1
	for _, name := range names {
		raw, ok := fields[name]
		if !ok || string(raw) == "null" {
			continue
		}
		// json.Number would also take a quoted number.
		var num json.Number
		if raw[0] == '"' || json.Unmarshal(raw, &num) != nil {
			return 0, errChoicesInvalid
		}
		v, err := num.Int64()
		if err != nil || v < 1 {
			return 0, errChoicesInvalid
		}
		// Past the largest cap, any value refuses the request the same way.
		count = max(count, int(min(v, 1<<31)))
	}
	return count, nil
}

// tokenLimit reads and validates one generative output-limit field
// (T-M1). absent → (false, 0, nil); present and a non-negative integer at
// or below cap → (true, v, nil); present but negative, malformed
// (non-integer, float, exponent, overflowing), or above cap → an error.
// A malformed or negative limit fails closed with errCapInvalid rather
// than being treated as absent, which could otherwise let an over-cap
// value slip past the cap.
func tokenLimit(fields map[string]json.RawMessage, name string, cap int) (present bool, v int64, err error) {
	raw, ok := fields[name]
	if !ok {
		return false, 0, nil
	}
	var num json.Number
	if uerr := json.Unmarshal(raw, &num); uerr != nil {
		return true, 0, errCapInvalid
	}
	n, ierr := num.Int64()
	if ierr != nil {
		return true, 0, errCapInvalid
	}
	if n < 0 {
		return true, 0, errCapInvalid
	}
	if n > int64(cap) {
		return true, 0, errCapExceeded
	}
	return true, n, nil
}

// injectStreamUsage sets stream_options.include_usage=true, preserving
// any other existing stream options (PLAN §38). It reports whether it
// injected the key, so callers set injectedUsage only for a real
// injection (FIX-09).
//
// An explicit include_usage:true is honoured and yields false: the
// client asked for the chunk, so the pump must not swallow it. Any other
// client value is overwritten, because suppressing the usage report
// would make the request settle the unknown-usage reservation instead of
// its real usage — a client-selectable quota bypass (T-A2). The injected
// chunk is swallowed, so the client's stream is unchanged.
func injectStreamUsage(fields map[string]json.RawMessage) bool {
	var so map[string]json.RawMessage
	if raw, ok := fields["stream_options"]; ok {
		_ = json.Unmarshal(raw, &so)
	}
	if so == nil {
		so = map[string]json.RawMessage{}
	}
	if raw, ok := so["include_usage"]; ok {
		var want bool
		if err := json.Unmarshal(raw, &want); err == nil && want {
			return false
		}
	}
	so["include_usage"] = json.RawMessage(`true`)
	enc, err := json.Marshal(so)
	if err != nil {
		return false
	}
	fields["stream_options"] = enc
	return true
}

// isUsageOnlyChunk reports whether a streaming data payload is the
// synthetic final usage-only chunk (usage present, no choices) that
// Mellomting injected on the client's behalf and may swallow (PLAN §38).
func isUsageOnlyChunk(data string) bool {
	var chunk struct {
		Choices []json.RawMessage `json:"choices"`
		Usage   json.RawMessage   `json:"usage"`
	}
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return false
	}
	// A literal "usage": null is an empty-choices frame carrying provider
	// metadata, not a usage-only chunk, and must be re-emitted verbatim
	// (PLAN §24). json.RawMessage captures "null" as 4 bytes, so without
	// this check the frame would be swallowed (FIX-08).
	return len(chunk.Choices) == 0 &&
		len(chunk.Usage) > 0 && !bytes.Equal(chunk.Usage, []byte("null"))
}

// windowLimits maps a key's configured token budgets to quota windows.
func windowLimits(l auth.KeyLimits) accounting.WindowLimit {
	return accounting.WindowLimit{TokensPerHour: l.TokensPerHour, TokensPerDay: l.TokensPerDay}
}

// account settles token quota and (when enabled) enqueues a JSONL record
// for one completed request (PLAN §39, §41, §42). Unknown usage on a
// successful request conservatively charges the configured reservation;
// the charged amount is recorded in charged_tokens so replay restores it
// (PLAN §40). Errors settle nothing.
// charged is the token count a finished request settles against quota
// and records in accounting.
func charged(out result) int64 {
	total := out.usage.Total
	if out.usageStatus == accounting.UsageUnknown {
		if out.status >= 200 && out.status < 300 {
			// Conservative count (PLAN §39). The reservation covers the
			// output; the prompt is estimated from its size, or a client
			// could send large prompts and hang up before the usage chunk,
			// and its quota would count only the output cap of each.
			total = max(out.reservation, int64(max(out.bytesIn, 0))/bytesPerInputToken)
		} else {
			total = 0
		}
	}
	// An attached agent reports whatever usage it likes, and settling it
	// unchecked would let one agent exhaust a client key's budget for
	// every model. A token is at least one byte on the wire, so charge
	// no more than the bytes that moved (PLAN §104.6). The JSONL keeps
	// the claimed total next to the charge.
	if out.untrusted {
		total = min(total, int64(max(out.bytesIn, 0))+int64(max(out.bytesOut, 0)))
		// The agent also chooses its response bytes, so padding one
		// answer could still count up to max_response_bytes against the
		// client key's quota and lock it out.
		if out.quotaCeiling > 0 {
			total = min(total, out.quotaCeiling)
		}
	}
	return total
}

// bytesPerInputToken estimates a prompt's tokens from its request body
// when the backend reported none. Common tokenizers average about four
// bytes of English or code per token; the JSON around the prompt only
// raises the estimate.
const bytesPerInputToken = 4

func (p *Proxy) account(q *Req, o operation, start time.Time, out result) {
	if p.quota == nil && p.acc == nil {
		return
	}
	total := charged(out)
	if p.quota != nil && total > 0 {
		p.quota.Settle(q.Key.ID, total, time.Now())
	}
	if p.acc != nil {
		// A model no route knows is the client's own string. Recorded, any
		// key could fill the usage history's bounded set of model names
		// with invented ones and fold the real models into "(other)".
		model := out.model
		if !out.modelKnown {
			model = ""
		}
		p.acc.Enqueue(accounting.Record{
			Time:            time.Now().UTC(),
			RequestID:       q.RequestID,
			KeyID:           q.Key.ID,
			Model:           logModel(model),
			Backend:         out.backend,
			Endpoint:        o.endpoint,
			Status:          out.status,
			DurationMS:      time.Since(start).Milliseconds(),
			InputTokens:     out.usage.Input,
			OutputTokens:    out.usage.Output,
			TotalTokens:     out.usage.Total,
			CachedTokens:    out.usage.Cached,
			ReasoningTokens: out.usage.Reasoning,
			UsageStatus:     out.usageStatus,
			Retries:         out.retries,
			ChargedTokens:   total,
		})
	}
}

// record adds a finished request to the throughput history and to the
// recently finished requests. Tokens are what accounting charged; an
// untrusted backend's reported split is scaled down to that charge, so
// a claim accounting bounded cannot inflate the view either.
func (p *Proxy) record(q *Req, out result, dur time.Duration, live *inflight.Request) {
	if p.stats == nil && live == nil {
		return
	}
	ttfb := live.TTFB()
	in, outTok := scaleTokens(out.usage.Input, out.usage.Output, charged(out))
	server := p.serverName(out.backend)
	// A model no route knows is the client's string; it gets no series
	// and is not repeated.
	model := out.model
	if !out.modelKnown {
		model = ""
	}
	bytesOut := int64(max(out.bytesOut, 0))
	live.Finish(inflight.Finished{
		Model: model, Server: server, Status: out.status, ErrorClass: out.class,
		DurationMillis: dur.Milliseconds(), TTFBMillis: ttfb.Milliseconds(),
		TokensIn: in, TokensOut: outTok, BytesOut: bytesOut, FinishedMillis: time.Now().UnixMilli(),
	})
	p.stats.Record(stats.Sample{
		KeyID: q.Key.ID, KeyName: q.Key.Name, Model: model, Server: server,
		Status: out.status, ErrorClass: out.class,
		BytesIn: int64(max(out.bytesIn, 0)), BytesOut: bytesOut,
		TokensIn: in, TokensOut: outTok, TTFB: ttfb, Duration: dur,
		Retries: max(out.attempts-1, 0), Fallbacks: out.fallbacks,
		Rescued: out.attempts > 1 && out.status < 300 && out.class == "ok",
	})
}

// scaleTokens fits a reported input/output split to the charged total.
// The arithmetic is in float64: each reported value may be up to 2^40
// and the charge up to the response bound, whose product overflows
// int64. With no split reported the whole charge counts as output.
func scaleTokens(in, out, total int64) (int64, int64) {
	in, out, total = max(in, 0), max(out, 0), max(total, 0)
	if in+out <= total {
		if in+out == 0 {
			return 0, total
		}
		return in, out
	}
	f := float64(total) / (float64(in) + float64(out))
	si := min(int64(float64(in)*f), total)
	return si, min(int64(float64(out)*f), total-si)
}

// serverName is how an operator knows a backend: the server it was
// generated for (auto-<server>-<hash>), else its own name. The live
// table and the statistics must agree, or top cannot tie a request to
// its server.
func (p *Proxy) serverName(backend string) string {
	if b, ok := p.cfg.Backends[backend]; ok && b.Server != "" {
		return b.Server
	}
	return backend
}
