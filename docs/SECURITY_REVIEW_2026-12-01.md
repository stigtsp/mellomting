# Security review, 2026-12-01

**Status: resolved or accepted.** The resolution section records the disposition of each finding.

- Reviewed commit `8c80043`, against `docs/PLAN.md`.
- Host darwin/arm64, Go 1.27.4. Linux-only code was read, not executed.
- Scope of the first pass: the unauthenticated ingress and the authenticated
  API-client surface (`internal/httpapi`, `auth`, `limiter`, `proxy`,
  `backend`, the edge half of `agent`, the listener and connection-cap code
  in `cmd/mellomting/serve.go`, `acme/http.go`). Later passes are appended
  under their own headings.
- Provenance: **executed** means reproduced by running code; **inspection**
  means derived by reading.

No unauthenticated bypass or disclosure was found. The findings are
authenticated cross-tenant denial of service and quota integrity, plus one
unauthenticated capacity limit.

## Triage

| # | Sev | Attacker | Finding | Anchor | Provenance |
|---|---|---|---|---|---|
| S1 | Medium | API key | 16 max-size bodies lock every other POST out | `proxy/budget.go:21`, `proxy/proxy.go:361` | executed (budget arithmetic), inspection (hold time) |
| S2 | Medium | API key or agent key | A key over its own rate limit still drains the global bucket | `httpapi/server.go:337`, `:359` | inspection |
| S3 | Medium | API key | Disconnecting before the usage chunk caps the quota count at the reservation | `proxy/proxy.go:1056`, `:1562` | inspection |
| S4 | Low-medium | API key | `n` and `best_of` multiply the output cap | `proxy/proxy.go:1408` | inspection |
| S5 | Low | Unauthenticated | About eight sources can hold the whole connection cap | `cmd/mellomting/serve.go:850`, `:917` | inspection |
| S6 | Low | API key | Streams have no total lifetime bound | `proxy/proxy.go:1135` | inspection |

## S1. 16 max-size bodies lock every other POST out

The byte budget reserves `budgetWeight` (16) times the body size and
`dispatch` holds the reservation until the request ends, stream included
(`defer release()`). With the defaults the budget is
`max_buffered_request_bytes × max_inflight_requests` and a
`max_body_bytes` body reserves a sixteenth of it: exactly 16 fit, after
which a 1-byte body is refused with 503 `body_budget`.

Two ways to hold a reservation:

- a chunked request reserves the worst case before its body arrives and
  keeps it while the body trickles in, up to the read timeouts;
- a `Content-Length` request keeps its reservation for the whole
  generation.

Default per-key concurrency is 8, so this takes two keys, or one key whose
`concurrent_requests` is 16 or more.

Reproduction: a test calling `newBudget` with the default product and
`Acquire(defaultMaxBodyBytes)` in a loop admits 16, then `Acquire(1)` is
false.

Fix: after the outbound body is encoded, shrink the reservation to what is
retained (body, decoded fields, encoded copy), and bound one key's share of
the budget.

## S2. A key over its own rate limit still drains the global bucket

`routeBody` takes a `globalRPS` token before the per-key bucket, so a request the
key limiter then refuses has already spent a global token. Agent keys spend
global tokens and have no per-key rate. The default per-source pre-auth
rate equals the default global rate, so one host with one valid key,
however tightly limited, can hold every other key at 429.

PLAN §32 specifies global before key, so the fix changes the plan: check
the key bucket first, or refund the global token when the key bucket
refuses. Agent keys need a rate of their own on the attach path.

## S3. Disconnecting before the usage chunk caps the quota count at the reservation

When the client goes away mid-stream, `pump` returns with the usage seen so
far. With none, `charged` settles the reservation:
`unknown_usage_reservation`, or the model's output cap. Neither counts
input tokens. A client that sends a large prompt with `stream: true`, reads
the content, and closes before the final usage chunk has its quota count only about the output
cap whatever the prompt cost.

Fix: on that path count at least an estimate from `bytes_in` and
`bytes_out`. Where the backend can report usage on every chunk (vLLM's
`stream_options.continuous_usage_stats`; confirm against the deployed
version and record it in `COMPATIBILITY.md`), injecting it gives a real
figure at the point of disconnect.

## S4. `n` and `best_of` multiply the output cap

`prepareOutbound` validates only the max-token fields. `n` (chat,
completions) and `best_of` (completions) pass through, so one request
generates up to `n × max_output_tokens`. Quota settles real usage when the
backend reports it, but admission looks ahead by one reservation, and the
S3 path counts one reservation for all `n` choices.

Fix: on a capped model, refuse `n` and `best_of` above 1, or check
`n × limit` against the cap and scale the reservation.

