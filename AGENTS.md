# AGENTS.md

Guidance for AI coding agents (and humans) working in this repository.

## What this project is

Mellomting is a small, security-conscious, OpenAI-compatible LLM proxy and
multiplexer written in Go. It authenticates clients with opaque bearer keys,
applies per-key policy and rate limits, routes public model names to
inference servers (vLLM, SGLang, llama.cpp, Ollama) that are configured or
that attach themselves through another Mellomting configured with `attach`
(PLAN §104), streams SSE responses correctly, accounts token usage into
JSONL, and confines itself after startup with Landlock, or Seatbelt on
macOS.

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

- The security invariants (PLAN §4) are non-negotiable. Never weaken a
  security requirement merely to make a test pass.
- Respect the explicit non-goals (PLAN §3): no web UI, no HTTP management
  API, no OAuth/OIDC, no PostgreSQL/Redis, no plugins, no database server,
  no billing (token quotas are abuse control, PLAN §39), no telemetry of
  any kind (PLAN §90).
- Fix defects that exist; do not add hardening against a threat
  `THREAT_MODEL.md` does not name. A hostile ACME CA is outside it.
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
- The sandbox is applied only after every startup FD is settled and before
  the listener accepts (PLAN §57), to all Go runtime threads, and never as
  a partial policy. Anything that needs a file, a device or a child process
  is opened or started before it. MPTCP is explicitly disabled on every
  listener/dialer (PLAN §61).
- Attached connectors are untrusted: the proxy bounds their usage claims,
  response headers and anything else they report.
- Never return Go stack traces, filesystem paths, backend hostnames, or
  backend secrets in client-facing errors; use OpenAI-shaped JSON errors
  (PLAN §72).

## Repository layout

```text
cmd/mellomting/    entry point + CLI subcommands
internal/          all implementation packages (no public pkg/)
integration/       journeys against the built binary, behind the
                   `integration` and `acme` build tags
deploy/            systemd unit, logrotate, example config, nfpm and
                   Debian packaging
scripts/           make_deploy_deb.sh: development deploy of the deb to
                   the hosts in a gitignored hosts.txt
docs/PLAN.md       design spec (working document)
contrib/           coding agent integrations: opencode plugin, pi
                   extension (installed with pi install, edges added
                   with /mellomting), maki Lua plugin, and the
                   opencode/maki/Codex installer (JavaScript, no dependencies;
                   the root package.json makes the repo installable;
                   node --test contrib/, Lua tests need lua on PATH)
```

`deploy/mellomting.service` and `deploy/mellomting.logrotate` are copies of
the assets embedded in `internal/systemd`; a test fails when they differ,
so edit both.

## Build, test, quality gates

`make check` is the gate: gofmt, build, vet (also with `-tags integration`),
`go test ./...`, `go test -race ./...`, and staticcheck and govulncheck
when installed. CI (`.github/workflows/ci.yml`) runs the same on Linux,
plus Landlock acceptance, the capability drop, the integration journeys,
a darwin vet and test, and the cross-compile.

- macOS passing is not Linux passing. `go test -race` needs cgo, and a cgo
  build on Linux refuses `tls.acme` (`acmeRefusedForCgo` in
  `cmd/mellomting/serve_acme.go`), so under CI's race run `prepareACME`
  fails before the code a test means to reach. A test of an ACME path sets
  `acmeRefusedForCgo` itself, as `serve_acme_test.go` does.
- Many packages' tests bind loopback sockets (`httptest`, `net.Listen`).
  Inside a sandbox that denies it they fail with `bind: operation not
  permitted`; that is the environment, not a regression. Run the tests
  that need no socket there and say which packages were left unrun.
- staticcheck is run for `GOOS=linux`. SA4023 under `GOOS=darwin` at
  `serve.go` is a known non-issue: `landlock.Apply` must fail closed on
  non-Linux (PLAN §7), so its nil-check is intentionally always-true there.
- Seatbelt enforcement (`internal/seatbelt`) is only exercised on macOS,
  and only outside another sandbox — a process that is already confined may
  not apply a second profile. `TestApplyEnforces` skips there; run it with
  `MELLOMTING_SEATBELT_STRICT=1` to turn that skip into a failure.
  `TestGeneratedProfileCompiles` compiles the profile the daemon would
  apply, which works even where applying is refused.
- `internal/topview` compares frames with `testdata/*.golden`. After a
  change to the view, run `go test ./internal/topview/ -run TestGolden
  -update` and read the diff before committing it.
- Security-critical behaviour must have automated tests; fuzz the parser
  targets listed in PLAN §80 with arbitrary bytes.
- Do not disable security limits to make benchmarks or tests pass.
- Release builds: `CGO_ENABLED=0`, `-trimpath`, version/commit embedded
  (PLAN §89); targets are `RELEASE_BINARIES` in the Makefile.

## Conventions

