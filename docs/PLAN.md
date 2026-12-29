# Mellomting design specification

**Plan revision:** 2  
**Research baseline:** 2026-08-19  
**Primary deployment:** one Linux host, multiple local vLLM servers, coding agents as clients.

---

## 0. Implementation requirements

**MUST**, **MUST NOT**, **SHOULD**, **SHOULD NOT**, and **MAY** have their
RFC 2119 meanings.

- Implement the phases in order.
- Do not introduce a web UI, database server, plugin system, or management HTTP API.
- Keep dependencies small and justified.
- Prefer standard-library Go.
- Do not weaken a security requirement merely to make a test pass.
- Security-sensitive behaviour MUST have automated tests.
- Unknown OpenAI/vLLM request fields SHOULD pass through rather than being rejected.
- The proxy MUST fail closed for authentication, authorization, malformed configuration, and required sandbox setup.
- When this plan gives a concrete default, use it unless testing shows it is impractical.
- If an upstream API has changed since this document was written, preserve the architectural/security intent and update `COMPATIBILITY.md`.

---

# 1. Product definition

Mellomting provides one endpoint in front of multiple LLM inference servers:

```text
                    clients
          Codex / OpenCode / Aider / SDKs
                       |
                       | OpenAI-compatible HTTP API
                       v
              +------------------+
              |    Mellomting    |
              |------------------|
              | authentication   |
              | model ACLs       |
              | rate limiting    |
              | routing/fallback |
              | token accounting |
              | optional guards  |
              | Landlock         |
              +----+--------+----+
                   |        |
                   v        v
             vLLM :8001  vLLM :8002
               model A      model B
```

The core deployment benefit is:

```text
one Go binary
one YAML config
one YAML API-key file
zero database servers
zero application control plane
```

The default interface exposed to clients should be something such as:

```text
http://127.0.0.1:8080/v1
```

or preferably, when used behind nginx/Caddy:

```text
unix:/run/mellomting/mellomting.sock
```

Clients choose a public model name:

```json
{
  "model": "qwen-coder",
  "messages": [...]
}
```

Mellomting decides that `qwen-coder` should be served by, for example:

```text
http://127.0.0.1:8001
```

and may rewrite the model field to the model name expected by that vLLM process.

---

# 2. Design goals

## 2.1 Primary goals

Mellomting MUST be:

- easy to deploy;
- easy to audit;
- suitable for local/self-hosted LLMs;
- suitable for coding agents;
- compatible with vLLM's OpenAI-compatible API;
- secure by default;
- streaming-first;
- usable without Docker;
- usable without a reverse proxy;
- especially well suited to operation behind a reverse proxy;
- capable of routing several public model names to different local backends;
- capable of using multiple equivalent backends for one public model;
- capable of per-key request and token accounting;
- capable of per-key model ACLs and rate limits;
- capable of post-start Landlock confinement.

## 2.2 Philosophy

Keep the router small enough for an operator to audit its security boundary.

---

# 3. Explicit non-goals

The initial product MUST NOT contain:

- a web dashboard;
- an HTTP management API (the connector attach path, §104, is not one: it
  carries inference traffic only and changes nothing; nor is the admin
  socket's `POST /acme/retry`, §43.2, which is off the ingress and only
  clears an ACME backoff schedule);
- browser login/session handling;
- OAuth/OIDC;
- PostgreSQL;
- Redis;
- arbitrary plugins;
- dynamic Go plugin loading;
- embedded JavaScript/Python/Lua;
- MCP execution;
- tool execution;
- shell execution;
- arbitrary URL fetching;
- web browsing;
- vector databases;
- semantic caches;
- prompt-management systems;
- connector execution (unrelated to §104's connector backends, which execute
  nothing);
- billing or payment processing;
- organizations/teams/customer hierarchies;
- Kubernetes-specific control-plane logic;
- dynamic LoRA management;
- arbitrary reverse-proxying of backend paths.

Cost accounting is also out of scope initially. Track tokens, requests, errors, and latency; do not build a pricing database.

---

# 4. Security invariants

These are non-negotiable project invariants.

1. Anonymous inference is **disabled by default**.
2. There is **no network-reachable administration interface**.
3. Client API keys are **never stored plaintext**.
4. Client API keys are **never logged**.
5. Prompts and responses are **never persisted by default**.
6. Backend credentials are **never returned to clients**.
7. Backend URLs are **never controlled by client input**.
8. Client requests can only reach an explicit allow-list of inference paths.
9. There is **no generic catch-all reverse proxy route**.
10. Request bodies are bounded.
11. Response event sizes are bounded.
12. Concurrent requests are bounded.
13. Backend queues are bounded.
14. Retry counts are bounded.
15. Accounting queues are bounded.
16. A streamed request is never retried after response bytes have been emitted.
17. A required Landlock policy may never silently degrade to no sandbox.
18. Landlock MUST be applied to **all Go runtime threads**, not only the calling OS thread.
19. Multipath TCP MUST be explicitly disabled where Landlock TCP restrictions are relied upon.
20. Config reload must never widen the active Landlock sandbox.
21. A client may not bypass a public model ACL using a backend model name.
22. Unknown response IDs must never be broadcast to multiple backends to discover their owner.
23. Remote qualifier models may not receive prompt contents without explicit
    configuration. (Forward-looking: qualifiers are shelved for v1 and the
    source schema has no `qualifiers` key, so nothing in the running daemon
    can reach a qualifier. See §96.)
24. Mellomting emits no product telemetry unless a future operator explicitly configures it.

---

# 5. Threat model

## 5.1 Threats Mellomting should directly address

Assume that clients may intentionally attempt:

- bearer-token brute force;
- API-key enumeration;
- malformed HTTP;
- malformed JSON;
- oversized request bodies;
- huge request headers;
- duplicate or confusing model fields;
- slowloris behaviour;
- connection exhaustion;
- request floods;
- long-running stream exhaustion;
- backend queue exhaustion;
- excessive output requests;
- retry amplification;
- malformed SSE;
- response-size attacks;
- log injection;
- cross-key response-ID access;
- attempts to reach backend administrative endpoints;
- attempts to smuggle backend authentication headers;
- attempts to bypass model ACLs;
- attempts to exploit the optional qualifier.

Also assume Mellomting itself may eventually contain an exploitable bug. Landlock and host hardening exist specifically to reduce post-compromise impact.

## 5.2 What Landlock does not solve

Landlock is defence in depth, not a magical RCE fix.

If Mellomting is compromised, an attacker may still be able to misuse resources Mellomting is intentionally allowed to access, including:

- already-open files;
- the accounting file descriptor;
- configured backend ports;
- backend credentials already present in process memory;
- the qualifier backend;
- any remote destination permitted by external network policy.

Therefore:

- local inference backends SHOULD expose only inference functionality that is actually required;
- dangerous vLLM development/admin functionality SHOULD remain disabled;
- local backends SHOULD run as different unprivileged users;
- destination-address restrictions SHOULD complement Landlock;
- remote provider credentials substantially increase post-compromise impact.

## 5.3 Out of scope

Mellomting cannot by itself protect against:

- kernel compromise;
- host root compromise;
- malicious host administrators;
- malicious model server code;
- physical attacks;
- volumetric upstream DDoS;
- compromise of the TLS terminator in front of Mellomting.

---

# 6. Recommended deployment architecture

The preferred hardened deployment is:

```text
                         Linux host
+----------------------------------------------------------------+
|                                                                |
|  Internet/LAN/VPN                                              |
|       |                                                        |
|       v                                                        |
|  nginx or Caddy :443                                           |
|       |                                                        |
|       | Unix domain socket                                     |
|       v                                                        |
|  /run/mellomting/mellomting.sock                               |
|       |                                                        |
|       v                                                        |
|  Mellomting (UID mellomting / group mellomting)               |
|       |                                                        |
|       +------------------+-------------------+                  |
|       |                  |                   |                  |
|       v                  v                   v                  |
|  127.0.0.1:8001     127.0.0.1:8002      127.0.0.1:8100        |
|    vLLM A              vLLM B          optional qualifier      |
|                                                                |
|  Mellomting:                                                   |
|    no capabilities                                             |
|    Landlock after startup                                      |
|    systemd hardening                                           |
|    localhost-only backend network                              |
|                                                                |
+----------------------------------------------------------------+
```

The reverse proxy should normally do:

- public TLS;
- optional client-IP connection limiting;
- network ACLs;
- HTTP access policy unrelated to LLM identities.

Mellomting should do:

- LLM API authentication;
- per-key authorization;
- model routing;
- LLM-aware limits;
- inference accounting;
- optional qualification.

This keeps responsibilities clean.

---

# 7. Binary and process model

Executable name:

```text
mellomting
```

Command surface:

```text
mellomting init
mellomting serve
mellomting install
mellomting key create|list|enable|disable|revoke
mellomting config check|show-effective|upgrade
mellomting usage report
mellomting sandbox check
mellomting version
```

`mellomting install [--systemd | --launchd]` is the sole installation command
shape; a top-level `--install` alias MUST NOT exist. Without `--prefix`, root
installs under `/usr/local` and anyone else under `~/.local`. `mellomting init` is the
initialization shortcut for a local deployment. Use `--backend` for a direct backend or
`--connectors` for an edge that accepts attachments. Every command MUST support focused `--help`.

The daemon should be a single process.

Do not fork workers.

Prefer:

```text
CGO_ENABLED=0
```

for release binaries.

Primary platforms:

```text
linux/amd64
linux/arm64
```

Landlock is Linux-specific. Non-Linux builds MAY exist for development but MUST clearly report that Landlock is unavailable.

---

# 8. Network listeners

## 8.1 Default listener

Default to a Unix socket when a path is configured by the package/service installation:

```yaml
server:
  listen: /run/mellomting/mellomting.sock
```

For standalone/manual use:

```yaml
server:
  listen: 127.0.0.1:8080
```

`listen` is one line or the mapping `{network, address, mode}`: a value
starting with `/` is a Unix socket at the default mode, anything else a TCP
`host:port`. IPv6 is quoted, since an unquoted `[::1]:8080` is a YAML
sequence. The mapping stays for a socket mode other than the default.

## 8.2 Unsafe TCP exposure protection

If Mellomting is configured to listen on a non-loopback TCP address with TLS disabled, startup MUST fail unless the operator explicitly sets something equivalent to:

```yaml
server:
  allow_plaintext_non_loopback: true
```

The startup log MUST clearly warn about this mode.

## 8.3 Unix socket safety

When creating a pathname Unix socket:

- use a restrictive umask;
- refuse to unlink a symlink;
- refuse to unlink an existing non-socket file;
- validate ownership where practical;
- set configured socket mode after bind;
- prefer a systemd `RuntimeDirectory=mellomting`.

---

# 9. HTTP server implementation

Use Go's `net/http` server.

Do **not** embed the entire Caddy server in the core daemon.

Reasons:

- lower dependency count;
- smaller attack surface;
- explicit listener/dialer ownership;
- easier Landlock reasoning;
- easier MPTCP control;
- easier protocol fuzzing.

Native ACME (§68) uses the `acme` package of acmez (§88), not a server.

## 9.1 HTTP limits

Suggested initial defaults:

```yaml
server:
  max_header_bytes: 32768
  max_body_bytes: 16777216
  max_response_bytes: 67108864

  read_header_timeout: 5s
  read_body_timeout: 60s
  idle_timeout: 120s
  stream_idle_timeout: 120s
  stream_write_timeout: 30s

  max_inflight_requests: 64
  max_buffered_request_bytes: 67108864
```

All limits MUST be configurable but MUST have finite defaults.

`max_response_bytes` bounds the total response in both modes (FIX-12):
the buffered path (non-stream and error upstream bodies) and the live SSE
pump's cumulative emitted bytes. A backend streaming small events forever
is therefore cut off at the same cap as an over-large buffered response,
with a `backend_stream_error` stream class; `stream_idle_timeout` remains
the per-event idle bound in addition.

Do not use a normal short global `WriteTimeout` that breaks long LLM streams. Instead use a per-write/per-stream idle policy.

`max_connections` bounds accepted connections. At the cap a new
connection displaces the longest-idle keep-alive connection and is refused
only when none is idle, so idle sockets cannot hold every slot. One source
(an IPv4 address or IPv6 /64) may hold an eighth of the cap, but at least
16 and at most the cap; trusted proxies and a Unix socket are exempt. The
per-source count includes in-flight requests and SSE streams, not only
idle sockets: only a connector attach hijacks its connection and stops
counting. A source at its own cap displaces its own longest-idle
connection, and is refused only when none of its connections is idle.

## 9.2 Request compression

MVP behaviour:

- accept `Content-Encoding: identity`;
- reject compressed request bodies.

This avoids decompression bombs and unnecessary parser complexity.

Mellomting SHOULD request uncompressed backend responses when it must parse them for accounting.

---

# 10. Request processing pipeline

The pipeline ordering matters.

```text
TCP/Unix admission
        |
HTTP header limits/timeouts
        |
pre-auth source limiter
        |
authenticate API key
        |
global + per-key concurrency admission
        |
bounded body acquisition
        |
parse endpoint envelope
        |
endpoint authorization
        |
model lookup + model ACL
        |
request policy / output cap
        |
token-quota admission
        |
optional input qualifier
        |
Responses affinity lookup
        |
backend selection
        |
backend concurrency/queue
        |
forward request
        |
stream/parse response
        |
optional output qualifier
        |
usage settlement
        |
accounting record
```

Authentication MUST happen before reading a potentially large body.

---

# 11. OpenAI-compatible API scope

## 11.1 MVP endpoints

MUST support:

```text
GET  /v1/models
POST /v1/chat/completions
POST /v1/messages
POST /v1/messages/count_tokens
POST /v1/completions
POST /v1/responses
GET  /v1/responses/{response_id}
POST /v1/responses/{response_id}/cancel
POST /v1/embeddings
POST /v1/systemone
```

The Responses retrieve/cancel endpoints matter because current vLLM supports stateful Responses API operations.

Anthropic Messages uses native pass-through to generation backends.
Both routes MUST enforce model access and request limits. Only
`/v1/messages` generates tokens. The count route MUST reject streaming
and MUST NOT charge the estimate against the key's quota.

## 11.2 Later endpoints

Consider after the core is stable:

```text
POST /v1/chat/completions/batch
POST /v1/audio/transcriptions
POST /v1/audio/translations
POST /v1/rerank
```

## 11.3 No catch-all proxy

This is critical.

Mellomting MUST return 404 for unimplemented paths.

It MUST NOT forward arbitrary paths to vLLM.

For example, a client must never be able to reach backend endpoints such as:

```text
/metrics
/start_profile
/stop_profile
/v1/load_lora_adapter
/v1/unload_lora_adapter
/docs
```

merely because the backend happens to expose them.

The daemon reading a server's `/metrics` (or Ollama's `/api/ps`) itself,
for `mellomting top` (§43.2), is not forwarding: no client request reaches
those paths, and nothing read there is returned to a client.

Two exact paths answer on every ingress before admission, rate limiting and
authentication, `GET`/`HEAD` only (other methods 405), and reveal nothing
about backends or keys (§69):

- `/robots.txt`: a fixed body that disallows everything.
- `/`, only when `server.root` is set: a 302 to the configured URL, or the
  configured text as `text/plain`. Both send `X-Content-Type-Options:
  nosniff` and `Cache-Control: no-store`. Nothing from the request reaches
  the answer, so it cannot become an open redirect. Unset, `/` meets
  authentication like any other path: 401 without a valid key, 404 with one.

They are independent of TLS and ACME. With `tls.acme`, the port-80 listener
(§68) is a separate `http.Server` with its own handler, so no ingress route
is reachable over plain HTTP.

## 11.4 Decision endpoint

`POST /v1/systemone` serves models of `type: decision`, a third model type
beside `generation` and `embedding`. It cannot be discovered — a decision
server exposes no `/v1/models` — so the type comes from configuration. A
decision model takes no `policy.max_output_tokens`: it has no generative
output to cap.

Three rules:

- One explicit route. The path joins the §11.1 allow-list; other methods
  get a 405 naming POST, and nothing under the path is routed (§11.3).
- Type gating is an allow-list. Each operation names the one model type it
  serves, and a model of any other type is refused with 400
  `model_type_mismatch`. A type added later is refused everywhere until an
  operation names it, which fails closed. An attached model (§104) has no
  type, since its server's model list does not say whether it embeds or
  decides; it reaches every operation, this one included, and its server
  refuses what it does not serve (SYSTEMONE_PLAN §D13).
