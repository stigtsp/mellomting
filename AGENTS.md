# AGENTS.md

Guidance for AI coding agents (and humans) working in this repository.

## What this project is

Mellomting is a small, security-conscious, OpenAI-compatible LLM proxy and
multiplexer written in Go. It authenticates clients with opaque bearer keys,
applies per-key policy and rate limits, routes public model names to
inference backends (vLLM) that are configured or that attach themselves
through another Mellomting configured with `attach` (PLAN §104), streams
SSE responses correctly, accounts token usage into JSONL, and confines
itself with Landlock after startup.

- One Go binary: `mellomting`
- One YAML config + one YAML API-key file
- No database, no management HTTP API, no dashboard, no plugins

The intended mental model: **a small authenticated inference router, not an
AI platform.** Its advantage is being small enough that an operator can
understand its security boundary. When in doubt, choose the small explicit
feature whose security properties are easy to reason over.

## The design spec

`docs/PLAN.md` is the working design document and the source of truth. It is
written in RFC 2119 terms (MUST / MUST NOT / SHOULD / MAY).

- Follow the implementation phases in order (PLAN §91–98). Phase 0 is the
  repository skeleton; there is no inference code yet.
- The security invariants (PLAN §4) are non-negotiable. Never weaken a
  security requirement merely to make a test pass.
- Respect the explicit non-goals (PLAN §3): no web UI, no HTTP management
  API, no OAuth/OIDC, no PostgreSQL/Redis, no plugins, no databases server,
  no telemetry of any kind (PLAN §90).
- Security-sensitive behaviour MUST have automated tests.
- If an upstream (OpenAI/vLLM) API changed since PLAN.md was written,
  preserve the plan's architectural and security intent and update
  `docs/COMPATIBILITY.md`.
- PLAN gives concrete defaults (timeouts, limits, error formats). Use them
  unless testing shows they are impractical.

## Security rules that shape all code

- Fail closed for authentication, authorization, malformed configuration,
  and missing required sandbox setup.
- No catch-all reverse proxy route. Only explicit allow-listed inference
  endpoints are forwarded; everything else (including backend admin paths
  like `/metrics`) is 404 (PLAN §11.3).
- Never log API keys, prompts, responses, tool arguments, backend
  credentials, or raw backend error bodies (PLAN §24, §41, §43). Operational
  logs are structured JSON to stdout/stderr; backend failures map to
  sanitized error classes. The one carve-out is PLAN §43's bounded
  diagnostic: a backend's own `error.type`/`error.code`/`error.message`,
  scalar-only and length-capped, at debug level. It is not a raw body and is
  not a licence to widen what is logged — before changing it, read §43.
- Client API keys are stored only as `HMAC-SHA-256(pepper, key)` hashes and
  compared with `subtle.ConstantTimeCompare` (PLAN §25–27).
- Client `Authorization` / `Proxy-Authorization` / `X-Api-Key` headers and
  proxy identity headers are stripped before forwarding; backend auth is
  injected only from trusted config (PLAN §17–18).
- Shallow-parse request bodies: decode into `map[string]json.RawMessage`,
  inspect only routing/policy fields (`model`, `stream`, `max_tokens`, ...),
  and pass unknown fields through unchanged (PLAN §12).
- Bound everything: request bodies, header size, SSE event size, global and
  per-key concurrency, backend queues, retries (PLAN §4, §9.1, §22, §23).
- Streaming is first-class; a request is never retried once response bytes
  have reached the client (PLAN §24).
- Landlock (Linux-only) must be applied to all Go runtime threads, and MPTCP
  must be explicitly disabled on every listener/dialer; on non-Linux builds,
  clearly report that Landlock is unavailable rather than silently
  degrading (PLAN §54–63).
- Never return Go stack traces, filesystem paths, backend hostnames, or
  backend secrets in client-facing errors; use OpenAI-shaped JSON errors
  (PLAN §72).

## Repository layout

Per PLAN §78:

