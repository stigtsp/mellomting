# Hardening

## Authentication and keys

- API keys have 256-bit random secrets. Clients send them in
  `Authorization: Bearer` or `X-Api-Key`, never query parameters.
- The users file stores HMAC-SHA-256 hashes. The pepper is stored separately.
  Key comparisons use constant-time checks.
- Manage keys with `mellomting key`. Valid users-file changes apply
  automatically within about a second, without interrupting active requests.
- Protect secret files with mode `0600`, or `0640` and the service group.
  The systemd installer creates its auth files as `root:mellomting`, mode
  `0640`.

## Requests and configuration

- Only the supported inference endpoints are forwarded. Backend admin paths,
  including `/metrics`, are inaccessible through the proxy.
- `/robots.txt`, and `/` when `server.root` is set, answer without
  authentication and before rate limiting, like the health endpoints. Their
  answers are constants from configuration; nothing from the request reaches
  them, so `/` cannot become an open redirect.
- Client credentials and proxy identity headers are stripped before forwarding.
  Backend credentials come from configured files.
- Requests, responses, headers, SSE events, connections, concurrency, queues,
  and retries have size or count limits. Requests are never retried after
  response bytes reach the client.
- Unknown request fields pass through. Routing and policy fields are checked
  before forwarding.
- Configuration files are size-limited and strictly validated. Unknown fields,
  duplicate keys, YAML aliases and anchors, and unsupported versions are rejected.
- Backend URLs cannot contain credentials, paths other than `/`, queries, or
  fragments. Resolved addresses are checked against `security.backend_network`
  on every new connection.
- Non-loopback plaintext TCP requires
  `allow_plaintext_non_loopback: true` and produces a startup warning.

## TLS

Static TLS requires `server.tls.cert_file` and `server.tls.key_file` on a TCP
listener. TLS 1.2 is the minimum. Restart after replacing either file.

Certificates and keys are loaded before sandbox activation. They must be
regular files no larger than 1 MiB; the final path component cannot be a
symlink. Private keys must have restricted permissions.

Mellomting generates separate ECDSA P-384 keys for the ACME account and
each certificate. On upgrade, a P-256 certificate becomes due immediately.
The daemon keeps serving it until the replacement is valid. Order limits
and backoff still apply. Static certificates are unchanged.

The first ACME attempt with a P-256 account uses the CA's `keyChange`
endpoint. A CA without rollover support blocks issuance for that account.
Keep the entire issuer directory together, including `account.next.key`
during rollover. After the CA accepts the change, the old account key
cannot authorize requests. Older P-256-only binaries cannot load the new
account key.

`server.tls.acme` obtains and renews certificates over HTTP-01 instead. It
changes the listener, process privileges, and outbound network policy:

- **Port 80** is a separate server with no API route: it answers pending
  challenges only for a configured Host, serves `robots.txt`, returns
  403 for `/v1/` requests,
  and redirects other `GET`/`HEAD` to HTTPS on a configured domain, never
  one taken from the request. It has short timeouts, no request body and
  its own connection cap, total and per source address. The ingress caps
  connections per source too (an eighth of `max_connections`, at least 16;
  trusted proxies exempt), counting in-flight requests and streams, and at
  either cap displaces the longest-idle keep-alive connection (at a
  source's cap, that source's own) before refusing.
- **Capabilities:** the unit grants `CAP_NET_BIND_SERVICE` and nothing
  else. serve binds its listeners (ports 80 and 443 for ACME), then clears
  every capability set on every thread, so the confined process holds none.
  On Linux this needs a build without cgo: a cgo build that starts with a
  capability refuses to run.
- **The CA client** connects only to the directory URL's host and port,
  refuses redirects, bounds every response and paces itself to a fixed low
  request rate (PLAN §68.6), so no failure can flood the CA.
- **Storage:** certificate and account keys are written mode `0600` under
  `storage_dir`.

A trusted reverse proxy terminating TLS in front of a Unix socket or
loopback listener remains the stronger profile: it keeps the sandbox
narrower (below) and port 80 out of the proxy.

## Sandbox

Linux uses Landlock and [seccomp](docs/SECCOMP.md). macOS uses Seatbelt.
Each layer defaults to `best-effort` and warns independently on failure.
Use `required` to refuse startup without confinement, or `disabled` to skip it.

Check what the configured mode would do:

```sh
mellomting sandbox check
```

The sandbox is applied after startup files are loaded and before requests
are accepted. It restricts the daemon to the resources it still needs:

- Read the directory containing the users file, allowing reloads after atomic
  file replacement. Put that file in a separate directory to narrow access.
- Write the accounting log when enabled.
- Connect to the TCP ports of configured backends and the connector's edge.
- Resolve names when a backend or edge URL uses a hostname. On Linux this
  grants read access to the directories holding
  `/etc/resolv.conf`, `/etc/hosts` and `/etc/nsswitch.conf`, including where
  their symlinks lead, because those files are replaced by rename. That is
  usually all of `/etc`, the configuration directory included. On macOS
  it grants the mDNSResponder socket. Use IP literals to keep this out of the
  policy. DNS over TCP is not granted, so a lookup whose UDP reply is
  truncated fails.
- Accept requests on listeners opened at startup.
- With `tls.acme` only: read, write, create and remove regular files in
  `storage_dir` (no directories; it can be listed, which opening a
  directory to fsync it needs); connect to the CA's port, which the TCP rule
  allows to any host, so the CA client's host check is the control; and
  resolve names as above, when the directory URL names a host, as Let's
  Encrypt's does.