- The body is forwarded with nothing added. The server rejects any key it
  does not know, so Mellomting rewrites only `model` (to `upstream_model`)
  and adds nothing: no output cap, no stream-usage injection, and
  `"stream": true` is refused locally with 400 before anything is
  forwarded. A key the server rejects, such as `"stream": false`, is
  forwarded; the rejection reaches the client through the §43 relay.

Decision calls are accounted under `endpoint: "systemone"`. The server's
usage shape (`input_tokens`, `output_tokens: 0`) is the Responses shape, and
input tokens count against the key's quota. A server whose models are all
`type: decision` takes decision timeouts — 30s request, 30s header — in
place of the generation ones; CONFIGURATION.md has the table.

---

# 12. Compatibility strategy: shallow parse, broad pass-through

Mellomting should understand only what it needs for routing and policy.

For JSON inference requests, decode the top-level object into something equivalent to:

```go
map[string]json.RawMessage
```

Inspect only fields such as:

```text
model
stream
stream_options
previous_response_id
max_tokens
max_completion_tokens
max_output_tokens
```

Unknown fields MUST be retained and forwarded.

This is important for:

- tool calling;
- structured output;
- reasoning fields;
- new OpenAI fields;
- vLLM-specific extensions;
- coding-agent-specific parameters.

Do not use strict endpoint structs that accidentally discard new fields.

## 12.1 Bounded buffering

Because the model field is in the JSON body, Mellomting needs to inspect the request before routing it.

MVP may buffer one bounded JSON object, but aggregate memory MUST also be bounded.

Use a process-wide weighted byte budget.

If `Content-Length` is known:

```text
reserve approximately the required body memory before reading
```

If it is unknown:

```text
reserve a conservative amount and enforce the hard body limit while reading
```

Account for peak memory caused by decode + re-encode.

A request that cannot acquire memory budget quickly should receive a bounded overload error rather than wait indefinitely.

---

# 13. Model aliases

The operator-facing configuration is backend-oriented. Operators name the
inference servers and the public models routed to them; Mellomting normalizes
this into the internal backend/model routing representation. Synthetic
internal backend names never appear in operator-facing configuration.

Example:

```yaml
backends:
  local-a:
    url: http://127.0.0.1:8000
  local-b:
    url: http://127.0.0.1:8010

models:
  qwen-coder:
    type: generation
    strategy: least-inflight
    backends: [local-a, local-b]

    policy:
      max_output_tokens: 32768
```

Clients see only:

```text
qwen-coder
```

Backend A may require:

```text
Qwen/Qwen3-Coder-...
```

Backend B may use another served name. The public model map key is the public
name; `upstream_model` selects the ID sent upstream (defaults to the public
map key).

Mellomting rewrites the outbound `model` field.

Client-supplied model names MUST match configured public model names exactly.

Do not permit implicit:

```text
provider/model
backend/model
```

syntax that bypasses ACLs.

The development-era backend entry with `base_url` and per-entry
`upstream_model` remains invalid.

---

# 14. `/v1/models`

Mellomting synthesizes `/v1/models`.

The response MUST be filtered by the authenticated key's model ACL.

A key that can access:

```text
qwen-coder
embedding-small
```

must not discover other configured models.

The list should contain stable OpenAI-like model objects with at least:

```text
id
object
created
owned_by
```

`owned_by` may be:

```text
mellomting
```

Do not expose backend URLs or backend implementation names.

---

# 15. Backend configuration

A backend is an OpenAI-compatible inference server. The operator-facing source
configuration names servers and public models; the loader normalizes the
backend-oriented form into the internal backend/model representation before
strict validation. The source schema is the sole accepted schema.

Backend fields:

```yaml
backends:
  NAME:
    url: URL                     # literal IPv4/IPv6 with explicit port
    namespace: lab               # optional for live discovery; default "*"
    api_key_file: PATH           # optional; not accepted by init
    relay_upstream_errors: BOOL  # optional, default true (§43)
    max_concurrency: N           # optional, default 8 (§22)
    queue_size: N                # optional, default 32 (§22)
    queue_timeout: DURATION      # optional, default 120s (§22)
    request_timeout: DURATION    # optional, default 30m; 30s on a
                                 # decision-only server (SYSTEMONE_PLAN §D14)
```

A server with no explicit model references MUST discover its routes from
its own bounded model list at startup and periodically during service.
Names follow connector namespace rules (§104). Servers in the same
namespace MAY serve replicas of the same name. Explicit models take
precedence. Servers named in explicit model mappings serve only those
mappings. A valid empty list withdraws the server's discovered routes;
a failed read retains the previous list. An authenticated model listing MAY
trigger a shared background poll after a cooldown. The response MUST use
the requesting key’s model ACL.

Model fields:

```yaml
models:
  PUBLIC_NAME:
    type: generation         # optional, default generation; also
                             # embedding, decision (§11.4)
    backends: [BACKEND_NAME]
    upstream_model: ID       # optional, default public map key
    strategy: least-inflight # optional; single when one server,
                             # least-inflight when several
    policy:                  # optional
      max_output_tokens: 32768
```

Internal backend names are generated deterministically by D12 and are never
exposed to operators.

## 15.1 Backend URL validation

Backend URLs MUST be parsed and validated during startup.

Reject:

- unsupported URL schemes;
- URL fragments;
- userinfo unless explicitly supported;
- unexpected query strings;
- malformed ports;
- paths that make endpoint construction ambiguous;
- hostnames and empty hosts for discovery servers (literal IPv4 or IPv6 with
  explicit port required, D6/D9).

In local-only mode, require literal loopback destinations.

Construct backend endpoint paths from trusted configuration plus an internal endpoint enum. Do not use an attacker-controlled URL or arbitrary `ResolveReference` input.

---

# 16. Backend network modes

Example:

```yaml
security:
  backend_network:
    mode: loopback-only
```

Supported modes:

```text
loopback-only
allowed-cidrs
any
```

Default:

```text
loopback-only
```

## 16.1 `loopback-only`

Allow only:

```text
127.0.0.0/8
::1/128
```

Prefer IP literals rather than DNS names. A DNS name also widens the sandbox
policy to the resolver (§58).

This should be the documented standard deployment.

## 16.2 `allowed-cidrs`

For remote/private inference servers, resolve through a controlled dialer and verify that the selected IP belongs to configured CIDRs.

Revalidate each new connection.

## 16.3 `any`

This weakens post-compromise egress guarantees.

Require an explicit configuration opt-in and emit a startup warning.

---

# 17. Backend authentication

Local vLLM backends may not need credentials.

When credentials are required, support secret files rather than embedding secrets directly in YAML:

```yaml
backends:
  remote-a:
    url: https://192.168.1.5:8443
    api_key_file: /run/credentials/mellomting/provider-a
```

Potential future support:

```text
systemd credentials
environment references
```

but secret-file support is sufficient initially.

Rules:

- read secrets before Landlock;
- close the secret file;
- keep only the required value in memory;
- never log it;
- never forward client `Authorization` or `x-api-key`;
- inject backend authentication from trusted config.

---

# 18. Header policy

Strip hop-by-hop headers.

MUST remove client-controlled authentication/proxy identity headers before forwarding, including at least:

```text
Authorization
Proxy-Authorization
X-Api-Key
Forwarded
X-Forwarded-For
X-Forwarded-Host
X-Forwarded-Proto
```

Backend authentication is then added by Mellomting.

Normal end-to-end headers and client `User-Agent` MAY pass through where safe.
On the two Messages routes also forward `anthropic-version`, `anthropic-beta`
and the literal query `beta=true` used by Claude Code.

Do not forward an arbitrary client `Host`.

## 18.1 Trusted client IPs

Rate limiting by source IP must not blindly trust `X-Forwarded-For`.

Only consume proxy headers when:

- the peer is a configured trusted proxy CIDR; or
- the connection arrives through the explicitly configured Unix reverse-proxy socket.

Otherwise use the socket peer address.

`server.trusted_proxies` is that configuration: a list whose entries are CIDRs,
or the literal `unix` for the peer of a Unix-socket listener, which has no
address of its own — whoever may open the socket is the proxy. It is empty by
default, and an empty list means `X-Forwarded-For` is never read.

From a trusted peer, the client address is the RIGHTMOST entry of the
`X-Forwarded-For` chain that is not itself a trusted proxy. Right-to-left is
what makes it safe: a client may prepend anything it likes, but its forgeries
sit to the left of the entry the trusted proxy appended, so they are never
reached. A chain that breaks — an element that is not an address — falls back
to the socket peer rather than believing what lies beyond the break, and the
number of hops walked is bounded.

The resolved address governs per-source pre-auth rate limiting (§33) and the
address recorded in operator logs and accounting. It never affects
authentication or authorization, which depend on the API key alone, so a
misconfigured `trusted_proxies` cannot grant access.

---

# 19. Routing strategies

Initial strategies:

```text
single
round-robin
least-inflight
```

The weighted variants (weighted round-robin, weighted least-inflight) were
dropped: the source schema lists a model's backends by name with no weight,
so they only ever behaved as their unweighted counterparts. A configuration
naming one is refused with the replacement.

Recommended default for equivalent local model replicas:

```text
least-inflight
```

Do not implement latency-learning/adaptive routing in v1.

---

# 20. Optional stickiness

Coding agents often resend large common prefixes. Stable routing can improve backend prefix-cache reuse.

Later support MAY include:

```yaml
models:
  qwen-coder:
    stickiness:
      mode: api-key
```

or:

```yaml
stickiness:
  mode: header
  header: X-Mellomting-Session
```

Use rendezvous hashing rather than an unbounded session map where possible.

Implemented as session affinity for `least-inflight` models, keyed by the
client's own session ID rather than a configured header
(`docs/SESSION_AFFINITY.md`, `routing.session_affinity`).

Responses API affinity, described below, takes precedence over generic stickiness.

---

# 21. Responses API affinity

The Responses API is not always stateless.

A request can refer to:

```text
previous_response_id
```

and clients can retrieve or cancel an existing response.

If one public model uses several backends, Mellomting MUST remember which backend owns a response.

## 21.1 Affinity record

Maintain a bounded in-memory mapping:

```text
(API key ID, public response ID)
    ->
(public model, backend ID, expiry)
```

Bind response state to the API key that created it.

A different key must not be able to retrieve/cancel/use the response even if it obtains the ID.

## 21.2 Capture

Capture response IDs from:

- non-streaming Responses JSON;
- `response.created` / equivalent streaming events.

## 21.3 Lookup

For:

```text
GET /v1/responses/{id}
POST /v1/responses/{id}/cancel
POST /v1/responses with previous_response_id
```

route to the owning backend.

Unknown IDs:

- if there is one and only one possible backend, MAY be forwarded there;
- if several backends could own the ID, return a controlled 404/409;
- MUST NOT probe all backends.

## 21.4 Bounds

Configure:

```yaml
responses:
  affinity_ttl: 2h
  max_affinity_entries: 10000
```

Use bounded eviction.

Document that proxy restart clears v1 affinity state.

Do not persist this mapping until a concrete need appears.

---

# 22. Backend admission and queues

Each server has one admission, shared by every model routed to it — the
engine's capacity does not grow with the number of public names it serves:

```text
active request semaphore
bounded waiting queue
queue timeout
```

Each is set on the server entry and defaults to:

```yaml
max_concurrency: 8
queue_size: 32
queue_timeout: 120s
```

`max_concurrency` SHOULD approximate what the backend's scheduler runs at
once; the default assumes a continuous-batching inference server, which runs
many sequences concurrently. Forwarding well beyond that adds no throughput:
it moves the wait into the backend's private queue, where `queue_size` does
not bound it and a client disconnect does not drain it.

`header_timeout` MUST be large enough to cover admission and long-context
prefill at the backend, which for a local inference server is tens of
seconds, not the seconds an ordinary HTTP service needs. Whatever queueing
remains — at either end — is charged against it, and a bound sized for an
HTTP service reports a healthy backend as a failure.

If capacity is unavailable:

1. select another eligible backend if routing allows;
2. otherwise return a controlled overload response.

"Unavailable" means admission was refused — the queue is full, or the wait
timed out. A request that takes a queue slot is waiting for the backend it
was already routed to, and does not reconsider the choice while it waits, so
`queue_timeout` bounds how long a routing decision can outlive the conditions
that produced it.

Never create one goroutine per unbounded queued request.

The global request limiter must prevent attackers from filling every backend queue indefinitely.

---

# 23. Retry and fallback semantics

Take the useful Bifrost idea of bounded retries/fallbacks, but make Mellomting conservative.

Default:

```yaml
retry:
  max_attempts: 1
```

That means no retry unless explicitly enabled.

When enabled:

```yaml
retry:
  max_attempts: 2
  initial_backoff: 100ms
  max_backoff: 1s
  jitter: true
```

Retry candidates may include:

- connection failure;
- connection timeout;
- 429;
- 502;
- 503;
- 504.

Do not automatically retry:

- authentication failures;
- client validation errors;
- qualifier blocks;
- client cancellation;
- policy errors;
- arbitrary 4xx;
- a stream after any bytes have reached the client.

Use exponential backoff with jitter.

Total retry attempts across fallback backends MUST have a global bound so a configuration cannot accidentally create multiplicative retry amplification.

---

# 24. Streaming

Mellomting MUST:

- preserve SSE event order;
- flush promptly;
- avoid whole-response buffering;
- notice client disconnects;
- cancel the upstream request promptly;
- enforce a backend stream-idle timeout;
- enforce a client write-idle timeout;
- bound an individual parsed SSE event;
- never retry after output begins.

Do not use `bufio.Scanner` with its default token size.

Implement an SSE parser with an explicit event-size limit.

Unknown SSE fields/events should pass through unchanged.

When a stream fails after its headers, end it with a sanitized error event
in the endpoint's own form, without `[DONE]`: a clean end would pass a
truncated answer off as a complete one. After the stream's own last event
there is nothing to report, and nothing is added.

---

# 25. Authentication

Use opaque bearer keys.

Format (D18):

```text
sk-<username>-<keyid>-<secret>
```

Example:

```text
sk-codex-4f92c16a0b7de831-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```

Properties:

- `username` is `^[a-z][a-z0-9_]{0,31}$` and equals `key create --name`;
- `keyid` is 8 random bytes as 16 lowercase hex characters;
- `secret` is 32 random bytes (256 bits) as 64 lowercase hex characters;
- ID and secret generated independently with `crypto/rand`;
- no additional separator or suffix is accepted.

Accepted headers:

```text
Authorization: Bearer sk-...
```

Optionally, for compatibility:

```text
x-api-key: sk-...
```

Never accept credentials in query parameters.

---

# 26. Key storage

Default users file:

```text
/etc/mellomting/users.yaml
```

Example:

```yaml
version: 1

keys:
  - id: 4f92c16a0b7de831
    name: codex
    secret_hash: "hmac-sha256:BASE64..."
    enabled: true
    expires_at: null

    models:
      - qwen-coder
      - embedding-small

    limits:
      requests_per_second: 4
      burst: 8
      concurrent_requests: 4

      tokens_per_hour: 500000
      tokens_per_day: 5000000
```

The service daemon MUST treat this file as read-only.

Only the offline CLI modifies it.

---

# 27. Key hashing

API keys are high-entropy machine credentials, so expensive password hashing on every inference request is unnecessary.

## 27.1 API-key format

Every generated and accepted client API key MUST have exactly this form (D18):

```text
sk-<username>-<keyid>-<secret>
```

The grammar is strict:

- `username` matches `^[a-z][a-z0-9_]{0,31}$` and equals `key create --name`;
- `keyid` is 8 random bytes encoded as exactly 16 lowercase hexadecimal
  characters;
- `secret` is 32 random bytes (256 bits) encoded as exactly 64 lowercase
  hexadecimal characters;
- no segment is empty and no additional separator or suffix is accepted.

Multiple keys may share a username because `keyid` distinguishes them. Only
this grammar is accepted; oversized inputs are rejected before segment
parsing. ID and secret are generated independently with `crypto/rand`.
Authentication extracts the fixed-format ID, runs the dummy-HMAC path for
unknown IDs, verifies the HMAC of the complete raw key in constant time, and
for a matching hash requires the parsed username to equal the stored key name.

Use:

```text
stored = HMAC-SHA-256(server_pepper, full_api_key)
```

Pepper:

```text
/etc/mellomting/auth.pepper
```

Recommended ownership:

```text
root:mellomting
```

Recommended permissions:

```text
0640
```

Validation:

1. syntactically validate the key;
2. extract key ID;
3. lookup key record;
4. calculate HMAC;
5. compare with `subtle.ConstantTimeCompare`;
6. apply enabled/expiry checks.