```text
cmd/mellomting/    entry point + CLI subcommands
internal/          all implementation packages (no public pkg/)
docs/PLAN.md       design spec (working document)
contrib/           coding agent integrations: opencode plugin, pi
                   extension (installed with pi install, edges added
                   with /mellomting), maki Lua plugin, and the
                   opencode/maki installer (JavaScript, no dependencies;
                   the root package.json makes the repo installable;
                   node --test contrib/, Lua tests need lua on PATH)
```

Internal packages (create files as phases land, in PLAN §78):
`accounting`, `acme`, `apierr`, `auth`, `backend`, `config`, `discovery`,
`httpapi`, `landlock`, `limiter`, `logging`, `proxy`,
`launchd`, `routing`, `sandbox`, `seatbelt`, `securefile`, `systemd`,
`testsupport`,
`tlsconfig`, `version`.

## Build, test, quality gates

```text
gofmt -l .            # must be empty
go build ./...
go test ./...
go test -race ./...
go vet ./...
staticcheck ./...     # if installed, on the primary linux build
govulncheck ./...     # if installed (also in `make check`)
```

`make check` runs all of the above and fails on `gofmt -l` output. staticcheck
and govulncheck are run on the primary linux build (as in CI). SA4023 under
`GOOS=darwin` at `serve.go` is a known non-issue: `landlock.Apply` must fail
closed on non-Linux (PLAN §7), so its nil-check is intentionally always-true
there.

Seatbelt enforcement (`internal/seatbelt`) is only exercised on macOS, and
only outside another sandbox — a process that is already confined may not
apply a second profile. `TestApplyEnforces` skips there; run it with
`MELLOMTING_SEATBELT_STRICT=1` to turn that skip into a failure. Profile
*compilation* is pure userspace and runs anywhere macOS exposes the
sandbox compiler, so `TestGeneratedProfileCompiles` covers the profile the
daemon would really apply even where applying is refused.

- Security-critical behaviour must have automated tests; fuzz the parser
  targets listed in PLAN §80 with arbitrary bytes.
- Do not disable security limits to make benchmarks or tests pass.
- Release builds: `CGO_ENABLED=0`, `-trimpath`, primary targets
  `linux/amd64` and `linux/arm64`, version/commit embedded (PLAN §89).

## Conventions

- Prefer the Go standard library. Allowed dependencies are those justified in
  PLAN §88 (`gopkg.in/yaml.v3`, `github.com/landlock-lsm/go-landlock`,
  `golang.org/x/sys` if required, `github.com/mholt/acmez/v3` for its `acme`
  package only). Every new dependency needs a documented reason; pin
  Landlock and acmez to reviewed releases.
- Keep interfaces narrow; avoid interface-heavy architecture for internal
  code with a single implementation (PLAN §79).
- Use Go's `net/http` server; do not embed a full web server or framework.
- Idempotent, deterministic, testable routing (PLAN §19); no latency
  learning in v1.
- Match the style of neighbouring code; no vendored frameworks.

## Writing: comments, docs, commit messages

Prose in this repo is held to the same bar as the code. The test for any
sentence is whether a reader loses information when it is cut.

- Comments explain why, not what. A comment that restates the line below it is
  noise; a comment that records a constraint, a trap, or a rejected
  alternative earns its space. `SystemCallFilter` in the systemd unit is long
  because the @sandbox interaction is genuinely non-obvious — that is the bar,
  not a length limit.
- Scale the explanation to the decision. A one-line change does not need a
  paragraph justifying it.
- Cut throat-clearing and filler: "It's important to note that", "Note that",
  "Essentially", "Basically", "simply", "In order to" (use "to").