No execution rights are granted. From ABI 6 (Linux 6.12) Landlock also
restricts signals and abstract Unix sockets to processes outside its domain;
the `sandbox enforced` line reports `ipc_scoped`.

The Linux release binary applies a syscall allowlist after Landlock.
Set `security.seccomp.mode: required` to require it independently.
A connectors-only edge without ACME or other dial targets cannot create
new sockets under this filter, even on older kernels.

From Landlock ABI 10, `udp_restricted` is true. Without runtime DNS the daemon
gets no UDP grants. DNS permits an ephemeral local UDP port and sends
to UDP port 53. TCP and UDP rules apply to **any address** on the allowed
ports. Earlier ABIs have no Landlock UDP checks. To require UDP confinement,
set `security.landlock.mode: required` and `security.landlock.minimum_abi: 10`.

Landlock requires ABI 4 (Linux 6.7) by default. Mellomting selects the
highest reviewed ABI the kernel and library can enforce. If the kernel
cannot confirm the signal scoping fix, the library limits ABI 6 and
later to ABI 5. Enforcement covers all runtime threads,
including threads created later. Multipath TCP is disabled on the proxy's
listeners and dialers.

Seatbelt may be unavailable when the process is already inside another
sandbox. In `required` mode, this prevents startup.

The sandbox limits the impact of a compromised proxy. It cannot protect
resources the proxy is allowed to access. See [Threat model](THREAT_MODEL.md).

## Attached connectors

Connectors (PLAN §104) let servers the proxy cannot reach attach themselves.
They are off by default (`connectors.enabled`).

- **Proxy dials nothing:** a connector dials in over the ingress listener, so
  the proxy opens no connection for it. A connectors-only proxy's sandbox
  grants no TCP connect at all.
- **Connector keys:** a connector key can only attach. It registers models under
  its own namespace, cannot take over configured models or another key's
  names while that key's connectors are attached, and is refused everywhere
  else. Keys that share a namespace share its trust: once a name is free,
  any of them can register it.
- **Untrusted output:** connectors are treated as untrusted backends. Their
  usage claims are bounded by the bytes transferred, their content types
  are allow-listed, `Retry-After` is capped, and the proxy buffers at most
  256 KiB per stream from them.
- **Limits:** attachments per key and in total, models per attachment, and
  each attachment's concurrency and queue are all bounded.
- **Revocation:** revoking, disabling, expiring, rotating or re-scoping a
  connector key detaches its connectors.
- **Confidentiality:** a connector sees the prompts routed to it, so grant a
  namespace only to a connector you would trust with them.

## Logs and operator access

Operational logs are structured JSON. Prompts, responses, API keys, backend
credentials, and raw backend errors are not logged. Client errors use the
OpenAI JSON error format without stack traces, paths, or backend hostnames.

Two narrow exceptions exist for backends, both carrying only a backend's
own `error.type`, `error.code` and `error.message`, each bounded and
stripped of control characters. At `logging.level: debug` a rejected request also logs that
triple; because such a message can quote the request that caused it, it must
not be enabled where logs are exported under a policy that assumes prompts
never appear in them. By default the same message is also appended to the
client-facing error — only for statuses that describe the request (400, 413,
422, 429), with the status, type and code still from Mellomting. It goes to
the client that sent the request, and the default log records only that a
relay happened and its size. Set `relay_upstream_errors: false` on a server
whose messages should not reach clients, such as a third-party gateway, whose
rate-limit text can name the account behind the injected credential.

With ACME, a failed attempt logs the CA's problem type and detail at warn,
or at error when it needs the operator or the renewal is overdue. Without a
problem document the detail is the client's error text, which can quote the
CA's response. It is capped in length, with challenge tokens and key
authorizations removed. A CA's answer carries no client data. Private keys, the EAB MAC key,
tokens and key authorizations are never logged.

The admin socket, on by default at `/run/mellomting/admin.sock`, exposes
active request metadata, including client addresses and token usage. Its mode
is `0600`; only the service account and root can read it. While it is open,
the daemon also polls each server's load report (`GET /metrics`, or Ollama's
`/api/ps`) with that server's credential; `metrics: false` on a server stops
that, for example for a third-party gateway. Set
`server.admin_socket: disabled` to turn both off. With ACME the socket also
accepts `POST /acme/retry` (`mellomting acme retry`), which only clears a
domain's backoff; the order ceilings and the CA's `Retry-After` still apply.

## Deployment and builds

Use the supplied systemd unit to run the proxy as an unprivileged service.
Keep inference servers under separate unprivileged users and disable their
admin and development endpoints.

The unit sets no `IPAddressDeny`/`IPAddressAllow` filter: it cannot see
`security.backend_network`, and its denial is a silent packet drop that makes a
blocked backend look like an upstream outage. Egress is enforced at dial time
instead. To add an address filter anyway, use `systemctl edit mellomting`
rather than editing the packaged unit.

Release builds use `CGO_ENABLED=0` and `-trimpath`, with version and commit
metadata embedded. Primary targets are `linux/amd64` and `linux/arm64`.

Run `make check` for formatting, build, vet, tests, race checks, staticcheck,
and govulncheck when installed. See [Operations](docs/OPERATIONS.md) for setup
and [the design](docs/PLAN.md) for the full security requirements.