For an unknown key ID, perform a dummy HMAC operation to reduce trivial timing differences.

The API-key secret itself is never recoverable from the users file.

---

# 28. Secure configuration-file handling

Configuration files are trusted local inputs, but still parse defensively.

MUST:

- impose a maximum YAML file size;
- use strict known-field decoding for Mellomting configuration;
- reject YAML aliases/anchors if they are not needed;
- reject custom YAML tags;
- detect duplicate logical identifiers;
- reject malformed durations;
- reject negative limits;
- reject unknown backend/model references.

Sensitive files SHOULD be opened without following symlinks where practical.

On Linux, consider a small helper built on `openat2()`/`O_NOFOLLOW` for:

```text
config
users file
pepper
backend secret files
TLS key
```

Do not introduce complicated path traversal logic without tests.

---

# 29. Offline key management

No HTTP management API.

Commands:

```text
mellomting key create --name codex --models qwen-coder
mellomting key create --name codex        # infer sole model when unambiguous
mellomting key list
mellomting key disable <keyid>
mellomting key enable <keyid>
mellomting key revoke <keyid>
```

`key create` prints the full key once and it is the only stdout content;
explanatory text goes to stderr (D14, D18).

```text
sk-codex-4f92c16a0b7de831-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```

The secret is not stored and cannot be displayed again.

Never accept a plaintext secret as a normal CLI argument.

## 29.1 Atomic users-file updates

Use:

1. lock;
2. parse and validate;
3. create temp file in same directory;
4. mode 0600/0640 as appropriate;
5. write;
6. fsync file;
7. atomic rename;
8. fsync parent directory.

Preserve ownership safely.

---

# 30. Reload semantics

Keep reload deliberately narrow.

The daemon MUST check the users file's modification time, identity, size,
and permissions once per second, reading it only when metadata changes,
and automatically reload valid changes, including atomic replacements made
by the key CLI. Unchanged metadata MUST NOT rebuild the admission state.
Invalid or unreadable updates retain the previous valid store; repeated
polls of the same invalid file metadata MUST NOT repeatedly log the same error.
`SIGHUP` also triggers an immediate reload.

Both automatic checks and `SIGHUP` reload:

- API keys;
- key enabled state;
- key expiry;
- key model ACLs;
- key rate limits.

It does **not** reload:

- listener;
- backend addresses;
- TLS mode;
- filesystem paths;
- Landlock policy;
- backend connect ports;
- qualifier backend address.

Those require restart.

This prevents reload from trying to widen an already-enforced Landlock sandbox.

A reload must:

1. read the new users file;
2. fully validate it, including the admission gates startup applies — a key
   set startup would have refused to serve MUST NOT be installable through a
   reload;
3. build an immutable auth/policy snapshot;
4. atomically swap the snapshot.

On failure, retain the previous valid snapshot.

The snapshot is one value: the key store and the per-key limit registry built
for it swap together, so a request that resolves its key record and its limit
state across a reload cannot pair the two generations. Anything derived from
the key set — such as whether a token quota is in effect, which decides
stream-usage injection (§38) — MUST be read from the live key record rather
than sampled once at startup.

A `SIGHUP` reload MUST apply under every `security.landlock.mode`. Offline
`key create/disable/revoke` publishes the users file by atomically renaming a
new file over it, and a Landlock rule binds to the inode behind the path when
the ruleset is built — so a policy naming the users file alone stops matching
at the first mutation, the reload is denied, and a revoked key keeps working
until the process is restarted. The post-startup policy therefore grants
read on the DIRECTORY holding the users file (§58), which the rename does not
change. Key rotation and revocation apply on reload, with no restart, in every
mode.

That grant is read-only and covers one directory, but the directory normally
also holds the pepper and the configuration, so a confined daemon can re-open
those too. Both are already read at startup and the pepper is held in memory
for the process lifetime, so the grant widens what a compromised daemon can
re-read rather than what it can reach for the first time. An operator who
wants the narrower blast radius can place the users file in a directory of
its own and point `auth.users_file` at it.

Revocation applies to new requests. Existing inference streams are not forcibly terminated in v1.

---

# 31. Authorization

After authentication:

- endpoint access must be checked;
- requested public model must exist;
- key must be authorized for that model.

For unauthorized/unknown models, prefer a response that does not unnecessarily reveal whether the model exists, such as:

```text
404 model_not_found_or_not_allowed
```

`/v1/models` is the supported discovery mechanism.

Do not expose backend model names.

---

# 32. Rate limiting architecture

Rate limiting should be layered:

```text
source/IP admission
        |
authentication
        |
global request limiter
        |
API-key request limiter
        |
API-key concurrency limiter
        |
API-key token budget
        |
model/backend admission
```

Each layer addresses a different failure mode. The global limiter counts
only authenticated requests: charging it for bad credentials would let one
source spend every token and turn every valid key away. For the same
reason a request the key's own request limiter refuses gives its global
token back: a key past its limit must not spend the bucket every key
shares.

---

# 33. Pre-auth flood protection

Authentication itself must not be an unlimited resource.

Before full key processing, enforce:

- connection limits;
- header limits;
- pre-auth requests/second by source, the only rate an unauthenticated
  request is charged;
- bounded invalid-auth log rate.

Do not log every invalid token during a flood.

An unauthenticated client holds a connection no longer than it must.
Every answer given before a key authenticates (the health and static
routes, and each pre-auth refusal) carries `Connection: close`, so the
socket is not kept for `idle_timeout` and an unread body is not drained.
At `max_connections`, a new connection displaces the oldest connection
that has not finished a request yet from the source holding the most
connections (provided it holds at least as many as the newcomer's
source), then the longest-idle keep-alive connection; a connection
carrying a request is never displaced. A few hosts holding every slot
with sockets that never send a request therefore cannot keep a new client
out.

If behind a trusted reverse proxy, use the validated original client IP.
A source is an IPv4 address or an IPv6 /64, which one host commonly holds
whole and could otherwise rotate through.

---

# 34. Request-rate limiting

Per-key configuration:

```yaml
limits:
  requests_per_second: 4
  burst: 8
```

Use a token-bucket or equivalent algorithm.

Also support global request admission, charged after authentication (§32):

```yaml
limits:
  global_requests_per_second: 100
  global_burst: 200
```

Rejected requests return:

```text
429 Too Many Requests
```

with a sensible:

```text
Retry-After
```

when calculable.

---

# 35. Concurrency limiting

Per key:

```yaml
concurrent_requests: 4
```

Global:

```yaml
max_inflight_requests: 64
```

Acquire these limits before reading large bodies.

Do not allow a single key to occupy the entire process even if its RPS is low.

---

# 36. Generative output caps

Token accounting alone cannot stop one admitted request from generating an enormous response.

Each generative public model SHOULD define:

```yaml
policy:
  max_output_tokens: 32768
```

Endpoint-specific handling:

```text
Chat Completions:
  max_completion_tokens / supported max_tokens variant

Completions and Anthropic Messages:
  max_tokens

Responses:
  max_output_tokens
```

Policy:

- if a client asks for more than the configured cap, reject;
- if no output limit is supplied, Mellomting MAY inject the configured cap;
- never silently raise a client limit;
- the cap bounds the whole request: Chat and Completions `n` and
  Completions `best_of` generate that many outputs, each up to the limit,
  so the limit times the larger of them must fit the cap, and an injected
  limit is the cap divided by it. For batched Completions, count those
  candidates for each prompt. A flat token array represents one prompt.

Make this behaviour explicit in `COMPATIBILITY.md`.

---

# 37. Token accounting

Track at least:

```text
input_tokens
output_tokens
total_tokens
cached_tokens          if reported
reasoning_tokens       if reported
```

Dimensions:

```text
API key ID
public model
backend
request ID
time
```

Prefer backend-reported token usage.

Do not embed model tokenizers in v1.

---

# 38. Streaming token usage

Anthropic Messages streams report input in `message_start` and cumulative
output in `message_delta`. Count cache reads and writes as input. The
initial output count alone MUST NOT be treated as final usage.

For vLLM streaming, token usage is not always emitted unless requested.

Mellomting should support a backend option:

```yaml
accounting:
  ensure_stream_usage: true
```

For known OpenAI-compatible/vLLM Chat/Completions requests, Mellomting MAY internally ensure:

```json
"stream_options": {
  "include_usage": true
}
```

while preserving any other existing stream options.

If the client did not request a usage chunk, Mellomting should, where safely identifiable, consume the synthetic final usage-only chunk for accounting and avoid exposing a semantic change to the client.

This behaviour requires extensive compatibility tests.

If exact streaming usage cannot be obtained:

- complete the inference normally;
- mark accounting as `partial` or `unknown`;
- never invent exact token counts.

Current vLLM also supports forcing usage server-side; document that as an operational alternative.

---

# 39. Token quota semantics

Support simple fixed UTC token windows:

```yaml
tokens_per_hour: 500000
tokens_per_day: 5000000
```

Fixed windows are preferred over a complex rolling database in v1 because they are:

- deterministic;
- cheap;
- easy to replay from JSONL;
- easy to audit.

At admission:

- check already-settled token usage;
- optionally reserve configured/requested output capacity;
- reject if clearly over quota.

At completion:

- settle against actual backend-reported usage.

If a stream terminates before usage is known:

- record `usage_status: unknown`;
- conservatively count, for quota purposes, the larger of the configured
  reservation and an estimate of the prompt from its request body (four
  bytes per token): the reservation covers only the output, and a client
  hanging up before the usage chunk must not have its prompt go
  uncounted;
- do not write a fake `exact` token count.

Token quotas are an abuse-control mechanism, not billing-grade accounting.

---

# 40. Persistent quota state

A daemon restart SHOULD NOT trivially reset daily/hourly token quotas.

On startup:

- replay accounting records covering the longest active quota window;
- reconstruct current per-key token buckets/windows.

Replay follows the numbered rotations from `deploy/mellomting.logrotate`,
newest first. The current file and rotations share one `replay_max_bytes`
budget measured in uncompressed bytes. A plain file can be read from
its tail. If the budget runs out inside a gzip archive, replay misses
the rest of that archive and all older files.

Configuration:

```yaml
accounting:
  replay_on_start: true
  replay_max_bytes: 1073741824
```

If quota enforcement is configured as strict and the log cannot be replayed sufficiently, startup should fail rather than silently reset quotas.

Optimise this only if real deployments show startup cost is excessive.

---

# 41. Accounting log

Default:

```text
/var/log/mellomting/usage.jsonl
```

Example:

```json
{
  "time": "2026-08-19T15:14:12.123Z",
  "request_id": "req_01K...",
  "key_id": "4f92c16a0b7de831",
  "model": "qwen-coder",
  "backend": "qwen-a",
  "endpoint": "chat.completions",
  "status": 200,
  "duration_ms": 18542,
  "input_tokens": 18422,
  "output_tokens": 921,
  "total_tokens": 19343,
  "usage_status": "exact",
  "retries": 0,
  "charged_tokens": 19343
}
```

Do not include:

```text
prompt
response
tool arguments
tool results
Authorization header
backend credentials
raw backend error body
```

Accounting is **not** a tamper-evident audit log. Do not claim otherwise.

---

# 42. Accounting writer

Use one bounded writer queue.

Inference must never allocate an unbounded backlog because a filesystem is slow.

Example:

```yaml
accounting:
  queue_size: 4096
  overflow: drop-and-alert
  fsync: interval
  fsync_interval: 5s
```

Token-limit state should be updated independently of the JSONL writer so an accounting-disk stall does not disable live quota enforcement.

When records are dropped:

- increment an internal counter;
- emit a rate-limited operational error;
- expose it through future metrics if metrics are implemented.

The writer opens the JSONL once at startup and holds the file descriptor
forever; there is no in-process reopen path in v1 (FIX-11/N7). Operators
must therefore rotate with `copytruncate`, not with rename: a renamed file
is a new inode that the Landlock policy (PLAN §57) does not grant, so the
daemon would keep appending to the rotated file until restart. The shipped
policy is `deploy/mellomting.logrotate`; it keeps the inode unchanged, so
it works under `security.landlock.mode: required` without any reopen.

---

# 43. Operational logging

Operational logs go to stdout/stderr by default.

Use structured JSON.

Fields may include:

```text
timestamp
level
request_id
remote_ip
key_id
endpoint
public_model
backend
status
duration_ms
bytes_in
bytes_out
retry_count
queue_ms
error_class
qualifier_action
```

Do not log raw errors from an upstream if they can contain response bodies or secrets.

A bounded, structurally extracted diagnostic is not a raw error and MAY be
logged at `debug`: parse a backend error body under a size bound, accept only
the scalar `type`, `code`, and `message`, cap each field, and strip control
and format characters. Three shapes in the field are read: the triple nested
under `error`; the flat form beside `object: "error"`, where the marker is
what licenses it, so the three keys are never claimed from an arbitrary
object; and `error` as a string (SystemOne servers, Ollama), which is a scalar
and becomes the message alone. Never parse or log any other member of the body, the
request body, the backend URL, or a filesystem path.

Because a rejection message can quote the request that caused it, this MUST
NOT appear at the default level. The same message is relayed to the client by
default, appended to Mellomting's own message, and MUST leave the response
status, `type`, and `code` unchanged. Without it a client cannot tell an input
that is too long from a malformed one, and cannot fix either. An operator
turns it off per server (`relay_upstream_errors: false`) for a backend not
trusted with its clients, such as a third-party gateway. Only statuses that
describe the client's request MAY be relayed (400, 413, 422, 429). A 5xx says
the backend broke, and its text is where a traceback appears; a 401 or 403 is
about the credential the proxy injected, which gateways quote; a 404 names the
backend's own model, which routing rewrites so a client never learns it. A
gateway's 429 can also name the account behind the injected credential, which
is the case for turning relay off on that server. Every relay MUST be recorded
at the default level by request ID, backend, status, and the message's byte
length, and MUST NOT carry the text there: the text goes to the client that
sent the request, about that request, and the default log stays free of
prompts (§24). The text is on the debug line.

A second carve-out covers ACME (§68). A failed issuance attempt logs the
CA's problem `type` and `detail` at `warn`, or at `error` when the problem
needs the operator or the renewal time has passed. Without a problem
document, `detail` is the client library's error text, which can quote
part of a CA response body. Either way it is capped at 512 bytes without
cutting a URL in two (Let's Encrypt's unpause link is useless halved), and
the attempt's challenge tokens and key authorizations are replaced before
it is logged. What licenses this is that a CA's answer carries no client
data. Private keys, the account key, the EAB MAC key, tokens and key
authorizations are never logged.

Map backend failures into sanitized error classes such as:

```text
backend_connect
backend_dial_timeout
backend_header_timeout
backend_timeout
queue_full
queue_timeout
backend_429
backend_5xx
backend_stream_error
```

## 43.1 Access log

Every completed request emits one `request` line carrying those fields plus
the client's `user_agent` (truncated, control characters stripped, never
otherwise trusted), the `key_name`, the token counts and `usage_status`.
That line is the access log; there is no second log file.

## 43.2 Live view

`mellomting top` renders the requests currently in flight: age, phase, key,
model, tokens so far, bytes in and out, client address and user agent.

The daemon publishes it as JSON over `server.admin_socket`, a Unix socket
created `0600` and bound before the sandbox is applied. It is separate from
the ingress because it exposes every caller's address, user agent and token
use, which the proxy's own clients must not be able to read. Unset, it is
`/run/mellomting/admin.sock`, in the runtime directory the systemd unit
creates. Left unset, it is given up with a warning where that directory is
missing or not writable by the daemon; a live listener on it, or a failure to
bind a socket the operator named (that path included), stops startup.
`disabled` turns it off. Without the socket, no in-flight tracking happens
at all.

Phases are `reading`, `routing`, `queued`, `waiting`, `streaming`, `sending`.

Beside `GET /inflight` (unchanged, for older clients), the socket serves
`GET /stats?since=<seq>`: the last five minutes per second (`internal/stats`),
globally and per key, model and server, bounded in series and reply size;
the limits beside their live use (key concurrency, rate and token quota,
server admission, cooldowns); and each server's own load report. `seq` is
the newest complete second; a client passes it back to get only newer
buckets, and a daemon restart (a new `started_ms`) means asking again with
`since=0`.

Interactive `top` opens `GET /stats/stream` on the same socket. Its
newline-delimited JSON starts with a stats snapshot and carries history
and log deltas at the usual one-second resolution. Between them, request
activity wakes viewers with coalesced live request and completion tables.
Each frame has the stats reply byte bound. Disconnecting or pausing releases
the stream; reconnecting supplies the last applied history and log cursors.