## S5. About eight sources can hold the whole connection cap

The per-source cap is an eighth of `max_connections`. A connection that has
not sent a request is never idle, so `admit` cannot displace it. Eight
IPv4 addresses, or eight IPv6 /64s (one /61), each reopening their share
every header timeout, get every new client refused at accept.

`limiter.SourceKey` counts an IPv6 /64 as one source in both the
connection cap and the pre-auth rate limit. A /48 holds 65536 of them, so
its owner never meets the pre-auth rate; what bounds it is the in-flight
cap and one HMAC per attempt.

A cap always has a number of sources that fills it. Two changes raise that
number: at the total cap, shed from the source holding the most
connections, and count a second, wider IPv6 tier (/56 or /48).

## S6. Streams have no total lifetime bound

`request_timeout` does not apply to a live stream. The write deadline is
reset per event, so a reader that accepts one event per
`stream_write_timeout` keeps its backend slot for the event count times
that timeout. Per-key concurrency bounds how many such streams, not how
long.

Fix: an optional per-backend bound on stream duration.

## Checked and found sound

- Routing: health and static answers are constants served before any
  state; everything else authenticates before the path is examined, so
  there is no path oracle and no catch-all.
- Authentication: bounded strict key grammar, dummy HMAC for unknown IDs,
  constant-time compare, one 401 for unknown, disabled, expired and agent
  keys, rate-limited failure logging, no body read before authentication.
- Client address: `X-Forwarded-For` is read only behind a trusted peer and
  walked right to left; a broken chain falls back to the socket peer.
- Redirects: `server.root` and the port-80 handler put no request text in
  the `Location` host; `/v1/` over plain HTTP is refused.
- Forwarding: only `User-Agent` and `Accept` pass through; the body is
  re-encoded, so a duplicate `model` key cannot reach a backend; response
  IDs are charset-restricted and bound to the creating key; backend
  redirects are not followed.
- Errors and logs: upstream detail is scalar-only, length-capped and
  stripped of control and format characters; 401, 403 and 404 bodies are
  never relayed.
- Attached agents, edge side: namespace and ownership enforced on
  registration, a configured model cannot be shadowed, response headers
  and usage claims bounded.
- `net/http` in Go 1.27.4 writes to `ErrorLog` only for handler panics, TLS
  handshake errors and accept errors, so a client cannot flood it past the
  handshake rate limit.

## Second pass: agents, ACME, sandbox, operator surface, provisioning

Scope: `internal/agent` (both ends) and `config/attach.go`; `internal/acme`
with `serve_acme.go`, `acme.go`, `caps_linux.go`; `internal/sandbox`,
`landlock`, `seatbelt`; `adminapi`, `inflight`, `topview`, the log ring;
`securefile`, `systemd`, `launchd`, `install.go`, the `init` commit path;
the accounting writer, `usagehist`, `backendmetrics`. Everything here is
by inspection. Nothing above Medium was found.

| # | Sev | Attacker | Finding | Anchor |
|---|---|---|---|---|
| S7 | Medium | Agent key | One padded response counts against a client's quota up to `max_response_bytes` tokens | `proxy/proxy.go:1576` |
| S8 | Low-medium | Unauthenticated | A few dozen sources keep the CA's validation fetch off port 80 | `cmd/mellomting/serve_acme.go:55-60`, `:304` |
| S9 | Low | API key | Refused requests write the client's model string to the usage log | `proxy/proxy.go:1595`, `usagehist/usagehist.go:45` |
| S10 | Low | Agent key | An attach loop logs without a rate limit | `agent/edge.go:398`, `:518` |
| S11 | Low | Hostile CA | The ACME problem `type` is neither capped nor redacted | `acme/manager.go:1076` |
| S12 | Low | Local user | Unix sockets are bound, then chmod-ed | `cmd/mellomting/serve.go:804-808` |
| S13 | Low | Post-compromise | The Landlock policy is wider than the minimum | `landlock/apply_linux.go:85`, `sandbox/sandbox.go:216` |
| S14 | Info | Compromised service account | Root-run steps act on service-owned paths by name | `accounting/writer.go:67`, `systemd/systemd.go:562` |
| S15 | Info | Agent or backend text | `term.Sanitize` keeps some format characters in `top --once` | `topview/term/width.go:112` |

### S7. One padded response counts against a client's quota up to `max_response_bytes` tokens

`charged` bounds an attached agent's usage claim by the bytes the request
carried. The agent chooses the response bytes: JSON whitespace on a
buffered response, SSE comment lines on a stream, up to
`max_response_bytes`. With the default that is a quota count of about 67
million tokens for one request, against a budget that covers every model
the client key may use. PLAN §104.7 says a lying agent cannot exhaust a
client key's budget; one request can.