- No marketing adjectives (robust, seamless, powerful, comprehensive,
  blazingly fast) and no rule-of-three padding ("simple, clean, and
  maintainable").
- Do not announce what you are about to say, and do not append a summary of
  what you just said. No "In summary" / "Overall" tails on documents.
- No emoji, and no attribution or generated-by trailers in commit messages.
- Do not restate a value that lives in code or config; it will drift. Point at
  the source instead.
- Delete dead code rather than commenting it out; git has the history.
- Commit messages: imperative mood, lower case subject, say what changed and
  why it was needed.
- When editing existing prose, match the surrounding density. Do not rewrite a
  terse file into a verbose one as a side effect of touching it.

## Current status

Phase 0 and Phase 1 (PLAN §91–92) are complete and pass the quality gates:
module, CLI entry point, package layout, structured logging
(`internal/logging`), strict config loader (`internal/config`),
`mellomting config check` / `config show-effective` / `sandbox check` /
`key create|list|enable|disable|revoke` / `serve`, version/commit embedding
(Makefile), CI, and `SECURITY.md` / `THREAT_MODEL.md` / `HARDENING.md`.

Phase 1 adds `internal/securefile`, `internal/auth` (key store, HMAC,
offline CLI), `internal/routing`, `internal/backend` (bounded upstream
client, header sanitation, MPTCP-off dialer, admission queues),
`internal/proxy` (shallow parse, model rewrite, SSE streaming, Responses
affinity, byte budget), `internal/httpapi` (allow-listed routes, bearer
auth, `/v1/models`, health endpoints, no catch-all), and the `serve`
command (Unix/TCP listeners, signals, graceful shutdown).

Phase 2 adds multi-backend routing and resilience (PLAN §93): per-model
strategies (single, round-robin, least-inflight) with live admission
load; passive backend health
with exponential cooldowns; a bounded pre-stream retry/fallback budget
(`retry.max_attempts`, jittered exponential backoff, immediate fallback
to untried replicas, no retry after any byte reaches the client); and
distinct timeout classes (dial vs. header vs. total) so only PLAN §23
retry candidates are retried.

Phase 3a adds request-rate and concurrency limiting (PLAN §32-35):
bounded per-key and global RPS limiters with burst, plus global and
per-backend in-flight concurrency caps admitted before forwarding.

Phase 3b adds token accounting and quotas (PLAN §36-44):
`internal/accounting` (backend-reported usage parsing, bounded JSONL
writer with drop-and-alert overflow, fixed UTC per-key token windows,
startup replay, per-key report), the generative output cap (reject over
cap, inject cap when absent, never raise a client limit), stream-usage
injection with synthetic-chunk swallow, conservative unknown-usage
reservation, the `mellomting usage report` CLI, and
`docs/COMPATIBILITY.md`.

Phase 3c adds the operator's view of live traffic (PLAN §43):
`internal/inflight` is the registry of requests currently being served,
updated by the proxy as each moves through reading, routing, queued,
waiting, streaming and sending; `internal/adminapi` publishes it as JSON
on `server.admin_socket`, a 0600 Unix socket bound before the sandbox and
deliberately off the ingress; `mellomting top` renders it. The completed
`request` log line is the matching access log. The socket defaults to
`config.DefaultAdminSocket` when unset (a warning, not a failure, when its
directory is missing or not writable); with it disabled or given up the
registry is not created and nothing is tracked.
`internal/stats` adds the per-second window behind `GET /stats` (throughput,
refusals by limit, gauges), `internal/backendmetrics` reads vLLM, SGLang,
llama.cpp and Ollama load reports (agents relay theirs on demand), `internal/usagehist`
reads the accounting log for the Usage view, and `internal/topview` is the
interactive viewer (`term` beneath it, `sim` for `--simulate` and golden
frames).

Phase 4 adds Landlock hardening (PLAN §95): `internal/landlock` builds
the minimal post-startup policy from config (users-file read, accounting
write, backend TCP connect ports, resolver configuration read only when a
backend is named by hostname; everything else denied), enforces it
strictly on all runtime threads (ABI 8+ TSYNC path) only after all
startup FDs are settled and before the listener accepts (PLAN §57);
`security.landlock.mode: required` fails closed, `best-effort` (the
default) warns and continues — never a partial policy. `internal/sandbox` holds the
platform-neutral policy both backends enforce; on macOS `internal/seatbelt`
renders it as an SBPL profile governed by `security.seatbelt.mode`
(PLAN §53.1-53.2). Both default to best-effort. MPTCP is explicitly disabled on every
listener/dialer it owns (PLAN §61). `deploy/mellomting.service` ships the
hardened systemd unit (PLAN §64). `mellomting install --systemd` (via
`internal/systemd`, assets embedded byte-identical to `deploy/`) provisions
the service end-to-end: system user, config/log/state/run dirs, the unit,
logrotate, and — when no config exists — a **commented scaffold** at
`/etc/mellomting/config.yaml` (0640 root:mellomting). The scaffold is
deliberately invalid until `backends:`/`models:` are filled in (it is not a
default config; serve stays fail-closed), and an existing config.yaml is
never rewritten; secrets (pepper, users file) remain operator-authored.

Phase 6 adds static TLS (PLAN §97, §67): `internal/tlsconfig` loads the
configured certificate/key before the sandbox is applied (PLAN §57 step 9),
enforces a TLS 1.2 minimum, and the TCP ingress listener is wrapped with
`tls.NewListener` before Landlock enforcement; certificate reload requires a
process restart in v1.

Agent backends (PLAN §104): `internal/agent` holds both
sides. The edge's `Registry` takes over connections upgraded on
`/v1/agent/attach`, speaks reversed prior-knowledge HTTP/2 to the agent,
registers the models it advertises under the agent key's namespace in a
dynamic routing table, and detaches on disconnect, keepalive failure or
key change. The other end is `serve` with an `attach` section (written
by `init --edge`) and nothing else to serve: it relays the edge's
allow-listed routes to its local servers and recovers from backend,
edge and network failures by itself. Neither side needs root: run as a
user, `init` writes to the XDG config and state directories, every command
finds that configuration without `--config-dir` (PLAN §77a.1), and on macOS
`install --launchd` (`internal/launchd`) runs `serve` as a LaunchAgent.
Attached backends are marked
untrusted: the proxy bounds their usage claims and response headers. `mellomting
top` lists attachments from the admin socket.

ACME (PLAN §68): `internal/acme` obtains and renews one certificate for
each of `server.hosts` (up to 10) over HTTP-01 with acmez's `acme`
package, behind a host-pinned, rate-limited CA client, one order at a time, under persisted backoff and
order ceilings that a restart never resets. `serve` binds `:80` for a
handler that has no API route, then drops `CAP_NET_BIND_SERVICE` (which
the unit grants every serve; without ACME it is dropped the same way
once the ingress is bound) from every thread before the sandbox, which gains
`storage_dir` and the CA's port. A cgo build refuses `tls.acme` on Linux.
`mellomting acme retry` clears a backoff over the admin socket; `top
--once` shows certificate state. `/robots.txt` and the optional
`server.root` answer on any ingress, ACME or not.

Shelved beyond the first release: the qualifier framework (PLAN §96). It
has no key in the source schema, so a configuration naming it is refused by
the strict decoder as an unknown field — that rejection is the whole
mechanism, and there is no separate runtime check to keep in step with it.

Session affinity (PLAN §20, `docs/SESSION_AFFINITY.md`): a
`least-inflight` model places each request by the client's session ID
(`prompt_cache_key` or a session header) with keyed rendezvous hashing,
spilling to the next replica when the first has no free slot. Attached
agents send a seeded instance ID so their sessions survive a reattach, and
receive an opaque per-session token for spreading over several servers
later. `routing.session_affinity: false` turns it off.

Remaining deferred work (later phases): defence-in-depth review (PLAN §98). (The §30 SIGHUP users-file reload is
implemented, and applies under every sandbox mode: the policy grants the
users file's directory, not the inode a key mutation renames away.)

The SystemOne decision endpoint (`docs/SYSTEMONE_PLAN.md`, PLAN §11.4) is
implemented: relay-by-default, the string-shaped backend diagnostic, the
`decision` model type with its per-server timeout and metrics defaults,
allow-list type gating (attached models, which have no type, reach every
route, `/v1/systemone` included), and the `POST /v1/systemone` route.
The live check against the Clef wrapper (step 7) is still to be run.