With `tls.acme` it also serves `GET /acme`, each domain's certificate state
(valid until, renewal time, next attempt, last error), and `POST
/acme/retry`, the one route on the socket that changes anything: it clears
a domain's backoff schedule and nothing else, so the order ceilings and the
CA's `Retry-After` still hold (§68). `top --once`, and `top` writing to
anything but a terminal, print the certificate state; the interactive view
does not show it in v1.

A request a limit turns away is a refusal, counted apart from errors and
from completed requests, with the limit that refused it: it never enters the
in-flight list, so without this count a key held at `concurrent_requests`
looks idle. Tokens are what accounting charged; an untrusted connector's
reported split is scaled to the charge.

Server reports are read only while the admin socket is open, every five
seconds, through the server's backend client (its network policy and
credential): `/metrics` for vLLM and SGLang, `/api/ps` for Ollama. A server
that publishes neither, such as another Mellomting, is asked again every
five minutes and logs nothing above debug. `backends.<name>.metrics: false`
turns it off. A server serving only decision models (§11.4) publishes no
report, so it is not read unless `metrics: true` is written. Pages are bounded and only allow-listed series are kept.

`top` opens on a dashboard that ranks what is holding traffic back, naming
the limit and the item; other views list keys, models, servers, live
requests and accounting history (read by `top` from the accounting log and
its rotations, not served by the daemon). It never changes anything.
`--redact` (or `r`) masks IP addresses, key names and namespaces, and
connector names, keeping the first character, for screen sharing; `--simulate` shows a made-up daemon.

---

# 44. Usage CLI

Initial command:

```text
mellomting usage report --since 24h
mellomting usage report --key 4f92c16a0b7de831 --since 7d
mellomting usage report --model qwen-coder --since 24h
mellomting usage report --backend auto-local-a-xxxx --since 24h
```

Example:

```text
KEY               REQUESTS   INPUT       OUTPUT      TOTAL
4f92c16a0b7de831  423        8,424,331   923,122     9,347,453
a91q2c0b7de83111  118        1,842,920   310,221     2,153,141
```

Scan JSONL initially.

Do not introduce SQLite unless profiling demonstrates that JSONL has become a real operational problem.

---

# 45. Optional qualifier / guard architecture

Mellomting should support an optional **qualifier**: a separate model that classifies a request and/or response.

The qualifier is not an agent and does not execute tools.

Use cases include:

- general safety classification;
- prompt-injection detection;
- secret leakage checks;
- policy classification;
- data-loss prevention;
- organisation-specific request policy.

The qualifier MUST be optional and disabled by default.

---

# 46. Qualifier configuration

Example:

```yaml
qualifiers:
  default-safety:
    backend: guard-a
    model: Qwen/Qwen3Guard-Gen-0.6B

    timeout: 3s
    failure_policy: allow

    input:
      mode: audit

    output:
      mode: disabled

models:
  qwen-coder:
    qualifier: default-safety
```

Modes:

```text
disabled
audit
block
```

Failure policies:

```text
allow
audit
block
```

Never silently choose the failure policy.

---

# 47. Qualifier security boundary

Qualifier traffic contains sensitive prompt material.

Therefore:

- local qualifier backends are the default;
- a remote qualifier backend MUST require explicit `allow_remote_content: true`;
- emit a startup warning when prompt data can leave the host;
- qualifier credentials are treated like backend credentials;
- qualifier requests use an internal client path, not public Mellomting ingress;
- qualifier calls MUST NOT recursively trigger qualification;
- qualifier capacity has separate concurrency and queue limits.

---

# 48. Qualifier input representation

Do not blindly send the entire raw HTTP request.

Build a stable internal document containing the semantic material required for classification.

Conceptual form:

```json
{
  "endpoint": "chat.completions",
  "public_model": "qwen-coder",
  "messages": [...],
  "input": ...,
  "tools_present": true
}
```

Avoid sending unnecessary authentication, routing, or network metadata.

Multimodal handling must be explicit:

```text
unsupported multimodal input -> configured allow/audit/block behaviour
```

Do not fetch image URLs for a qualifier.

---

# 49. Qualifier result

Normalize all guard models into:

```go
type Verdict struct {
    Action     Action
    Categories []string
    Severity   string
    Confidence *float64
    Reason     string
}
```

Internal actions:

```text
allow
audit
block
```

The adapter SHOULD request structured JSON where the guard model supports it.

Malformed classifier output follows `failure_policy`.

Do not let arbitrary model text directly become an HTTP error or log entry without sanitization.

---

# 50. Recommended qualifier rollout

For coding/security workloads, generic guard models can produce false positives on:

- exploit examples;
- reverse engineering;
- malware analysis;
- security testing;
- shell commands;
- code involving credentials or authentication.

Therefore the default recommended rollout is:

```text
input = audit
output = disabled
```

Collect category statistics before enabling blocking.

A safety classifier should not be treated as a mathematically reliable security policy engine.

---

# 51. Candidate guard models

A good initial candidate is Qwen3Guard-Gen.

The Qwen project provides generative guard models at several sizes, including a small 0.6B model, which is attractive for a local secondary classifier.

Qwen3Guard-Stream is specifically designed for token-level streaming classification, but streaming integration should be treated as a separate later project and tested against the chosen serving stack rather than assumed to work as an ordinary vLLM OpenAI endpoint.

Other guard models MAY be supported through adapters later.

Mellomting's internal qualifier interface must remain model-agnostic.

---

# 52. Output qualification

Output qualification has unavoidable latency/streaming trade-offs.

## 52.1 Non-streaming output block

Supported after the qualifier framework is stable:

```text
backend -> buffer bounded response -> qualifier -> client
```

If blocked:

- discard model output;
- return policy error;
- still account for model tokens consumed.

## 52.2 Streaming audit

MAY inspect streamed output for audit purposes without delaying client delivery.

This does not provide prevention.

## 52.3 Streaming block

Do not claim secure streaming blocking in v1.

Any approach that sends content before classification has a leakage window.

A later streaming-guard implementation must explicitly document:

- buffered-token window;
- maximum leakage before block;
- classifier cadence;
- failure behaviour;
- memory bounds.

---

# 53. Sandbox purpose

The sandbox is a **post-start zero-day containment mechanism**.

The intention is:

> If an attacker obtains arbitrary code execution inside Mellomting after startup, the compromised process should have dramatically fewer filesystem, network, and IPC capabilities than the service account would normally possess.

It is not just a file-permission helper.

## 53.1 Backends

The capability set the daemon keeps after startup is one platform-neutral
policy: the directory holding the users file readable, the accounting log
writable, the backend TCP ports connectable, the ingress listener still
accepting, everything else denied. A backend enforces it with whatever the
host provides:

| Platform | Mechanism | Section |
| --- | --- | --- |
| Linux | Landlock (§54-§63) | `security.landlock` |
| Linux | seccomp (§65) | `security.seccomp` |
| macOS | Seatbelt | `security.seatbelt` |

All default to `best-effort`. The sandbox is containment for a process
that is already compromised (§53), not the boundary that keeps an attacker
out: authentication, the per-key model ACL, the limits and the backend
network mode are that boundary, and they do not depend on it. A host that
cannot enforce the policy is therefore served with a warning rather than
not served at all — the availability of the proxy does not hinge on a
defence-in-depth layer. A deployment that wants the guarantee sets
`required`, which refuses to start unless the policy is enforced.

The downgrade is never silent: a sandbox that is not applied is a WARN
naming the backend, the reason and the detail, on every start.

Only the running platform's layers apply. A configuration may carry all
three sections. A platform
with no backend at all reports the sandbox as unavailable, and the
configured mode decides what that means (§55).

## 53.2 Seatbelt

The policy is rendered as a Sandbox Profile Language profile that denies
by default, imports Apple's own `bsd.sb` baseline so the daemon keeps the
reads any running process needs, and grants back exactly the policy. A
profile MUST be compiled before it is applied: a profile the host cannot
express is then a startup error rather than a partially confined process.

Seatbelt confines the whole process, so unlike Landlock (§56) there is no
per-thread step. It cannot be undone once applied.

The entry points are Apple SPI and carry no compatibility promise, so they
MUST be resolved at run time rather than linked. A macOS release that drops
them leaves a daemon reporting an unavailable sandbox — the same fail-closed
path as an old kernel on Linux — and never a binary that cannot launch.

Seatbelt matches the literal pathname the kernel evaluates, and the macOS
root is a field of symlinks: `/etc`, `/var` and `/tmp` are links into
`/private`, which is where the default users file and accounting log live.
A rule MUST therefore name both the configured pathname and the one
symlinks resolve it to, or the daemon is denied files its own policy
grants. A network address in a profile takes only `*` or `localhost` as
its host, so backend rules filter by destination port exactly as Landlock
does; restricting the address stays the backend network mode's job (§16).

---

# 54. Landlock library

Use:

```text
github.com/landlock-lsm/go-landlock
```

unless a future review finds a materially better maintained option.

Use the reviewed presets in `internal/landlock`. ABI 10 adds UDP controls
(§63). ABI 11 lets the kernel set `no_new_privs` when it successfully
applies the ruleset to all threads. The pinned library selects that path.

Pin the dependency to a reviewed release.

---

# 55. Landlock ABI policy

Recommended production configuration (the default mode is `best-effort`):

```yaml
security:
  landlock:
    mode: required
    minimum_abi: 4
```

Modes:

```text
required
best-effort
disabled
```

Production documentation should recommend:

```text
required
```

Why minimum ABI 4:

- the service needs filesystem read/write controls (ABI 1+), which cover
  the users file read and the accounting append;
- TCP network restriction is available from ABI 4;
- IPC scoping (ABI 6) applies when the kernel offers it; it is not the
  floor, because Linux 6.7-6.11 kernels would otherwise run with no
  sandbox at all under best-effort;
- ABI 8+ adds the all-thread TSYNC path, which is preferred when the
  kernel offers it (a Go service spawns threads at runtime); below ABI 8
  the pinned go-landlock all-thread prctl/restrict-self sequence is
  still applied, so every thread is confined, not silently degraded.

Implementation:

1. query the kernel ABI and, from ABI 6, its errata;
2. select the highest reviewed ABI usable by both kernel and library.
   The pinned library caps this at 5 unless the kernel confirms the
   signal scoping fix (erratum 2);
3. compare the selected ABI with the configured minimum. A lower minimum
   MUST NOT turn off any available restriction;
4. in `required` mode, fail if the minimum cannot be enforced;
5. do not call a broad `BestEffort()` path that can degrade all the way to no protection when the operator asked for `required`.

Future library support for newer ABIs should be reviewed deliberately.

---

# 56. All-thread enforcement

This deserves an explicit requirement.

Go may have multiple OS threads before application startup is complete.

Applying a ruleset only to the current thread is insufficient.

Mellomting MUST use go-landlock's all-goroutine/thread-synchronised enforcement path and MUST test it.

Acceptance test:

- create several goroutines pinned/active across OS threads;
- apply sandbox;
- have each attempt a forbidden operation;
- every attempt must fail.

If this cannot be guaranteed on a platform, `landlock.mode=required` must refuse startup.

---

# 57. Landlock startup sequence

Strict sequence:

```text
 1. set restrictive umask
 2. parse CLI
 3. read config
 4. validate config completely
 5. read users database
 6. read auth pepper
 7. read backend credentials
 8. load system CA pool if remote TLS backends are configured
 9. load static TLS cert/key if native TLS is configured
10. initialize accounting state and replay quota windows
11. open accounting output
12. construct backend HTTP transports
13. create the inbound listener
14. perform optional startup backend checks
15. close every no-longer-needed config/secret FD
16. construct Landlock policy
17. set no_new_privs / apply Landlock to all runtime threads
17a. on Linux, synchronize the seccomp allowlist across all threads (§65)
18. verify effective mode
19. only now begin Accept()/Serve()
```

No client request may be processed before step 18 succeeds.

With `tls.acme` (§68) the sequence gains four steps:

```text
 4a. on Linux, refuse a cgo build before any socket is bound
 9a. read ca_root_file and the EAB MAC key, create the storage
     directories, load the account, stored certificates and attempt records
13a. bind port 80 on the ingress host (MPTCP off), after the ingress
13b. on Linux, clear the permitted, effective, inheritable and ambient
     capability sets on every thread
13c. on Linux, a serve not running as root that still holds a permitted
     or ambient capability, ACME or not, clears them the same way (a cgo
     build refuses to start instead)
```

Step 13b exists because `CAP_NET_BIND_SERVICE` is needed only for the two
binds. A best-effort deployment can run without Landlock, and ABIs
below 4 cannot restrict TCP binds. UDP bind restrictions start at ABI 10.
It goes through `syscall.AllThreadsSyscall`, which the Go runtime refuses
when cgo is linked; hence 4a. Without `tls.acme` neither runs; 13c drops
the capability the unit grants every serve (§68.2), quietly when that is
all it holds, and warns about anything else, such as a setcap'd binary. Root is left alone: it is outside the supported deployments,
and dropping its DAC capabilities could break reloads. At step 19
the port-80 server starts first, then the ingress, then the issuance
goroutine, whose first order needs port 80 answering. Issuance never blocks
startup.

---

# 58. Landlock filesystem policy

The policy should be generated from actual runtime needs.

After startup, the ideal daemon needs almost no filesystem access.

Example policy:

```text
READ:
    /etc/mellomting/                 files in it, only because SIGHUP reload
                                     re-reads users.yaml by pathname, and every
                                     key mutation renames a new file over it —
                                     a rule bound to the replaced inode would
                                     deny the reload (§30)
    resolver configuration           only when a backend URL names a host
                                     rather than an IP literal: the directories
                                     of /etc/resolv.conf, /etc/hosts and
                                     /etc/nsswitch.conf, as written and as their
                                     symlinks resolve. Go reads them on the
                                     first lookup, after confinement, and again
                                     whenever they change; they are replaced by
                                     rename, so a per-file rule would stop
                                     matching. A denied read silently falls
                                     back to 127.0.0.1:53. Seatbelt grants the
                                     mDNSResponder socket instead, which is
                                     how Go resolves on macOS. The ACME
                                     directory URL naming a host also
                                     grants it.

WRITE:
    accounting destination only if opened/reopened by pathname

READ, WRITE, CREATE, REMOVE regular files:
    ACME storage_dir                 only with tls.acme. Landlock: ReadFile,
                                     WriteFile, MakeReg, RemoveFile,
                                     ReadDir (to fsync the directory after
                                     a rename). No
                                     MakeDir (directories exist from startup),
                                     no Refer (renames stay in one directory,
                                     and ABI 1 cannot express Refer), no
                                     Truncate (temporaries are created
                                     fresh). Seatbelt: file-read*,
                                     file-write-data, and create and unlink
                                     limited to regular files.

EXECUTE:
    nowhere

DENY:
    everything else
```

Prefer preloading:

```text
config.yaml
auth.pepper
backend credentials
TLS keys
CA roots
```

and then denying path access to them.

The startup file descriptors for those secrets MUST be closed before sandbox activation.

---

# 59. Open-file caveat

Landlock filesystem checks generally happen when resources are opened/resolved.

Already-open file descriptors can retain capabilities after confinement.

Therefore:

- keep only intentionally required descriptors;
- close config FDs;
- close secret FDs;
- close temporary files;
- close test/probe sockets;
- do not leave a directory FD open unless required.

The intentional long-lived descriptors are normally:

```text
listener
accounting file
stdout/stderr
backend sockets created later under network policy
```

Review the process FD table in integration tests where practical.

---

# 60. Landlock TCP network policy

For the standard local backend configuration:

```text
allow CONNECT_TCP 8001
allow CONNECT_TCP 8002
allow CONNECT_TCP 8100   # only if qualifier is enabled
```

Do not grant new TCP bind rights after startup; the listening socket already exists.

This means a compromised process should not be able to open a second listening TCP service.

Important limitation:

> Landlock TCP rules are based on **port**, not destination IP.

Allowing TCP destination port 8001 does not mean only `127.0.0.1:8001`.

External address restrictions are therefore still required.

With `tls.acme` the policy also allows the ACME directory URL's port (443
for Let's Encrypt). That opens the port to every destination; the control
is the CA client, which refuses any request not addressed to the directory
URL's scheme, host and port (§68). The port-80 listener is in the policy's
listeners, so Seatbelt keeps accepting on it; neither backend grants a bind.

---

# 61. Multipath TCP