Fix: bound an untrusted count by something the agent does not choose,
such as input bytes plus a per-request ceiling from `agents`, or settle
attached models against a window of their own so they cannot spend the
budget for configured models.

### S8. A few dozen sources keep the CA's validation fetch off port 80

The port-80 server admits 128 connections, 4 per source, with keep-alives
off, so no connection is ever idle and `admit` has nothing to displace.
32 sources (one IPv6 /59) each reopening 4 silent connections every header
timeout get the CA's HTTP-01 fetch refused at accept. Each failed attempt
climbs the persisted backoff. First issuance is blocked for as long as it
lasts; a renewal fails only if it is sustained across the renewal window.
Same mechanism as S5, with a smaller cap.

Fix: a larger port-80 cap (its connections are short), and the S5 changes.

### S9. Refused requests write the client's model string to the usage log

`account` records `logModel(out.model)` for every request that reaches
`dispatch`, the 404 for an unknown or disallowed model included. A key
with no `requests_per_second` appends one line per refused request at up
to the global rate. `usagehist` keeps the first 256 distinct model names
of its window and folds the rest into `(other)`, so 256 early requests
with invented names push real models out of the Usage view.
`proxy.record` already blanks a model no route knows; the accounting
record does not.

Fix: record an empty model when `router.Has` is false.

### S10. An attach loop logs without a rate limit

Refused attaches are rate-limited (`attachRefused`). An accepted one is
not: an agent key that upgrades and then fails discovery, or advertises
only names it may not register, produces "agent model discovery failed"
or one "agent model ignored" per model, then "agent detached", per
attempt, at the rate the pre-auth and global limits allow. With S2 the
same loop spends the global bucket.

Fix: put these lines behind `attachLog`, and give agent keys an attach
rate.

### S11. The ACME problem `type` is neither capped nor redacted

`describe` caps `detail` and redacts challenge secrets from it; `typ` is
returned as the CA sent it, bounded only by the response limit. It reaches
a log line, `lastError`, and every `GET /acme` answer. Needs a hostile or
compromised CA.

Fix: cap `typ` and run the redaction over it.

Related, by design: a CA `Retry-After` parks a domain for up to
`maxRetryAfter`, and `acme retry` does not clear it. Worth a line in
`OPERATIONS.md`.

### S12. Unix sockets are bound, then chmod-ed

Between `Listen` and `Chmod` the socket has mode `0777 &^ umask`. The
shipped unit sets `UMask=0077`. A user-mode or launchd run with umask 002
or 000 leaves the ingress socket and the admin socket connectable by
group or others for that interval.

Fix: set the umask around the bind.

### S13. The Landlock policy is wider than the minimum

What a compromised daemon keeps:

- UDP. Only TCP connect ports are ruled, and the unit allows `AF_INET`
  and `AF_INET6` without an address filter. Whether the pinned
  go-landlock preset restricts UDP was not checked. Seatbelt denies it.
- Read access to the directory of each resolver file, normally `/etc`,
  whenever a backend or the ACME directory is named by hostname. The
  directory grant is deliberate (`ResolverPaths` explains the rename
  problem); IP-literal backends avoid it.
- Read access to the users file's directory, which by default also holds
  the pepper, the config and any `api_key_file`. A scaffold that puts
  `users.yaml` in its own directory would separate them.

### S14. Root-run steps act on service-owned paths by name

`accounting.NewWriter` opens the log without `O_NOFOLLOW`; `ensureDir` and
`ensureFile` chmod and chown by path after an `Lstat`; `auth.Update` opens
the lock file following symlinks. Every target sits under a root-owned
parent or the user's own directory today, so none is exploitable. Using
descriptors, as `reassertOwnership` does, keeps that true if a layout
changes.

### S15. `term.Sanitize` keeps some format characters in `top --once`

It drops the bidi overrides; `backend.sanitizeDetailText` drops all of
`unicode.Cf`. The interactive screen loses zero-width runes through
`RuneWidth`, the plain output does not.

### Checked and found sound, second pass

- Agent, client side: the edge is verified by name over TLS 1.2+, a plain
  `http` edge off loopback needs `insecure_edge`, the key check follows no
  redirect, the handshake response is bounded. The relay forwards only the
  edge's allow-listed routes, refuses queries, encoded paths and empty
  segments, replaces `Authorization` with the local key, and answers
  `/v1/agent/refused` and the metrics path itself. Refusal text is reduced
  to bounded printable ASCII before it is logged.