- Prefer the Go standard library. Allowed dependencies are those justified in
  PLAN §88 (`gopkg.in/yaml.v3`, `github.com/landlock-lsm/go-landlock`,
  `golang.org/x/sys`, `github.com/mholt/acmez/v3` for its `acme` package
  only). Every new dependency needs a documented reason; pin Landlock and
  acmez to reviewed releases.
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
- No emoji, and no attribution or generated-by trailers in commit messages,
  `Co-Authored-By` included, whatever the tool's default.
- Do not restate a value that lives in code or config; it will drift. Point at
  the source instead.
- Delete dead code rather than commenting it out; git has the history.
- Commit messages: imperative mood, lower case subject, say what changed and
  why it was needed.
- When editing existing prose, match the surrounding density. Do not rewrite a
  terse file into a verbose one as a side effect of touching it.

## Where things are

PLAN's phases (§91–98) are implemented, with two exceptions. The qualifier
framework (§96) is shelved: it has no key in the source schema, so the
strict decoder refuses a configuration naming it as an unknown field, and
that rejection is the whole mechanism. The defence-in-depth review (§98) is
still to do, as is the live check of `/v1/systemone` against the Clef
wrapper (`docs/SYSTEMONE_PLAN.md` step 7).

Each package's doc comment says what it does; this is which package to
open, and what is not obvious from there.

- Request path: `httpapi` (allow-listed routes, bearer auth, no catch-all)
  → `limiter` → `proxy` (shallow parse, model rewrite, SSE, output cap,
  usage injection, retry before the first byte) → `routing` (strategies,
  passive health) → `backend` (bounded upstream client, header
  sanitation, admission queues). `apierr` is the client-facing error shape.
- Routing: session affinity over least-inflight by keyed rendezvous hashing
  (`docs/SESSION_AFFINITY.md`); the `decision` model type gates
  `/v1/systemone` (PLAN §11.4), and attached models, which have no type,
  reach every route.
- Keys and config: `config` (strict loader), `auth` (key store, HMAC,
  offline `key` CLI), `securefile`. SIGHUP reloads the users file under
  every sandbox mode because the policy grants its directory, not the
  inode a key mutation renames away (PLAN §30).
- Accounting: `accounting` (usage parsing, bounded JSONL writer, per-key
  token windows, startup replay), `usagehist` (reads the log back).
- Sandbox: `sandbox` holds the platform-neutral policy; `landlock` and
  `seatbelt` enforce it, each `best-effort` by default and failing closed
  when `required`.
- TLS: `tlsconfig` (static certificate, loaded before the sandbox; reload
  is a restart) and `acme` (PLAN §68: HTTP-01 per `server.hosts`, with
  backoff and order ceilings persisted so a restart never resets them).
  `serve` drops `CAP_NET_BIND_SERVICE` from every thread once its ports are
  bound, which is why a cgo build on Linux refuses `tls.acme`.
- Connectors (PLAN §104): `connector` holds both sides. The edge's `Registry`
  takes over connections upgraded on `/v1/agent/attach`, speaks reversed
  prior-knowledge HTTP/2, and registers the advertised models under the
  connector key's namespace. The other end is `serve` with an `attach`
  section. The connector sends a hashed machine ID so `top` groups host >
  server > model, and its host's GPUs from an `nvidia-smi` child
  (`connector/gpu.go`) started before the sandbox and not restarted if it
  exits; the unit's `PrivateDevices=no` exists for that child.
  Connectors were agents before: the wire names (`/v1/agent/*`,
  `mellomting-agent/1`), the session-token label and the `agent-instance`
  state file keep that name, and `agents:` and a key's `agent:` still load.
- Operator's view (PLAN §43): `inflight` (registry of live requests),
  `stats`, `backendmetrics` (engine load reports), `modelinfo` (context
  window and the like, asked of the server), `adminapi` (JSON on
  `server.admin_socket`, a 0600 Unix socket bound before the sandbox and
  deliberately off the ingress), `topview` (`mellomting top`; `term`
  beneath it, `sim` behind `--simulate`).
- Setup: `init` writes a configuration, to the XDG directories when not
  root (PLAN §77a), for a proxy, for a connector (`--edge`) or for an edge
  that serves connectors alone (`--connectors`); `discovery` finds the servers'
  models. `install --systemd` (`systemd`) and `install --launchd`
  (`launchd`) provision the service. The scaffold `install` writes at
  `/etc/mellomting/config.yaml` is deliberately invalid until filled in,
  so `serve` stays fail-closed, and an existing config is never rewritten.

### `mellomting top`

- The screen holds still: rows do not move with traffic and a figure does
  not change width as it changes. Hence decaying averages for token rates
  and whole numbers for token and byte rates.
- Design for one host, one server, one model first; that is most
  deployments.
- Table columns are sized by content (`col` in `rows.go`, `layoutFor` in
  `frame.go`): which grow, which are dropped first on a narrow terminal,
  and where a rule separates groups are properties of the column.
- Every window and word a page uses without explaining it is in
  `help.go`.