Current Go versions may use MPTCP for listeners, while Landlock TCP restrictions apply to classic TCP semantics in ways that make relying on implicit Go defaults unsafe.

Mellomting MUST explicitly disable MPTCP on every listener/dialer it owns:

```go
var lc net.ListenConfig
lc.SetMultipathTCP(false)
```

and:

```go
var d net.Dialer
d.SetMultipathTCP(false)
```

Do this regardless of the current Go default.

Add regression tests.

Do not rely only on:

```text
GODEBUG=multipathtcp=0
```

because security-critical behaviour should be explicit in code.

---

# 62. Landlock IPC scoping

When supported by the effective ABI/library, enable scoped restrictions for:

- signalling processes outside the Landlock domain;
- abstract Unix-domain sockets outside the domain.

Validate that normal Go runtime shutdown and service operation still work.

Do not disable IPC scoping merely because an integration test was written incorrectly.

---

# 63. UDP and DNS

From ABI 10, Landlock MUST restrict UDP binds, connects and sends.
Grant no UDP rights unless the daemon resolves a configured hostname
after startup. This includes backend, connector edge and ACME directory
URLs. DNS needs `BIND_UDP` on port 0 for the kernel to assign a local
ephemeral port and `CONNECT_SEND_UDP` on destination port 53. Do not
grant TCP port 53 for resolver fallback.

These grants apply to ports on any host. Earlier ABIs leave UDP
unrestricted. Use external network policy for destination address
restrictions or to limit UDP on those kernels.

---

# 64. systemd hardening

Landlock should be complemented by systemd restrictions.

Ship a hardened unit template similar to:

```ini
[Service]
User=mellomting
Group=mellomting

RuntimeDirectory=mellomting
StateDirectory=mellomting
LogsDirectory=mellomting

UMask=0077

NoNewPrivileges=yes

CapabilityBoundingSet=CAP_NET_BIND_SERVICE
AmbientCapabilities=CAP_NET_BIND_SERVICE

ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=no
DeviceAllow=char-nvidia* rw
DeviceAllow=char-195 rw

ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectHostname=yes

RestrictSUIDSGID=yes
RestrictRealtime=yes
RestrictNamespaces=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes

RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6

ReadOnlyPaths=/etc/mellomting
ReadWritePaths=/var/log/mellomting /var/lib/mellomting
```

`CAP_NET_BIND_SERVICE` is there for `tls.acme`'s two binds, and serve
drops it before the sandbox, ACME or not (§68.2).

Test each directive on supported distributions.

If a directive must be removed, document exactly why.

IPAddressDeny/IPAddressAllow were removed: a static unit cannot see the
destination policy in §16, and their denial is a silent packet drop that makes
a blocked backend look like an upstream outage. Egress is enforced by
security.backend_network (§16) and Landlock connect ports (§60).

---

# 65. In-process seccomp

Linux release builds MUST derive a default-deny syscall allowlist from
the validated policy, bound listeners and any GPU child at startup.
See the [feature map and enforcement tests](SECCOMP.md). No raw syscall
exceptions are accepted in configuration.

Each Linux layer has its own mode (§53.1). Even with Landlock disabled,
seccomp defaults to `best-effort`. Installation MUST use TSYNC after
Landlock and before accepting requests or dialing. A nonzero result
MUST be treated as failure even with zero errno. Required mode MUST
refuse startup if unavailable. No per-thread retry or policy widening
on reload is permitted.

---

# 66. vLLM backend hardening

Mellomting's HTTP allow-list protects clients from reaching vLLM administration endpoints through the proxy.

It does **not** stop a fully compromised Mellomting process from speaking directly to an allowed backend port.

Therefore deployment documentation MUST recommend:

- keep vLLM bound to loopback/private namespace;
- run it as a different unprivileged user;
- do not enable dynamic LoRA loading on production inference listeners;
- do not enable development/profiling functionality unless needed;
- use backend API auth where it materially reduces other-local-user access;
- apply separate systemd/container hardening to vLLM.

Mellomting should not promise to sandbox vLLM itself.

---

# 67. Native TLS

Static TLS is enabled by the presence of its two file fields; there is no
`mode` field:

```yaml
server:
  listen:
    network: tcp
    address: :8443
  tls:
    cert_file: /etc/mellomting/tls/cert.pem
    key_file: /etc/mellomting/tls/key.pem
```

Both fields are required together; one without the other is invalid. An empty
TLS block enables nothing. `mode` is rejected as unknown. TLS remains invalid
on a Unix socket.

Load cert/key before Landlock.

Certificate reload can require process restart in v1.

Failed handshakes are logged at most once a minute with a count of those
held back, with static TLS as with ACME: a public TLS port sees scanners
all day.

`tls.acme` (§68) is the sibling that obtains certificates instead of
loading them. It is refused together with `cert_file`/`key_file`.

---

# 68. Native ACME

Native ACME lets Mellomting face the internet without a reverse proxy: it
obtains and renews its own certificates over HTTP-01 and owns ports 80 and
443. It is opt-in (`server.tls.acme`) and a convenience, not the
recommended hardened deployment: it widens the sandbox (below), and an
external Caddy or nginx terminating TLS in front of a Unix socket or
loopback listener remains the strongest profile.

The design record, with the rejected alternatives, is
`docs/superpowers/specs/2026-12-01-acme-http01-design.md`. The code is
`internal/acme`; the policy constants are in `internal/acme/policy.go`.

Not supported: DNS-01, TLS-ALPN-01, wildcard and IP-address certificates,
ACME profiles, a configurable challenge port, several instances sharing a
storage directory, issuance at handshake time, OCSP stapling, and any
automatic fallback to another CA.

## 68.1 Configuration

```yaml
server:
  listen: ":443"
  hosts: [llm.example.net, api.example.net]
  tls:
    acme:                                    # or `acme: true` for every default
      email: ops@example.net                 # optional
      directory_url: https://acme-v02.api.letsencrypt.org/directory  # default
      storage_dir: /var/lib/mellomting/acme  # default for a system install
      eab:                                   # optional, both fields together
        key_id: kid-123
        mac_key_file: /etc/mellomting/acme-eab.key
      ca_root_file: /etc/mellomting/ca.pem   # optional, replaces system roots for the CA
```

`server.hosts` names the certificates; every `acme` field is optional, and
`acme: true` takes all the defaults (`false` is refused: omit the key to
disable ACME). Validation fails closed:

- `acme` needs a TCP listener whose port is not 80 and at least one host,
  and is refused together with `cert_file`/`key_file`.
- `hosts`: 1 to 10 lower-case LDH names; no IP literal, `*`, trailing dot
  or duplicate. Upper case is refused rather than folded, so the configured
  name is the name in the certificate and the storage path. `hosts` is not
  a Host-header filter (a client is identified by its key), and a listener
  without TLS refuses it rather than ignore it. With a static keypair,
  startup checks that the certificate covers every host.
- `directory_url`: `https`, without userinfo, query or fragment. One
  containing `staging` logs a startup warning that its certificates are not
  trusted.
- `storage_dir`, `ca_root_file`, `eab.mac_key_file`: absolute. The MAC key
  file follows the secret-file rules (§26, §28) and holds the base64url key.
- `storage_dir` defaults to `/var/lib/mellomting/acme` when the
  configuration is the system one, else `$XDG_STATE_HOME/mellomting/acme`.
  `config check` warns when a system install names one outside
  `/var/lib/mellomting`, which the unit's `ProtectSystem=strict` leaves
  read-only, and fails on a Linux cgo build (§57 step 4a).
- `storage_dir` must not be, or be above, the directory of the users
  file, pepper, backend API keys, EAB MAC key, CA roots, accounting log,
  configuration file or executable: the sandbox grants it write and remove. Validation
  compares paths; serve, once the directory exists and before the sandbox,
  and `config check` where it exists, compare each protected file's
  resolved directory and its ancestors with the resolved `storage_dir` by
  `os.SameFile`. They reject every symlink under `storage_dir` and any
  hard link there to a protected file. The confined daemon can create
  neither a symlink nor a directory there, so no lookup
  can later be redirected through it. `config check` run by a user who
  cannot read `storage_dir` (a group member on a system install) warns
  instead: serve repeats the check as the daemon user and still refuses.

## 68.2 Ports and capabilities

The unit puts `CAP_NET_BIND_SERVICE`, and nothing else, in the bounding
and ambient sets, so enabling `tls.acme` (or a listener below 1024) needs
no change to the unit; the Debian package and `install --systemd` ship the
same unit. serve without `tls.acme` drops it once its listeners are bound
(§57 step 13c). A cgo build cannot, so one that starts with a capability
refuses to run; release builds have cgo off.

serve binds the ingress and port 80 on the ingress's host (all
addresses, both families, when the ingress has none; MPTCP off), then
clears every capability set on every thread (§57 step 13b), so
the confined process holds none whatever the sandbox mode or ABI. A
permission error on either bind names the unit's grant, or for a per-user
install the sysctl `net.ipv4.ip_unprivileged_port_start`. macOS lets an
unprivileged process bind low ports; Seatbelt refuses binds after startup.

## 68.3 The port-80 listener

Its own `http.Server`, not the ingress mux, with fixed short timeouts, a
small header limit, no request body and its own connection cap, so idle
connections there cannot use up the descriptors the ingress needs. A
per-source cap (an IPv4 address, or an IPv6 /64) and a header timeout
fixed rather than taken from `server.read_header_timeout` keep one host
from holding every slot against the CA's validators. In order:

- A target that is not origin-form (absolute-form, `CONNECT`, `OPTIONS *`),
  or that contains `#`: 400. A conforming client never sends `#`; a hostile
  one would otherwise put a fragment into `Location`.
- `/.well-known/acme-challenge/<token>`: `GET` only (405 otherwise). The key
  authorization, as `text/plain`, only when the token is base64url, pending
  in this process, and the Host header (port and one trailing dot stripped,
  compared case-insensitively) is a configured domain. Anything else: 404.
- `GET`/`HEAD /robots.txt`: the ingress's fixed body.
- Any path that is under `/v1/` after path cleaning, any method: 403 with a
  fixed text saying to use HTTPS. A client sending its key over plain HTTP
  is told, not carried into working by a redirect. Cleaning catches `//v1/`
  and `/./v1/`, which the API would answer once on HTTPS.
- Other `GET`/`HEAD`: 308 to `https://<host>[:port]<path>[?query]`, built
  from the escaped path and raw query, never from `RequestURI`. `<host>` is
  the Host header only when it names a configured domain, else the first
  configured domain, so `Location` never carries a host an attacker chose;
  the ingress port is added when it is not 443.
- Anything else: 405.

## 68.4 Certificates

One certificate per domain, each with its own ECDSA P-384 key, renewal time
and attempt record, so one broken name never blocks another. Each CSR has
one DNS SAN and no CN. A new certificate is used only if it parses, its key
matches and its only name is its domain; one whose validity starts in the
future is stored and served from its start time, and a CA `Date` more than
a minute from the local clock logs a clock-skew error.

`GetCertificate` looks the SNI name up in an atomically swapped table; no
SNI, or an unknown name, gets the first configured domain that has a
certificate. TLS 1.2 is the minimum. Until a domain has a certificate its
handshakes fail; handshake errors are logged at most once a minute, since
a public `:443` sees scanners all day. An expired certificate keeps being
served while renewal retries. When `directory_url` changes, still-valid
certificates stored under the previous issuer are served until the new
issuer's arrive.

## 68.5 Renewal

Each domain has one stored renewal time, recomputed only when its inputs
change:

- With ARI (RFC 9773): a random time inside the CA's window, stored with
  the window in `certificate.json`, redrawn only when the window changes.
- Without: when one third of the lifetime remains, or one half for
  certificates valid under 10 days.
- Never later than when one tenth remains, whatever ARI says.

A 10-minute tick compares wall-clock time with each renewal time, so a
suspend or clock correction is caught. ARI is re-read every 6 hours plus up
to 30 minutes of jitter, or at its `Retry-After` clamped to 1-24 hours. A
renewal order carries `replaces`; on `alreadyReplaced`, or a refusal of the
replacement, it is retried once without.

## 68.6 Not flooding the CA

Whatever goes wrong (DNS elsewhere, port 80 blocked, a full disk, a restart
loop, a misbehaving CA or library), Mellomting stays far inside Let's
Encrypt's limits:

- **Request rate below the library.** The CA client's transport admits one
  request a second, burst 5, across all domains. No loop in acmez or
  Mellomting can exceed it; net/http may still resend a request once on a
  stale keep-alive connection. Polls are 2 s apart for at most 2 minutes,
  and an attempt has 5 minutes.
- **One order at a time.** A single goroutine owns all issuance and the
  store, taking due domains in configuration order.
- **Attempts persist.** `attempts.json` (consecutive failures, next attempt,
  order times of the last day, the CA's `Retry-After`) is written when a
  domain's directory is created and before every order; if that write
  fails, no order is placed. A missing or unreadable record therefore means
  a lost or damaged write and counts as a failure just now with the
  domain's hourly ceiling full, so it waits an hour rather than forgetting
  recent orders, and a restart never resets the backoff. Times written
  while the clock ran ahead are bounded at startup: orders more than an
  hour ahead move to now and still count, and the next attempt and the
  CA's `Retry-After` are capped at seven days.
- **Schedule.** After a failure: 10 minutes, 1 hour, 6 hours, then daily.
- **Ceilings.** Per domain at most 3 orders in any rolling hour and 10 in
  any rolling day; across all domains at most 10 an hour, including orders
  for hosts since removed from the configuration. Reaching one logs
  an error and waits. The ceilings count recorded orders, so each recorded
  order lets exactly one newOrder request reach the CA: acmez's own resend
  after a lost response or a 5xx is stopped locally, and only a 4xx, which
  created nothing (badNonce), lets it try again.
- **The CA's word wins.** A `Retry-After` on a failed request (rate
  limiting, 429, 503) delays the next attempt at least that long, capped at
  seven days. It is persisted apart from the backoff, and `acme retry` never
  clears it.
- **Operator-class errors** (`unauthorized`, `rejectedIdentifier`, `caa`,
  `badCSR`, `externalAccountRequired`, `accountDeactivated`,
  `invalidContact`, `unsupportedContact`) go straight to the daily retry.
- **Account.** The ECDSA P-384 key is written before registering, and registration
  counts as an attempt. `accountDoesNotExist` (a reset private CA)
  re-registers once, inside the ceilings.
- **Key migration.** P-256 certificates are due at startup, subject to
  the same limits. Before using a P-256 account for issuance, stage a
  P-384 key durably and use ACME `keyChange`. After an interruption,
  check which key the CA recognizes before retrying. A stored P-256
  order is superseded because a finalized CSR cannot change keys.
- **Interrupted orders.** The order URL and the new certificate key are
  stored in `order.json` before finalizing, and the next attempt resumes
  a P-384 order instead of placing another. A stored order is cleared only on
  a definite answer from the CA; one refused with rate limiting is kept,
  not replaced by a new order, and so is one the CA cannot answer (5xx, no
  response). One older than 7 days is given up.
- **No duplicates.** An order is placed only when a domain has no usable
  certificate or its renewal time has come. A certificate that cannot be
  written is served from memory and not reordered before its renewal time;
  a restart during a disk failure can still cost one duplicate.
- **Retry after a fix.** `mellomting acme retry [domain]` asks the daemon,
  over the admin socket (§43.2), to clear the backoff schedule. The ceilings
  and the CA's `Retry-After` still apply.

## 68.7 The CA client

acmez (§88) gets Mellomting's `http.Client`: the system roots loaded before
the sandbox, or `ca_root_file` instead of them; MPTCP off; redirects
refused; every response body bounded at 1 MiB, failing rather than
truncating. Every request (directory, account, order, authorization,
challenge, certificate, ARI) is pinned to the directory URL's scheme, host
and port; any other URL fails without a connection. No address class is
refused, since the operator named the host and a private CA on a private
address must work. `security.backend_network` governs backends only.

## 68.8 Storage

```text
<storage_dir>/
  <issuer>/              directory URL host (with a port other than 443), "-", a hash of host, port and path
    account.key          PEM
    account.next.key     staged PEM during account rollover
    account.json         account URL
    <domain>/
      certificate.pem    chain
      certificate.key    PEM
      certificate.json   not-after, ARI window, chosen renewal time
      previous.pem       serving chain and key saved before a future-dated renewal
      order.json         in-flight order URL and its new key, while one exists
      attempts.json
```