- Agent, edge side: the model list is size- and count-bounded and parsed
  strictly; ids are ASCII-validated before a route exists; a `register`
  alias cannot leave the key's namespace; metrics replies are bounded,
  strict and clamped; GOAWAY debug data and transport error text are not
  logged or echoed; attachments are capped per key and in total, draining
  ones included; a key change detaches within `keyCheckInterval`.
- Name takeover between agent keys that share a namespace is documented
  in PLAN §104.7 as the trust boundary.
- ACME: only CA-issued tokens enter the challenge map; `GetCertificate`
  never triggers issuance; every CA request is pinned to the directory's
  scheme, host and port, redirects refused, bodies and headers bounded; a
  certificate is stored only if its key matches and its leaf names exactly
  the domain; storage paths come only from validated config; files are
  written `O_EXCL` 0600, fsynced and renamed; backoff and order ceilings
  are written before the CA is contacted and a missing record counts as a
  spent ceiling; capabilities are dropped on every thread before the
  sandbox.
- Sandbox: capabilities, then sandbox, then `Serve`; no partial policy in
  best-effort mode; no bind, execute or make-dir rights; the Seatbelt
  profile is deny-default with quoted paths.
- Admin socket: 0600, its own server, explicit routes, no secret hashes,
  no prompt or response content; the one mutating route only clears a
  backoff.
- Files: `securefile.Read` uses `O_NOFOLLOW`, requires a regular file and
  refuses other-accessible modes; `Replace` works through the descriptor
  and refuses a symlink destination; `init` publishes with `O_EXCL` and
  never overwrites; the installer never rewrites an existing config.
- Parsers: the JSONL readers bound line length, name counts and total
  bytes, and a client string cannot forge a line; metrics parsing bounds
  lines, buckets and values.

## Coverage and limits

Not covered: `contrib/`; the acmez library's internals; config validation
of the ACME keys and `ACMEStorageOverlaps`; the systemd ACME drop-in;
`init.go` beyond its commit path; `launchd.go` plist escaping; the Debian
packaging. Linux enforcement (Landlock, capabilities) was read on macOS
and never run. S13's UDP point needs a check against the pinned
go-landlock release.

## Resolution

Scope decided with the maintainer: fix denial of service on the public
listeners, quota integrity, and correctness bugs without compatibility
impact; leave hardening. A hostile CA is outside the threat model. Token
quotas bound each key's share of the backends; nothing here is billing.

| # | Outcome |
|---|---|
| S1 | Fixed. The body reservation is released once a response arrives, since no attempt follows; each key may hold at most the share of the byte budget its `concurrent_requests` is of `max_inflight_requests` (a key allowed every slot, or unbounded, keeps the whole budget), and never less than one `max_body_bytes` request, so a low-concurrency key can still send a full body. |
| S2 | Fixed. A request the key's own rate limit refuses gives its global token back (`Bucket.Refund`); PLAN §32's order is unchanged. |
| S3 | Fixed. A successful request without reported usage counts the larger of the reservation and `bytes_in / 4`. Output bytes are left out: SSE and JSON framing would overcount them many times, and the reservation already covers the output. |
| S4 | Fixed. `n` and `best_of` share the cap: limit × max(n, best_of) must fit, and an injected limit is the cap divided by it. A non-positive or non-integer value is a 400 `invalid_choice_count`. |
| S5 | Fixed. Every answer before authentication carries `Connection: close`. At the total cap the oldest connection without a finished request from the heaviest source (at least as heavy as the newcomer's) is displaced before any idle one; an active connection never is. The wider IPv6 tier was declined: it would throttle many users behind one /48. |
| S6 | Not fixed: hardening. Per-key concurrency bounds such streams. |
| S7 | Fixed. New `agents.max_quota_tokens` (default 262144) caps what one request to an attached model counts against a client key's quota. |
| S8 | Fixed by S5's displacement order, which the port-80 server shares: the CA's single connection is never the heaviest source. The cap stays at 128, inside the unit's `LimitNOFILE`. |
| S9 | Fixed. The usage record names no model when no route knows the requested one. |
| S10 | Not fixed: hardening against an agent key holder. |
| S11 | Not fixed: needs a hostile CA. |
| S12 | Not fixed. A Unix socket needs write permission to connect, so the window matters only under a umask that grants group or other write (002, 000); the shipped unit sets 0077, and the macOS default is 022. |
| S13 | Partially addressed after review. The pinned library supports UDP restrictions from ABI 10. Mellomting denies UDP except for DNS when needed (PLAN §63). Directory grants are unchanged. |
| S14-S15 | Not fixed: hardening. |