Directories are 0700 and created at startup only, since the sandbox denies
mkdir; files are 0600. An existing `storage_dir`, issuer or domain
directory owned by another user, or writable by group or others, is
refused rather than tightened. Each file is written to a fresh `O_EXCL` temporary,
fsynced and renamed into place, and the directory is then fsynced: a lost
rename would bring back an older, valid `attempts.json` that omits the
order just placed. A certificate is saved chain, then key, then metadata. A crash
between the first two leaves the new chain beside the old key; loading then
tries the key still in `order.json`, which is cleared only after the save
succeeds, and writes it back to `certificate.key`. Metadata whose expiry is not the chain's is ignored. A domain is a
directory name only after validation. Removing a domain from the
configuration stops serving and renewing it; its directory stays.

## 68.9 Sandbox

With `tls.acme` the policy gains `storage_dir` (§58), TCP connect to the
directory URL's port (§60), name resolution when the directory URL names a
host (§58; on Linux, read access to the resolver configuration's
directories, usually all of `/etc`), and the port-80 listener. Without it
the policy, unit, capabilities and listeners are unchanged.

## 68.10 Logging and status

Info: certificate obtained (domain, issuer host, not-after, next renewal),
account registered. Warn: a failed attempt, with the CA's problem (§43).
Error: a failure after the renewal time or needing the operator, a ceiling
reached, clock skew, expiry. Certificate state is on the admin socket
(§43.2), not `/readyz`.

---

# 69. Health endpoints

Expose only:

```text
GET /healthz
GET /readyz
```

Responses should reveal almost nothing.

Example:

```text
200 ok
```

`/healthz`:

```text
process/event loop alive
```

`/readyz`:

```text
configuration loaded
sandbox applied
server accepting traffic
```

Do not return:

- backend URLs;
- API-key names;
- model credentials;
- filesystem paths;
- verbose failure stacks.

Detailed backend status belongs in logs, not a public endpoint.

`/robots.txt` and, when configured, `/` (§11.3) are the only other
unauthenticated ingress paths, and follow the same rule.

---

# 70. Optional backend health

Phase 2 may add passive health:

- mark recent failing backend temporarily unavailable;
- short cooldown;
- exponential recovery;
- bounded state.

Optional active checks may use a configured trusted path such as vLLM `/health`, but this is an internal request, never a public proxy route.

Do not add complex service discovery.

---

# 71. CORS

CORS disabled by default.

If explicitly enabled:

```yaml
server:
  cors:
    allowed_origins:
      - https://specific.example
```

Do not default to:

```text
*
```

Coding agents do not need browser CORS.

---

# 72. Error format

Return OpenAI-like errors where practical:

```json
{
  "error": {
    "message": "rate limit exceeded",
    "type": "rate_limit_error",
    "param": null,
    "code": "rate_limit_exceeded"
  }
}
```

Never return:

- Go stack traces;
- backend hostnames unless explicitly safe;
- filesystem paths;
- secret names;
- raw backend bodies;
- raw qualifier prompts.

---

# 73. Request IDs

Generate an internal request ID for every accepted request.

Example:

```text
req_01K2...
```

Return:

```text
X-Request-ID
```

If accepting a client-provided request ID at all:

- validate charset;
- bound length;
- log it separately from the internal ID.

Do not make security decisions using client request IDs.

---

# 74. Graceful shutdown

On SIGTERM/SIGINT:

1. stop accepting new connections;
2. reject new inference admissions;
3. let active streams finish up to a configured deadline;
4. cancel remaining upstream contexts;
5. settle available accounting;
6. flush accounting writer;
7. close listeners/files;
8. exit.

Example:

```yaml
shutdown:
  grace_period: 30s
```

---

# 75. Bifrost features intentionally adopted

Mellomting should borrow the useful gateway ideas, not the entire product.

| Bifrost-like concept | Mellomting implementation |
|---|---|
| Virtual keys | File-backed opaque API keys |
| Model restrictions | Per-key public-model ACL |
| Request limits | Per-key/global token bucket |
| Token limits | Per-key fixed UTC token windows |
| Weighted routing | Weighted backend strategies |
| Retry/backoff | Small bounded retry policy |
| Fallbacks | Backend group failover |
| Provider exclusion under limit/failure | Backend eligibility state |
| Token observability | JSONL accounting |
| Per-request latency/status | Structured operational logs |
| Guardrails | Optional local qualifier interface |
| Session/routing affinity | Responses affinity; optional sticky routing later |

Features deliberately not copied:

- dashboard;
- SQL control plane;
- dynamic plugins;
- provider governance hierarchy;
- cost/budget database;
- arbitrary external content fetch;
- enterprise policy language;
- massive provider matrix in v1.

---

# 76. Suggested configuration

A representative hardened local setup:

```yaml
version: 1

server:
  listen: /run/mellomting/mellomting.sock

  max_header_bytes: 32768
  max_body_bytes: 16777216
  max_response_bytes: 67108864
  max_inflight_requests: 64
  max_buffered_request_bytes: 67108864

  read_header_timeout: 5s
  read_body_timeout: 60s
  idle_timeout: 120s
  stream_idle_timeout: 120s
  stream_write_timeout: 30s

security:
  backend_network:
    mode: loopback-only

  landlock:
    mode: required
    minimum_abi: 4

logging:
  format: json
  level: info

accounting:
  enabled: true
  path: /var/log/mellomting/usage.jsonl
  ensure_stream_usage: true
  replay_on_start: true
  queue_size: 4096
  overflow: drop-and-alert
  fsync: interval
  fsync_interval: 5s

limits:
  global_requests_per_second: 100
  global_burst: 200

backends:
  local-a:
    url: http://127.0.0.1:8001
  local-b:
    url: http://127.0.0.1:8002

models:
  qwen-coder:
    type: generation
    strategy: least-inflight

    policy:
      max_output_tokens: 32768

    backends:
      - local-a
      - local-b
```

Qualifiers remain shelved for the first release (§96). The
`qualifiers:` block shown below is retained only as a forward-compatible
design sketch, not an accepted v1 source field:

```yaml
# Not accepted in v1 — forward-compatible design sketch only.
qualifiers:
  safety-audit:
    backend: guard-a
    model: Qwen/Qwen3Guard-Gen-0.6B
```

---

# 77. Example users file

```yaml
version: 1

keys:
  - id: 4f92c16a0b7de831
    name: codex
    secret_hash: "hmac-sha256:..."

    enabled: true
    expires_at: null

    models:
      - qwen-coder

    limits:
      requests_per_second: 4
      burst: 8
      concurrent_requests: 4
      tokens_per_hour: 500000
      tokens_per_day: 5000000

  - id: b8170d34ac290fe6
    name: opencode
    secret_hash: "hmac-sha256:..."

    enabled: true
    expires_at: "2026-12-31T23:59:59Z"

    models:
      - "*"

    limits:
      requests_per_second: 8
      burst: 16
      concurrent_requests: 8
```

Wildcard model permission should be explicit and easy to spot in review.

---

# 77a. Operator interface, initialization, and key contracts

This section fixes the operator-facing interface in RFC 2119 terms. It is the
normative contract for `init`, `install`, configuration lookup, the source
schema, discovery, and client API keys. The UX plan
(`docs/UX_SIMPLIFICATION_PLAN.md`) is the execution ledger; this section is
authoritative.

## 77a.1 Configuration lookup (D1)

Every config-dependent CLI command MUST use one resolver:

1. an explicit `--config-dir DIR` (reading `DIR/config.yaml`) or
   `--config PATH`, when supplied, never falling back; the two exclude each
   other;
2. for root, and for a setuid binary (real and effective user differ),
   `/etc/mellomting/config.yaml`; neither MUST consult `HOME` or `XDG_*`,
   which under `sudo` may be the invoking user's;
3. for anyone else, whichever of `/etc/mellomting/config.yaml` and
   `$XDG_CONFIG_HOME/mellomting/config.yaml` exists. With both, the command
   MUST refuse and name them; with neither, it MUST say so. A per-user
   configuration or its directory that is a symlink, is owned by someone
   else, or is group- or world-writable MUST be refused.

Only "does not exist" counts as absent: an unreadable system configuration is
never a reason to use another. A service manager MUST pass `--config-dir`
or `--config` (the systemd unit and the LaunchAgent pass `--config`, which
units already installed rely on), so what a managed daemon loads never
depends on its environment; `serve` logs the path it loaded and where it
came from.

The working directory MUST NOT be consulted. These commands are routinely run
as root, and an implicit `./config.yaml` would let anyone who can write to a
directory root happens to run from supply the configuration — and with it
`auth.users_file`, `auth.pepper_file`, the backends, and the sandbox mode. A
local directory is used by naming it: `--config-dir .`.

`auth.users_file` and `auth.pepper_file` MUST be absolute paths, so the auth
files a privileged `key` command reads and rewrites never depend on the
working directory. Left out, they are `users.yaml` and `auth.pepper` in the
configuration's directory, made absolute when it is loaded:
`/etc/mellomting` for the system configuration, the XDG directory for a
user's.

`mellomting init` differs because it creates a file. Without `--config-dir`, root
writes `/etc/mellomting` (on macOS, where nothing runs a root-owned
configuration, it refuses) and anyone else writes the per-user directory.
It refuses where that would leave both configurations.

`init` writes the users file and pepper beside the configuration and
leaves them out of it.
Configuration flags follow the command: `mellomting --config-dir X serve` is
invalid. The accepted shape is `mellomting <command> [subcommand] --config-dir DIR`.
`--init` is an alias for the `init` command.

## 77a.2 Initialization transaction (D3, D4, D5)

A local proxy configuration MUST name at least one `--backend` or enable
`--connectors` (§104). Bare `init` is a usage
error and MUST NOT create an incomplete scaffold. Systemd installation retains
its separate commented scaffold behavior.

For a local non-system installation, config, users, and pepper MUST share one
parent directory. The resolved config destination is the completion marker and
is published only after both auth entries are durably synchronized. The
initialization order is fixed: resolve absolute paths; validate arguments,
platform policy, every destination, and the destination directory's ownership
and mode; derive the network policy from the server URLs; render config and users bytes in
memory and generate pepper bytes; validate the in-memory representation;
create three mode-0600 temporary files in the destination directory; write and
fsync each; publish pepper and users using an atomic create-only hard link from
each temporary file to its final name, then unlink the temporary names; fsync
the parent directory; publish the config destination with the same create-only
link and unlink its temporary name; fsync the parent directory again.

`os.Rename` MUST NOT be used to publish these files. Publication uses a
same-directory, directory-FD-relative `linkat(temp, final)` that fails when
the final path exists. The destination directory MUST be owned by the
effective user and MUST NOT be group- or world-writable. Init MUST refuse if
any destination already exists, reject symlinks and other non-regular
destination conditions, and clean up only files created by the failed
invocation and only when their identity can be established safely. Crash
recovery is fail-closed: remaining create-only files are reported for manual
inspection and are never overwritten on a re-run. This is fail-closed, not
fully transactional across crashes.

Local `init` writes config, users, and pepper as `0600`. Systemd provisioning
retains `0640 root:mellomting` for those files.

## 77a.3 Local sandbox behavior (D2)

On Linux, `--sandbox` selects Landlock and seccomp. On macOS it selects Seatbelt.
All default to `best-effort` (§53.1), which `init` leaves implicit in the
generated file. Disabling confinement requires an explicit `--sandbox disabled`.

With `--sandbox required`, `init` MUST check platform support before
writing. If confinement is unavailable or the Landlock ABI is below the
minimum, it MUST fail and identify the explicit `--sandbox best-effort`
alternative.

## 77a.4 Discovery scope, limits, and response (D6, D7, D8, D9, D10)

Discovery MUST query only server URLs explicitly provided by the operator. It
MUST NOT scan the host, network, DNS, container runtime, or service manager,
and MUST NOT perform network reads during configuration loading or reload.
During service the configured servers are polled as specified in §15. Server URL hosts MUST be literal IPv4 or IPv6 addresses with
explicit ports; an empty host is invalid and DNS names are not resolved.

Fixed initial limits: at most 16 servers per init; 256 models per server; 1,024
unique public models; 1 MiB response bytes per server; 256 bytes per model ID;
3-second connect timeout; 10-second response-header timeout; 15-second total
request timeout.

Discovery uses `GET <base_url>/v1/models` with MPTCP disabled, the derived
backend-network policy enforced on every connection, HTTP proxying disabled
regardless of environment, redirects disabled, response compression disabled,
no retries, no client Authorization/Proxy-Authorization/X-Api-Key/forwarding/
proxy-identity headers, `Accept: application/json`, and no request body. Only
HTTP 200 is accepted. A present `Content-Type` is parsed with
`mime.ParseMediaType` and must be `application/json` (parameters allowed); a
truly absent header is accepted. Raw response bodies are never included in
errors or logs.

The response MUST be decoded as a bounded subset: top-level `object == "list"`,
non-null `data`, each entry `object == "model"`, and each `id` valid UTF-8,
non-empty, at most 256 bytes, with no Unicode control/format character, no
Unicode line/paragraph separator, and no leading/trailing Unicode whitespace,
with no duplicate ID within one server. An `id` MUST NOT be `*` or contain a
comma: `*` is the model-ACL wildcard and a comma separates entries in
`key create --models`, so a discovered ID that is either would let the queried
server name a model the authorization language reads as a sentinel.

Backend arguments accept `--backend URL` and `--backend NAME=URL`;
`--server` remains a deprecated alias. A sole
unnamed backend is named `local`; multiple unnamed backends are named `local-1`,
`local-2` in argument order. If any explicit name is used, all backends MUST
have explicit names. Explicit names match `^[a-z][a-z0-9-]{0,62}$`, are unique,
and URLs pass backend base-URL validation including a literal IP, explicit
port, and no userinfo/path/query/fragment. Canonical `(scheme, IP, port)`
destinations are unique after normalizing IP spellings and unmapping
IPv4-mapped IPv6 addresses.

`init` MUST validate the supplied server addresses offline. Model discovery
starts during service (§15). `--dry-run` writes the exact config YAML to
stdout, a setup summary to stderr, and no files.

## 77a.5 Source configuration schema (D11)

In version 1, `backends` names the inference backends, lists a model’s
replicas, or lists a connector’s local URLs under `attach`. At each location
the loader MUST accept `servers` as a deprecated alias and reject both
spellings in one mapping. New and effective configurations use `backends`.
`config upgrade` applies the rename on request; `--dry-run` previews it.

```yaml
version: 1

server:
  listen: 127.0.0.1:8080

backends:
  local-a:
    url: http://127.0.0.1:8000
  local-b:
    url: http://127.0.0.1:8010

models:
  qwen3.8-27b:
    backends: [local-a, local-b]
  qwen-coder:
    backends: [local-b]
```

Backend fields are `url` (required) and `api_key_file`, `relay_upstream_errors`,
`max_concurrency`, `queue_size`, `queue_timeout` and `request_timeout` (optional). Model fields
are `type` (optional, default generation), `backends` (required), `upstream_model`
(optional, default public map key), `strategy` (optional; single when one
server, least-inflight when several), and `policy` (optional). `qualifiers:` is rejected as an unknown source field.

Static TLS uses the presence of its two file fields with no `mode` field; both
`cert_file` and `key_file` are required together, an empty TLS block enables
nothing, and `mode` is rejected. `acme` is the sibling for native ACME (§68).

## 77a.6 Deterministic normalization (D12)

Normalize source form before applying defaults and validation. For each compact
public model in UTF-8 bytewise sorted public-model order and each referenced
server in YAML order: verify the server exists and is not repeated; compute
`sha256(publicModel + "\x00" + serverName)`; create the internal backend name
`"auto-" + serverName + "-" + first 12 lowercase hex characters of the digest`;
reject the impossible generated-name collision; copy server URL and API-key
path into the backend; set `upstream_model` to the public/discovered model ID;
create a backend reference with weight 1. The normalized model copies `type`,
`strategy`, and `policy`; empty type defaults to `generation`, empty strategy
defaults to `single` for one server, otherwise `least-inflight`.

The resulting runtime `Config.Backends` and `Config.Models` use the existing
types and contain no source-only state. `config show-effective` emits a fully
defaulted backend-oriented version-1 document that can be fed back into
`config check`; synthetic internal backend names never appear in
operator-facing configuration.

## 77a.7 Key creation and API-key format (D14, D18)

`key create NAME` grants every model unless `--models` narrows it: the
wildcard is the default, and it is written into the users file explicitly so
a review of the file sees the grant. In `--models`, `*` is accepted only on its
own: mixed with named models it is a usage error rather than a list that
collapses to the wildcard, and an empty list is an error rather than a key
that can reach nothing. Configuration validation rejects a public model named
`*` or containing a comma, so a configured name is always a plain model.

Every generated and accepted client API key MUST have exactly the form
`sk-<username>-<keyid>-<secret>` with `username` matching
`^[a-z][a-z0-9_]{0,31}$`, `keyid` 8 random bytes as 16 lowercase hex characters,
`secret` 32 random bytes (256 bits) as 64 lowercase hex characters, no empty
segment, and no additional separator or suffix. Only this grammar is accepted;
oversized inputs are rejected before segment parsing. The username equals
`key create --name` and is stored as the key's human-visible name.

On success, `key create` stdout contains the raw key and a trailing newline
only; all human context goes to stderr. The raw key is printed exactly once.

## 77a.8 Installation command (D15, D16)

`mellomting install [--systemd]` is the sole installation command shape; a
top-level `--install` alias MUST NOT exist. For an existing systemd config the
installer MUST NOT require it to validate (a previously installed scaffold is
deliberately invalid until edited). If the regular, non-symlink config
explicitly names a fixed default auth path, create that artifact only when it
is missing; otherwise never create custom auth files, parent directories, or
unrelated default auth files. Existing config and auth files are never
rewritten. Referenced default auth paths are determined with a bounded,
no-side-effect YAML source parse; a parse failure creates no auth files. For a
newly created default scaffold, generate the fixed default pepper and empty
users file. The installer MUST NOT start a deliberately invalid configuration
automatically.

Routine success output follows the human-output policy: one completion line
and at most three next actions, with no artifact/permission inventory and no
design rationale.

## 77a.9 Listener syntax (D17)

`init --listen` defaults to `127.0.0.1:8080`. A value beginning with `/` is a
Unix socket and must be an absolute, cleaned path; every other value is parsed
with `net.SplitHostPort`; the host is empty or a literal IP address; the port
is decimal in 1..65535. Empty TCP hosts are accepted as a wildcard bind subject
to the same TLS-or-explicit-plaintext policy as `0.0.0.0` and `[::]`. Relative
paths, hostnames, URL schemes, bare ports, zone-scoped IPv6, and unbracketed
IPv6 are rejected. Generate the value as the one-line `listen`. If the
TCP host is empty, unspecified, or non-loopback and static TLS is absent, also
generate `allow_plaintext_non_loopback: true`.

## 77a.10 Security invariants

- Discovery never connects outside the policy derived from explicit servers.
- Every discovery connection has MPTCP disabled.
- Redirects cannot escape the validated destination.
- No client credential or proxy identity header reaches a server.
- Local proxy initialization accepts no backend credentials. Connector initialization uses the credentials specified in §104.
- Raw discovery error bodies are never logged or returned.
- All discovery inputs and outputs are bounded.
- Local proxy initialization validates server addresses before publishing files. It MUST NOT contact the inference servers.
- Init never overwrites an existing final path and never follows a
  final-component symlink.
- New local config, users, and pepper files are mode 0600.
- Pepper comes from `crypto/rand` with 64 random bytes before base64.
- The empty users file authenticates nobody.
- Backend-oriented source config is normalized before the strict internal
  validation boundary.
- Development-era backend fields such as `base_url` are rejected.
- Live discovery MUST NOT override an explicit model mapping (§15) or grant a client access outside its model ACL.
- Wildcard key authorization is never inferred.
- Raw API keys and peppers are never logged.
- A username parsed from a presented credential is never logged.
- API-key usernames and both hexadecimal segments satisfy the D18 grammar.
- Only the D18 key format is accepted.

---

# 78. Suggested package layout

```text
cmd/
  mellomting/
    main.go
    config_path.go
    init.go
    install.go
    serve.go

integration/
  ux_journey_test.go

internal/
  accounting/
    record.go
    writer.go
    replay.go
    usage.go

  auth/
    key.go
    store.go
    hmac.go
    reload.go

  backend/
    backend.go
    client.go
    health.go

  config/
    config.go
    load.go
    validate.go
    source.go

  connector/          # §104: attach registry (edge) and the attaching client
    edge.go
    client.go
    conn.go

  acme/           # §68: issuance, renewal, storage, port-80 handler
    manager.go
    policy.go
    storage.go
    transport.go
    http.go

  discovery/
    discovery.go

  httpapi/
    server.go
    errors.go
    headers.go
    models.go
    responses_affinity.go

  landlock/
    landlock_linux.go
    landlock_other.go
    policy.go

  limiter/
    requests.go
    concurrency.go
    tokens.go
    memory.go

  logging/
    logging.go

  proxy/
    request.go
    response.go
    sse.go
    usage_parser.go

  routing/
    router.go
    roundrobin.go
    leastinflight.go

  securefile/
    open_linux.go
    atomic.go

  tlsconfig/
    tls.go

  version/
    version.go
```

Do not create public `pkg/` packages until there is an actual external API to support.

---

# 79. Small internal interfaces

Keep interfaces narrow.

```go
type Authenticator interface {
    Authenticate(token string) (*Principal, error)
}

type Router interface {
    Select(ctx context.Context, model string, hint RouteHint) (*Backend, error)
}

type Qualifier interface {
    QualifyInput(ctx context.Context, doc InputDocument) (Verdict, error)
    QualifyOutput(ctx context.Context, doc OutputDocument) (Verdict, error)
}

type UsageSink interface {
    Record(UsageRecord) bool
}
```

Avoid interface-heavy architecture for internal code that has only one implementation.

---

# 80. Security-sensitive parser tests

Mandatory fuzz/unit targets:

```text
Authorization parser
API-key parser
YAML config parser
YAML users parser
public model extraction
previous_response_id extraction
max-token field extraction
backend URL validation
header filtering
SSE framing
streaming usage extraction
Responses response-ID extraction
qualifier structured verdict parser
OpenAI-style error rewriting
backend error diagnostic extraction
ACME port-80 redirect host (FuzzRedirectHost)
ACME attempts.json (FuzzLoadAttempts)
ACME certificate.json (FuzzLoadCertMeta)
ACME Retry-After (FuzzRetryAfter)
ACME problem detail redaction (FuzzDescribe)
ACME key and chain PEM (FuzzParseKey, FuzzLoadPair)
ACME order.json and account.json (FuzzLoadOrder, FuzzLoadAccountURL)
```

Fuzz with arbitrary bytes.

---

# 81. HTTP/security integration tests

Tests MUST verify at least:

- unauthenticated inference -> 401;
- malformed bearer token -> 401;
- unknown key -> 401;
- disabled key -> 401;
- expired key -> 401;
- valid key + unauthorized model -> hidden/restricted error;
- `/v1/models` is ACL-filtered;
- unknown paths never reach backend;
- backend admin paths never reach backend;
- client Authorization is not forwarded;
- client `x-api-key` is not forwarded;
- backend credential is injected only internally;
- oversized headers fail;
- oversized bodies fail before excessive allocation;
- compressed request body is rejected;
- global concurrency is bounded;
- per-key concurrency is bounded;
- backend queue is bounded;
- request RPS limits work;
- token quota survives daemon restart/replay;
- a disconnected client cancels upstream;
- a slow client cannot hold an unbounded writer forever;
- a partial stream is never retried;
- response-ID access cannot cross API keys;
- unknown response IDs are never sprayed across backends;
- raw prompts never appear in logs;
- API keys never appear in logs;
- backend secrets never appear in logs;
- raw backend error content never appears in logs.

---

# 82. Landlock integration tests

On a kernel supporting the required ABI, run a test process using Mellomting's real sandbox builder.

After confinement, verify failure when attempting:

```text
read /etc/shadow
read an unrelated user's home
read auth.pepper
read backend secret file
write /tmp
create arbitrary files
execute /bin/sh
bind a new TCP listening port
connect to a non-allowed TCP port
signal an unrelated process where scoped restrictions apply
connect to disallowed abstract Unix sockets
```

Also verify success for intentional operations:

```text
accept on pre-opened listener
connect to configured vLLM port
write accounting through intended mechanism
read users.yaml for SIGHUP reload
```

Run operations from multiple goroutines/OS threads after sandbox activation.

---

# 83. MPTCP regression test

The listener and backend dialer constructors MUST be tested to confirm they explicitly set:

```text
MultipathTCP(false)
```

Do not rely on the CI host lacking MPTCP.

A source-level/unit assertion around the constructors is acceptable in addition to integration testing.

---

# 84. Fake backend test harness

Build a small in-process fake OpenAI backend for tests.

It should simulate:

```text
normal JSON response
Chat SSE response
Responses SSE response
usage-only final chunk
slow headers
slow stream
client cancellation
429
500
502
503
malformed JSON
malformed SSE
huge SSE event
partial stream then disconnect
response ID creation
retrieve response
cancel response
backend auth verification
```

Use it for deterministic tests rather than depending only on real vLLM.

---

# 85. Real vLLM compatibility tests

Nightly/manual integration should test against current vLLM.

At minimum:

```text
/v1/models
/v1/chat/completions
Chat streaming
tool calls
structured output passthrough
/v1/completions
/v1/responses
Responses streaming
Responses previous_response_id
Responses retrieve
Responses cancel
/v1/embeddings
stream usage accounting
client cancellation
```

Record the tested vLLM version in `COMPATIBILITY.md`.

---

# 86. Coding-agent compatibility tests

Test real clients where practical:

- Codex-style Responses API client;
- OpenCode;
- Aider;
- generic official OpenAI SDK clients.

The desired client configuration is only:

```text
base URL
API key
public model name
```

No Mellomting-specific SDK should be required.

---

# 87. Performance expectations

Inference is slow compared with proxy operations, so Mellomting should add very little latency.

Benchmarks should cover:

```text
HMAC auth
model lookup
rate limiter
request JSON rewrite
backend routing
raw response forwarding
SSE parse+forward
usage extraction
accounting enqueue
```

Security limits must not be disabled for benchmarks.

Avoid expensive password hashes per request.

---

# 88. Dependency policy

Prefer the Go standard library.

Expected justified dependencies:

```text
gopkg.in/yaml.v3
github.com/landlock-lsm/go-landlock
golang.org/x/sys        if required for secure file helpers
github.com/mholt/acmez/v3   ACME client for tls.acme, pinned to v3.1.7
```

acmez: only its `acme` subpackage is imported, and that package uses the
standard library alone; the module's other requirements serve its tests and
top-level package and are not compiled in. It bounds its own retries, and
supports ARI (RFC 9773) and `replaces`, which `golang.org/x/crypto/acme`
lacks: without ARI there is no early renewal on revocation, and without
`replaces` a renewal is not exempt from the CA's rate limits.
`github.com/caddyserver/certmagic` was ruled out by its dependency tree.

Every dependency should have a reason.

Do not import an entire framework for one helper.

---

# 89. Build and supply-chain security

CI should run:

```text
go test ./...
go test -race ./...
go vet ./...
staticcheck ./...
govulncheck ./...
```

Also:

- CodeQL;
- dependency review;
- fuzz tests;
- secret scanning;
- release SBOM;
- checksum generation;
- signed release artifacts;
- SHA-pinned GitHub Actions;
- Dependabot or Renovate.

Release artifacts:

```text
mellomting-linux-amd64
mellomting-linux-arm64
SHA256SUMS
SBOM.spdx.json
signatures
```

Use:

```text
-trimpath
```

and capture:

```text
version
git commit
build date if reproducibility policy permits
Go version
```

---

# 90. No hidden telemetry

The binary MUST NOT automatically:

- phone home;
- check for updates;
- send crash reports;
- send usage metrics;
- contact a project API.

`mellomting version` can display the installed version.

Operators can check releases themselves.

This is both a privacy and Landlock simplification.

---

# 91. Phase 0 — repository skeleton

Implement:

- module/repository;
- CLI skeleton;
- config loader;
- strict config validation;
- structured logging;
- signal framework;
- CI;
- `SECURITY.md`;
- `THREAT_MODEL.md`;
- `HARDENING.md`;
- version embedding.

Acceptance:

```text
mellomting version
mellomting config check
mellomting sandbox check
```

work.

No inference yet.

---

# 92. Phase 1 — secure single-backend proxy

Implement:

- Unix + loopback listener;
- API-key generation/storage;
- bearer auth;
- key ACL;
- `/v1/models`;
- `/v1/chat/completions`;
- `/v1/completions`;
- `/v1/responses`;
- Responses retrieve/cancel;
- `/v1/embeddings`;
- bounded JSON parsing;
- model rewrite;
- header sanitation;
- backend auth;
- streaming;
- request IDs;
- basic operational logs;
- no generic catch-all route.

Use only one backend per public model initially.

Acceptance:

A coding agent can use Mellomting against two different local vLLM processes by selecting different public model names.

---

# 93. Phase 2 — routing and resilience

Implement:

- multiple equivalent backends per public model;
- round-robin;
- least-inflight;
- weights;
- backend concurrency limits;
- bounded backend queues;
- conservative retries;
- fallbacks;
- passive health state;
- Responses affinity map.

Acceptance:

- pre-stream backend failure can safely move to another backend;
- post-stream backend failure is returned, never retried;
- stateful Responses requests stay on their owning backend.

---

# 94. Phase 3 — accounting and abuse controls

Implement:

- usage parser;
- stream usage acquisition;
- JSONL accounting;
- replay;
- usage CLI;
- RPS limiter;
- global limiter;
- concurrency limiter;
- token windows;
- generative output cap;
- conservative unknown-usage handling.

Acceptance:

```text
mellomting usage --key <id> --since 24h
```

matches known backend usage for normal completed requests.

Daily/hourly quotas remain in force after daemon restart.

---

# 95. Phase 4 — Landlock hardening

Implement:

- ABI detection;
- required/best-effort/disabled modes;
- minimum ABI enforcement;
- filesystem rules;
- TCP connect rules;
- IPC scopes;
- all-thread synchronization;
- explicit MPTCP disable;
- startup confinement sequence;
- sandbox self-check output;
- hardened systemd unit.

Acceptance:

All Landlock integration tests pass on the target GB10/kernel.

The daemon begins accepting requests only after the effective sandbox is confirmed.

---

# 96. Phase 5 — qualifier framework

> **Status: shelved for the first release.** The qualifier framework is
> deferred beyond v1. The design in §45–52 remains authoritative for a later
> release. The v1 source schema (D11) has no `qualifiers` key, so a qualifier
> configuration is refused by the strict decoder as an unknown field. That
> rejection is the whole control: there is no qualifier type in the runtime
> configuration, no separate startup check, and no request pipeline hook in
> v1. A later release re-adds the schema and the runtime together.

Implement:

- qualifier backend abstraction;
- bounded internal qualifier client;
- input-document extraction;
- structured verdict parser;
- audit mode;
- block mode;
- timeout;
- explicit fail policy;
- qualifier accounting metadata;
- local-only default.

Test first with a small Qwen3Guard-Gen deployment.

Do not implement streaming output block in this phase.

---

# 97. Phase 6 — TLS convenience

This phase ships static TLS (PLAN §67) and, later, native ACME (PLAN §68).

Implement:

- static certificate/key mode;
- TLS tests;
- secure TLS defaults.

ACME brought persistent certificate storage, renewal under the sandbox and
egress to the CA; §68 records how each is bounded.

Reverse-proxy TLS remains the recommended hardened deployment.

---

# 98. Phase 7 — defence-in-depth review

Before a stable `1.0`:

- manual threat-model review;
- independent code review if available;
- fuzz corpus review;
- dependency review;
- host-hardening test;
- Landlock bypass review;
- file-descriptor review;
- log-secret audit;
- request-smuggling tests;
- slowloris tests;
- load tests;
- response-affinity abuse tests;
- qualifier bypass/failure tests (only if a qualifier is enabled; shelved
  for v1, see §96).

Review the post-start seccomp allowlist (§65) on toolchain changes.

---

# 99. Definition of MVP

The MVP is complete when Mellomting provides:

```text
single Go binary
YAML config
YAML users/key DB
opaque bearer keys
per-key model ACL
OpenAI-compatible core inference routes
multiple public models
multiple local vLLM endpoints
correct SSE streaming
bounded HTTP resources
request/concurrency rate limiting
token accounting per key
token quotas
JSONL accounting
Landlock post-start confinement
hardened systemd unit
```

The qualifier can arrive immediately after MVP if necessary, but its interface should be anticipated in the request pipeline.

Decision for the first release: the qualifier is shelved (§96). Config stays
forward-compatible, and `serve` fails closed when a qualifier is configured.

---

# 100. Definition of "secure enough for normal deployment"

Do not call Mellomting production-ready merely because requests proxy successfully.

A stable release should satisfy all of the following:

- no known authentication bypass;
- no public admin API;
- all request paths allow-listed;
- no credential forwarding bug;
- no content logging by default;
- key DB contains no plaintext secrets;
- strict file-permission checks;
- bounded memory and queues;
- client disconnect cancellation;
- safe retry semantics;
- token/accounting tests;
- stateful Responses routing tests;
- Landlock applied to all threads;
- MPTCP explicitly disabled;
- target host passes Landlock self-tests;
- systemd hardening documented;
- dependency/security scans clean or exceptions documented;
- real coding-agent integration tests pass.

---

# 101. Future ideas — only if justified

Possible later work:

- Prometheus metrics on a separate local/Unix listener;
- optional mTLS;
- optional OIDC;
- systemd socket activation;
- per-model global quotas;
- rendezvous-hash routing;
- better provider adapters;
- persistent response affinity;
- remote accounting sink;
- streaming qualifier adapter;
- built-in secret detector;
- cgroup-aware resource metrics.

Every proposed feature should answer:

> Does this preserve Mellomting's advantage of being small, predictable, and auditable?

If not, leave it out.

---

# 102. Research notes / upstream facts used by this plan

These are implementation references, not dependencies on exact upstream behaviour forever.

## vLLM

Current vLLM documentation describes an OpenAI-compatible server with, among other endpoints:

- `/v1/completions`
- `/v1/chat/completions`
- `/v1/responses`
- `/v1/responses/{response_id}`
- `/v1/responses/{response_id}/cancel`
- `/v1/embeddings`

It also documents Anthropic Messages compatibility and vLLM-specific administrative endpoints that Mellomting must never expose through a catch-all proxy.

Reference:

- https://docs.vllm.ai/en/latest/serving/online_serving/

vLLM's streaming usage documentation notes that Chat/Completions stream usage can be requested with `stream_options.include_usage`, or forced server-side.

Reference:

- https://docs.vllm.ai/en/latest/features/per_request_metrics/

## Landlock

Linux Landlock is intended as an unprivileged, stackable sandbox and provides filesystem, network, and IPC restriction features. TCP bind/connect rules are port-oriented; newer kernel ABIs also add additional features.

Reference:

- https://docs.kernel.org/userspace-api/landlock.html

The Go Landlock library documents all-goroutine restriction, network restriction, IPC scoping, and the important Multipath TCP caveat.

References:

- https://github.com/landlock-lsm/go-landlock
- https://pkg.go.dev/github.com/landlock-lsm/go-landlock/landlock

Go's `net` package provides explicit `SetMultipathTCP(false)` controls for both listeners and dialers.

Reference:

- https://pkg.go.dev/net

## CertMagic

CertMagic is Caddy's Go library for automated certificate issuance and renewal and can be embedded independently of the complete Caddy server.

Reference:

- https://github.com/caddyserver/certmagic

## Bifrost concepts

The useful concepts intentionally retained from Bifrost include:

- virtual-key-like access;
- model restrictions;
- request/token limits;
- bounded retries/fallbacks;
- token/latency observability;
- optional request/response guardrails.

References:

- https://docs.getbifrost.ai/features/governance/virtual-keys
- https://docs.getbifrost.ai/features/governance/budget-and-limits
- https://docs.getbifrost.ai/features/governance/routing
- https://docs.getbifrost.ai/features/retries-and-fallbacks
- https://docs.getbifrost.ai/features/observability/default
- https://docs.getbifrost.ai/enterprise/guardrails

## Qwen3Guard

Qwen3Guard includes generative guard models and a distinct stream-oriented variant intended for incremental safety classification.

Reference:

- https://github.com/QwenLM/Qwen3Guard

---

# 103. Final project rule

Prefer a feature with explicit limits an operator can audit.

---

# 104. Connector backends

Inference servers the proxy cannot reach attach themselves: a Mellomting
configured to attach runs next to the server, dials the proxy, and the models the server
advertises are served under the connector key's namespace with no
configuration change. "Connector" means this attaching process, not the §3
non-goal "connector execution": nothing is executed.

## 104.1 Problem

A backend on a host the proxy cannot reach (a rented GPU instance with no
inbound access, a machine behind NAT) cannot be a configured server: the
proxy would have to dial it. Adding each such backend to the
configuration also means a restart per model.

## 104.2 Mechanism

- A connector is a `mellomting serve` whose configuration has an `attach`
  section (edge URL, connector key file, local servers). It runs next to the
  inference server and dials the proxy's ordinary ingress listener, one
  connection per server. A daemon that attaches does nothing else: the
  configuration may not also name a listener, keys, servers or models,
  and the sandbox grants TCP connect to the edge's and servers' ports,
  the resolver when one of them is named by hostname, and nothing else.
  Connectors and clients share the edge's listener; there is no second port.
- It authenticates with a **connector key** and requests
  `GET /v1/agent/attach` over HTTP/1.1 with `Connection: Upgrade` and
  `Upgrade: mellomting-agent/1`. The proxy answers
  `101 Switching Protocols`.
- The roles then reverse: the proxy is the HTTP/2 client and the connector the
  HTTP/2 server, speaking prior-knowledge HTTP/2 over that connection.
  Each forwarded request is one stream; streaming, cancellation and flow
  control come from the protocol.
- The connector relays exactly the proxy's allow-listed routes (§11.1) to its
  local server, with no encoded or dot segments and no query, and nothing
  else.
- On attach the proxy reads the connector's `GET /v1/models` with the same
  strict parser configured servers use (§77a.4, `discovery.ParseModelCards`) and
  registers each id as `<namespace>/<id>`, with the context window the
  server reports (MODEL_METADATA_DESIGN §1, §3). `/v1/models` lists the
  window as `context_length`, the minimum across replicas, and nothing
  else from the card. A model list does not say whether a model generates,
  embeds or decides, so attached models have no type (§13) and every kind
  of endpoint reaches them; the server rejects what it cannot serve.
- An attachment can detach between routing and forwarding. The proxy then
  routes the request to another replica without spending a retry attempt,
  or answers 503 when none is left. A stored Responses API response lives
  on the attachment that created it; once that attachment detaches,
  follow-ups and retrieval answer "not found", even when the same connector
  has attached again.
- Attached backends go through the same admission, header and request
  timeouts, response bounds, SSE handling, accounting and sanitized errors
  as configured ones.

## 104.2a Installation

A connector host installs and runs like a proxy: the same binary, account,
unit and `/etc/mellomting`. `mellomting init --edge URL` writes the
attach-only configuration:
- It prompts for a masked key on a terminal or reads it from a pipe or file
  with `--key-stdin`, trims surrounding whitespace, and checks it with the proxy
  first, using the attach path without the upgrade (426 means accepted).
  Nothing is written if the key is refused.
- It writes the key, and copies of `--ca-file` and `--backend-key-file`,
  beside the configuration with init's create-only rules (§77a), so the
  service account reads them wherever the originals were.

`mellomting connector check` repeats the key check and probes the servers for
an existing configuration.

## 104.3 Recovery

The connector recovers without operator action:

- It attaches only once its local server lists a model, polling every 5
  seconds, so it can start before the server has loaded its model.
- While attached it re-checks the server every 15 seconds. A failed check
  counts only while nothing is in flight and nothing was served recently:
  a busy server answers the check slowly, and live traffic is better
  evidence. After two counted failures in a row it detaches; it attaches
  again when the server returns. If the model list changes, it opens a new
  attachment first and detaches the old one once the edge has read the new
  list and kept the connection open for 2 seconds (make before break): the
  edge refuses a list by closing the connection after reading it. At
  an attachment cap it replaces the old one in place instead: the old
  one's GOAWAY frees its slot (draining attachments do not count against
  the caps), and the new one attaches at once. The edge marks a 503 that
  this would lift with `Mellomting-Attach-Refusal: replaceable`, and sends
  the header on its 101 so a connector knows to expect it; from an edge
  that does not, any 503 counts. If the new attachment fails for any other
  reason, an overloaded edge or too many attachments still draining among
  them, the old one keeps serving and the connector tries again.
- The connector never cuts streams it can let finish. Detaching for a model
  change, a dead server or the connector stopping (SIGTERM) is a drain: HTTP/2
  GOAWAY, then up to 5 minutes for in-flight streams; on shutdown the
  daemon waits at most `shutdown.grace_period`. The
  proxy recognizes the GOAWAY frame on the connection and stops routing new
  requests to that attachment at once. Only a connection that is already
  gone is closed outright.
- Both ends send HTTP/2 keepalive pings (15 s interval, 15 s timeout). A
  silent network loss is detected on both sides: the proxy drops the
  models and the connector reconnects. Both ends advertise the
  protocol's minimum frame size (16 KiB): only complete frames count as
  activity, so a large one on a slow link would pass for silence.
- Reconnects back off exponentially from 1 to 30 seconds, jittered over
  [d/2, d). The backoff resets after a connection that held for a minute,
  or after a detach the connector chose.

Attached models leave the routing table when the connection ends, when
keepalive fails, and when the connector key no longer matches the key store:
revoked, disabled, expired, its secret rotated or its namespace changed.
The key check runs on every key-store reload (within about a second of a
`key` command) and every 5 seconds.

## 104.4 Connector keys and names

- A connector key is a users-file record with `connector: <namespace>` and no
  `models`, created only with the CLI
  (`mellomting key create NAME --connector NAMESPACE`).
- The namespace is the first segment of every name its connectors register;
  the connector cannot choose it. `*` registers advertised ids unprefixed, for
  single-operator setups, and may not register ids containing `/`, so it
  cannot reach into another namespace.
- **Register list (amendment, 2026-11-16, Brev pilot).** A connector key may
  carry `register:`, a list of `{id, as}` entries
  (`key create NAME --connector NS --register ID[=ALIAS],...`). With a list,
  only listed advertised ids register, each under `NS/<as>` (or `<as>`
  for `*`), with `as` defaulting to the id; requests reach the server under
  the advertised id, as configured models' `upstream_model` does (§13).
  Without a list, behaviour is unchanged (every advertised id).
  - The list is the edge operator's, like the namespace: a connector cannot
    widen it. Unlisted ids are ignored with one log line; a listed id the
    server does not advertise is logged and skipped.
  - Aliases follow the advertised-id character rules and contain no `/`.
    Under `*` the served name may not contain `/`, so a `*` key's
    `org/model` id needs an alias. No id is listed twice, and no two
    entries share a served name (validated by the CLI and at users-file
    load, fail closed).
  - The edge reads up to 1024 advertised models when a list is present and
    applies `connectors.max_models` to the listed matches only, so a server
    holding many models (Ollama) can attach while serving a few.
  - The list is part of the key record that attached connectors are re-checked
    against: changing it detaches the key's connectors, which re-attach and
    register under the new list.
  - Ownership and precedence below apply to served names unchanged: the
    first key wins a name, replicas share one key, a configured model wins.
- A public name belongs to the connector key that registered it first.
  Attachments of that key may serve it as replicas; another key cannot
  join it, so one key cannot intercept another's traffic.
- Advertised ids are ASCII letters, digits and `._:@+/-`, at most 256
  bytes, so a connector cannot register lookalikes of other names.
- A connector key MUST be rejected on every route except the attach path,
  exactly like an unknown key (401). A client key MUST be rejected on the
  attach path (401). With connectors disabled the attach path is a 404 for any
  authenticated caller.
- Client keys grant a namespace with a `NAMESPACE/*` entry in `models`. It
  also matches configured models whose names start with `NAMESPACE/`.
  Configured model names cannot end in `/*`.
- A configured model always wins over an attached one with the same name.

## 104.5 Configuration

```yaml
connectors:
  enabled: true                # default false
  max_attachments: 16          # all keys
  max_attachments_per_key: 8   # one key's share
  max_concurrency: 8           # admission cap per attachment
  queue_size: 32               # requests waiting for a slot, per attachment
  queue_timeout: 120s          # longest wait for a slot
  max_models: 16               # models one attachment may register
  max_quota_tokens: 262144   # most one request may count against a client's quota
```

The defaults live in `internal/config/validate.go`. With connectors enabled,
`backends` and `models` may be empty: an edge can serve attached models
only.

## 104.6 Security boundary

- The attach path carries inference traffic only. It cannot create keys,
  change configuration, policy or limits, or read anything back.
- Authority to attach comes only from a key an operator created offline
  (§29); the namespace is fixed by that key.
- The proxy makes no outbound connection for a connector, so the sandbox's
  connect rules are unchanged (§58). A connectors-only edge grants no TCP
  connect at all.
- While the admin socket is open, the edge asks each serving connector for
  its server's load at `GET /mellomting/backend-metrics`, which the connector
  answers itself (read from its server on demand, cached 2 s) and never
  relays. The poll bypasses admission and the attachment's counters; the
  reply is size-bounded, strictly decoded and clamped. `attach.metrics:
  false` lets the connector's operator refuse (404), and an older connector's 404
  means no metrics; 503 is a failed read, asked again soon. An edge that also sends `Mellomting-GPUs: 1` gets the
  host's GPUs from `nvidia-smi` (`attach.gpus`, on with metrics): a
  header rather than another query, since an older connector matches the
  query exactly. The connector starts `nvidia-smi` once in loop mode before
  the sandbox, with a fixed argument list, no shell and an empty
  environment, so the sandbox grants no exec, device or driver access;
  the edge bounds the GPUs a report carries and clamps each figure.
- A connector may send `Mellomting-Host` when it attaches: its machine, a
  hash of `/etc/machine-id` and the kernel's boot ID (neither leaves the
  machine; cloned machines can share the first), or of its instance seed
  where there is no machine ID, the same for each of its servers. The edge keeps it in InstanceHeader's format or not at all,
  and top groups servers by key and host, so a key claiming another's
  host joins only its own attachments. It is shown, never routed on.
- A connector may send `Mellomting-Concurrency` when it attaches: the
  requests its server takes at once, from `attach.max_concurrency` or the
  server's own report. The edge gives that attachment the lower of the
  value and `connectors.max_concurrency`, so a connector can only shrink its own
  admission, never another's or past the edge's limit. A missing or
  malformed value, as from an older connector, leaves the edge's.

## 104.7 Threats

A connector's operator is not the proxy's operator. What a connector key
allows, and what bounds it:

- **Confidentiality.** A connector sees every request routed to it, prompts
  included. Grant a namespace only to a connector you would trust with those
  prompts. A stolen connector key exposes the prompts sent to that key's
  models, but not to other keys' models while those keys' connectors are
  attached (§104.4 ownership). Keys may share a namespace, which makes the
  namespace the trust boundary: when a name's last attachment detaches,
  any key in the namespace (and, for unprefixed names, any `*` key) can
  register it next, and clients granted `NAMESPACE/*` follow it.
- **Integrity.** A connector chooses the responses for its models. A stolen
  key can answer for that key's models until it is revoked or expires.
  Keys should be per deployment and short-lived (`--expires`); this is
  advice, not enforced.
- **Usage and quotas.** A connector reports its own token usage and chooses
  its response bytes. The proxy counts a connector's request against the
  client key's quota as no more tokens than the bytes it carried (a token
  is at least one byte) and no more than `connectors.max_quota_tokens`, so
  a lying connector cannot exhaust a client key's quota with one padded
  answer. The JSONL records the claim next to the count.
- **Headers.** Only `application/json` and `text/event-stream` content
  types pass; anything else becomes `application/octet-stream`.
  `Retry-After` must be a number of seconds and is capped at 60.
- **Memory.** The proxy buffers at most 256 KiB per stream from a connector;
  beyond that HTTP/2 flow control pushes back on the connector for that stream
  alone, so clients that stop reading cannot grow the proxy or stall other
  streams on the connection.
- **Capacity.** Attach runs after the pre-auth, global and auth checks.
  `max_attachments` and `max_attachments_per_key` bound live attachments;
  draining ones are bounded too, at twice each cap. Beyond them the attach
  is refused with 503 before the upgrade. An
  attachment's streams are bounded by its `max_concurrency` and by the
  usual header, idle and request timeouts. A connector's streams count
  against `server.max_inflight_requests` like any backend's.
- **Model lists.** Size-bounded, strictly parsed, capped by `max_models`
  (a longer list refuses the attach), with no shadowing of configured
  models.
- **Transport.** The connector refuses a plain `http://` edge that is not a
  loopback address unless `attach.insecure_edge` is set, so the key is
  not sent in clear by accident. `localhost` counts as a name, not a
  loopback address (§8.2). A TLS terminator or reverse proxy in front of the
  ingress must pass the HTTP/1.1 `Upgrade` through; the connector forces
  HTTP/1.1 over TLS so the upgrade is possible.
