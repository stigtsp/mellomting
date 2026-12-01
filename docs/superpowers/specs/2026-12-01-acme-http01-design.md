# Native ACME (HTTP-01), a root response, and robots.txt

Status: design, for approval. Date: 2026-12-01.
Supersedes the shelved PLAN §68; amends PLAN §11.3, §57, §58, §67, §88.

## Intent

Mellomting should face the internet directly: obtain and renew its own TLS
certificate from an ACME CA, so no nginx or Caddy is needed in front. It
must not be tied to Let's Encrypt: any CA that speaks RFC 8555 with HTTP-01
works, including ones that require external account binding (ZeroSSL) and
private CAs (step-ca). On such a host Mellomting owns ports 80 and 443.

A public listener also attracts scrapers, so two small unauthenticated
responses come with it: a configurable answer for `/`, and a fixed
`robots.txt` that disallows everything. Neither may add attack surface.

## Goals

- ACME HTTP-01 against a configurable directory URL; Let's Encrypt
  production by default.
- Certificates obtained and renewed while running, swapped in without a
  restart; the confined process does all of it.
- A port-80 listener that answers challenges, serves `robots.txt`, and
  redirects everything else to HTTPS.
- `/`: an operator-chosen redirect, plain-text message, or HTML file.
- `/robots.txt`: always served, fixed content.

## Non-goals

- DNS-01 and TLS-ALPN-01; wildcard certificates (they need DNS-01).
- IP-address certificates. Domains are DNS names only.
- Shared certificate state across several Mellomting instances.
- On-demand issuance at handshake time.
- OCSP stapling.
- Automatic fallback to a second CA, and Caddy's silent switch to a staging
  CA on retry: the operator names exactly one CA.
- Serving any file other than the one configured HTML file.

## Anti-goals

- A static file server. Nothing derived from a request path, query or
  header ever reaches the filesystem.
- A redirect whose target an attacker controls (open redirect).
- Weakening the default deployment. With ACME not configured, the sandbox,
  the systemd unit, and every listener behave exactly as today.
- Logging a private key, account key, EAB MAC key, or a key authorization.

## Constraints

- PLAN §4 invariants hold. ACME is opt-in and its wider sandbox is
  documented, as PLAN §68 required; external Caddy/nginx remains the
  strongest profile.
- Both listeners are bound before the sandbox is applied (PLAN §57); the
  sandbox then forbids any further bind (Landlock ABI ≥ 4 does so by
  construction; Seatbelt must too).
- Dependencies (PLAN §88): `golang.org/x/crypto` is added for
  `golang.org/x/crypto/acme` only, at v0.58.0 or later: that release added
  ACME profiles (`WithOrderIssuanceProfile`), which v0.57.0 and earlier
  lack. Its justification goes in §88. It raises `golang.org/x/sys` to the
  version x/crypto requires.
- MPTCP disabled on every listener and dialer Mellomting owns (PLAN §61),
  including the ACME client's dialer.
- Strict config decoding stays: unknown keys are refused.

## Approaches

1. **`golang.org/x/crypto/acme`** — chosen. Go team maintained, in Go's
   vulnerability database, closest to the standard library. Supports
   RFC 8555, EAB, and (from v0.58.0) ACME profiles. Lacks ARI (RFC 9773):
   its `Directory` has no `renewalInfo` field, so Mellomting fetches the
   directory document itself for that one URL and adds a small
   unauthenticated `GET` of the renewal-info resource for timing.
   Renewal orders cannot carry `replaces`, which only affects CA-side
   rate-limit accounting.
2. `github.com/mholt/acmez/v3/acme` — stdlib-only, ARI and `replaces`
   built in, proven through Caddy. Rejected: a single-maintainer third-party
   module is harder to justify under AGENTS.md than `golang.org/x`.
3. Hand-written RFC 8555 client on the standard library — no dependency,
   all code in-repo. Rejected: ~1,000 lines of security-sensitive JWS and
   protocol code to own, and CA quirks to chase.

certmagic itself (PLAN §68's original choice) is ruled out by its
dependency tree (zap, miekg/dns, libdns, blake3, and more).

## Design

### Configuration

ACME is a sibling of the static file fields in `server.tls`; the two are
mutually exclusive.

```yaml
server:
  listen:
    network: tcp
    address: ":443"
  tls:
    acme:
      domains: [llm.example.net]            # required, DNS names, no wildcards
      email: ops@example.net                # optional
      directory_url: https://acme-v02.api.letsencrypt.org/directory  # default
      http_address: ":80"                   # default ":80"
      storage_dir: /var/lib/mellomting/acme # default: state dir + /acme
      eab:                                  # optional, both fields together
        key_id: kid-123
        mac_key_file: /etc/mellomting/acme-eab.key
      ca_root_file: /etc/mellomting/ca.pem  # optional: roots for the CA's own TLS
      profile: shortlived                   # optional ACME profile name
  root:                                     # optional; exactly one field
    redirect: https://example.net/
    # text: "Mellomting inference endpoint. Nothing to see here."
    # html_file: /etc/mellomting/index.html
```

Only `domains` is required. With nothing else set, Mellomting uses Let's
Encrypt production, no account email, `:80` for challenges, and the default
storage directory:

```yaml
server:
  listen: {network: tcp, address: ":443"}
  tls:
    acme:
      domains: [llm.example.net]
```

Validation (config check fails closed):

- `acme` requires `listen.network: tcp`; it is refused with `cert_file` or
  `key_file`, on a Unix socket, and with an empty `domains`.
- Each domain is a lower-case DNS name, not an IP literal, no `*`, no
  trailing dot, at most 100 names (Let's Encrypt's SAN limit).
- `directory_url` must be `https`, carry no userinfo, query or fragment.
- `eab.mac_key_file` follows the secret-file rules (PLAN §26/§28); the file
  holds the base64url MAC key. `key_id` without `mac_key_file`, or the
  reverse, is invalid.
- `http_address` must not equal `listen.address`.
- `storage_dir` must be absolute. Its default follows the install mode:
  the systemd state directory (`/var/lib/mellomting/acme`) for a system
  install, `$XDG_STATE_HOME/mellomting/acme` for a per-user one.
- `root` takes exactly one of `redirect`, `text`, `html_file`.
  `redirect` is an absolute `https` or `http` URL without userinfo.
  `text` is at most 64 KiB. `html_file` is absolute and at most 1 MiB.

`server.root` and `robots.txt` are independent of ACME: they apply on any
ingress, TLS or not.

### Startup sequence (amends PLAN §57)

1. Load config, keys, pepper as today.
2. Read `ca_root_file`, the EAB MAC key and `html_file` into memory.
3. Read any stored account key and certificate from `storage_dir`
   (created 0700 if missing, before the sandbox). A stored certificate
   whose names equal the configured domain list exactly is loaded into the
   certificate cache; any other is ignored.
4. Bind the ingress (`:443`) and the HTTP listener (`http_address`), both
   with MPTCP off.
5. On Linux, drop every capability from the effective, permitted and
   ambient sets on all threads (`syscall.AllThreadsSyscall` with `capset`,
   which release builds support since they are `CGO_ENABLED=0`). Failure
   to drop is fatal when the process holds any capability.
6. Apply the sandbox (policy below).
7. Start the HTTP listener, then the ingress.
8. The ACME manager starts. With no valid certificate it obtains one at
   once; with one, it schedules renewal.

Until a certificate is loaded, TLS handshakes on the ingress fail, so
`/readyz` there cannot be reached; certificate state (none, valid until,
next renewal, last error class) is published on the admin socket for
`mellomting top` and in the logs. Port 80 gains nothing for it. Issuance
never blocks startup, so a CA outage cannot keep the HTTP listener (and so
the next challenge) from coming up.

### Ports 80 and 443 (privilege)

- The systemd unit keeps `CapabilityBoundingSet=` empty by default. A
  shipped drop-in, `deploy/mellomting-acme.conf` (installed as
  `mellomting.service.d/acme.conf`), sets
  `CapabilityBoundingSet=CAP_NET_BIND_SERVICE` and
  `AmbientCapabilities=CAP_NET_BIND_SERVICE`. `install --systemd` writes the
  drop-in only when the configuration has `tls.acme` (my call; documented
  either way).
- The capability is used for the two binds and then dropped (startup step
  5), so the confined process holds none, whatever the Landlock mode or
  ABI. Relying on Landlock alone was rejected: in `best-effort` mode or
  below ABI 4 there are no network rules, and Landlock never covers UDP,
  which `CAP_NET_BIND_SERVICE` also reaches.
- macOS lets unprivileged processes bind low ports, so no capability is
  involved there; the Seatbelt profile (`deny default`, no `network-bind`
  grant) refuses binds after startup, and a test confirms it.
- Socket activation was considered: zero capabilities from the start, but
  more moving parts (unit/config agreement, FD passing, a separate launchd
  path) for what dropping the capability already gives.

### HTTP listener (port 80)

A dedicated `http.Server` with the existing header/body/idle bounds and its
own small handler — not the ingress mux, so no API route is reachable on
plain HTTP:

- `GET /.well-known/acme-challenge/<token>`: answered only when the token is
  pending in this process **and** the Host header (port stripped, compared
  case-insensitively) is a configured domain. Body is the key
  authorization, `Content-Type: text/plain`, connection closed. Anything
  else under the prefix is 404. No "blind" echo of unknown tokens.
- `GET`/`HEAD /robots.txt`: the fixed robots body.
- Everything else: 308 to `https://<host><request-URI>`, where `<host>` is
  the Host header only if it names a configured domain, else the first
  configured domain. The ingress port is appended when it is not 443.
  The request's Host never becomes a redirect target it does not already
  name, so there is no open redirect.

### Ingress additions

The ingress allow-list gains two exact unauthenticated paths, `GET`/`HEAD`
only (other methods 405, as for other fixed routes):

- `/robots.txt`: `User-agent: *` / `Disallow: /`, `text/plain`, built into
  the binary.
- `/`: when `server.root` is set:
  - `redirect`: 302 to the configured URL (302 so a changed target is not
    cached by clients forever).
  - `text`: `text/plain; charset=utf-8`.
  - `html_file`: the bytes read at startup, `text/html; charset=utf-8`,
    with `Content-Security-Policy: default-src 'none'; style-src
    'unsafe-inline'; img-src data:; base-uri 'none'; form-action 'none';
    frame-ancestors 'none'`.
  - All three set `X-Content-Type-Options: nosniff` and
    `Cache-Control: no-store` (`public, max-age=300` would also do; my
    call is `no-store`, matching health endpoints).
  - Unset: `/` stays 404, as today.

These paths sit before authentication like `/healthz` and are not counted
against any key. They reveal nothing about backends or keys (PLAN §69's
rule extends to them).

### Certificates and renewal

- Certificate selection is a `tls.Config.GetCertificate` reading an
  atomically swapped in-memory certificate. The listener stays
  `tls.NewListener`, TLS 1.2 minimum (PLAN §97).
- SNI that matches no configured domain still gets the certificate (the
  handshake then fails client-side), rather than an alternative path.
- Keys: certificate and account keys are ECDSA P-256, newly generated per
  certificate. The CSR lists every configured domain as a DNS SAN, no CN.
- Account: one per issuer, created on first use, with `email` if set,
  terms of service agreed, EAB when configured. Account URL and key are
  stored; the account key is reused, certificate keys are not.
- Renewal timing:
  - If the CA's directory advertises `renewalInfo`, fetch it for the
    current certificate and renew at a random time inside the suggested
    window, honouring `Retry-After` for the next check.
  - Otherwise renew when one third of the certificate's lifetime remains.
  - Regardless of ARI, renew when less than 1/20 of the lifetime remains.
  - A ticker checks every 10 minutes; checks are cheap and local.
- Failure: retries back off 1m, 2m, 5m, 10m, 30m, 1h, then every 6h,
  forever. A rate-limit response (`rateLimited` problem) waits at least its
  `Retry-After`. Every failure logs a warning with the ACME problem type
  and the CA host, never a body beyond the problem's `type` and `detail`
  (length-capped, as the PLAN §43 backend diagnostic is).
- An expired certificate keeps being served while renewal retries; the
  log escalates to error when less than 1/20 of the lifetime remains and
  on expiry.
- Staging directories (any URL containing `staging`) log a warning at
  startup that certificates will not be trusted.

### Storage

```text
<storage_dir>/
  <issuer>/                       # directory URL host + path, "/" as "-"
    account.key                   # PEM, 0600
    account.json                  # account URL, 0600
    certificate.pem               # chain, 0600
    certificate.key               # PEM, 0600
    certificate.json              # domains, not-after, ARI state, 0600
```

- Directories 0700. Files are written to a temporary name in the same
  directory, fsynced, and renamed into place. One Mellomting per storage
  directory; no lock files (a second instance is a misconfiguration the
  docs name).
- Changing `domains` makes the stored certificate stale: it is not served
  and a new one is obtained.
- Changing `directory_url` uses a new `<issuer>` directory; nothing is
  migrated.

### Sandbox (amends PLAN §58, §60)

With `tls.acme` configured the policy gains:

- Read, write, create and remove files in `storage_dir` (Landlock:
  `ReadFile`, `WriteFile`, `MakeReg`, `RemoveFile`, `Refer` beneath it).
  This widens the "no file creation" rule for this one directory.
- TCP connect to the directory URL's port (443 unless stated). Landlock
  filters by port, not address, so this permits any HTTPS destination; the
  docs say so.
- Name resolution (`Resolve`), since the CA is named by host.
- No root-store read: the CA's TLS uses the system pool `serve` already
  loads before the sandbox, or `ca_root_file` in its place.
- The ACME client dials through its own dialer (MPTCP off).
  `security.backend_network` governs backends only and does not apply to
  the CA. Since the sandbox filters only by port, the client is the
  control on where it connects: every request, including the account,
  order, authorization, challenge, certificate and renewal-info URLs the
  CA returns, must have the directory URL's scheme, host and port, and
  redirects are refused. A CA that hands out a URL on another host fails
  with a clear error rather than being followed. No address class is
  refused: the operator named the host, and a private CA such as step-ca
  on a private address must work.

Seatbelt mirrors the same grants.

### Logging

- Info: certificate obtained/renewed (domains, issuer host, not-after,
  next renewal time), account created.
- Warn/error: as under Failure.
- Never: keys, MAC keys, key authorizations, tokens.

### Documentation

- PLAN §68 rewritten as implemented; §67 notes the ACME sibling; §11.3
  lists `/`, `/robots.txt`, and the port-80 handler; §57/§58 updated;
  §88 gains `golang.org/x/crypto` with its reason.
- CONFIGURATION.md: the `acme` and `root` blocks.
- OPERATIONS.md: DNS must point at the host (A and AAAA), port 80 must be
  reachable, use a staging directory while testing (rate limits), the
  systemd drop-in, the wider sandbox and why external Caddy/nginx remains
  the strongest profile.
- HARDENING.md / THREAT_MODEL.md: the new unauthenticated paths and the
  ACME sandbox widening.

### Testing

- Unit tests: config validation (every rule above, refusal of each bad
  combination); challenge handler (Host match, unknown token 404, wrong
  method, prefix variants); redirect target (attacker Host never echoed);
  root responses and headers; robots body; renewal-time computation with
  and without ARI; backoff schedule; storage atomic writes and permissions.
- Integration test against Pebble (Let's Encrypt's test CA), run in CI:
  obtain, serve, renew with a short-lived cert, survive a CA outage.
- Fuzz: challenge path/Host parsing, redirect target construction, the ARI
  response parser (PLAN §80 list gains these).
- Landlock acceptance: after apply, a bind on any port fails; a write
  outside `storage_dir` fails.
- Capabilities: after startup the process's effective, permitted and
  ambient sets are empty (read from `/proc/self/status`), on every thread.
- Off-host URLs: a test CA that returns an order URL on another host, or
  answers with a redirect, is refused without a connection to that host.

## Calls made without asking

Settled by the designer, open to correction:

- The capability is dropped after binding rather than trusted to Landlock.
- Every ACME request is pinned to the directory URL's host; no address
  class is refused.
- Certificate state goes to the admin socket and logs, not `/readyz` or
  port 80.
- `install --systemd` writes the capability drop-in only when `tls.acme`
  is configured.
- `/` redirects with 302; root responses send `Cache-Control: no-store`.
- A stored certificate is reused only when its names equal the configured
  list exactly.

## Left to the builder

- Package layout (expected: `internal/acme` for the manager and storage,
  the port-80 handler beside it; root/robots in `internal/httpapi`).
- Exact log field names, following existing conventions.
- Whether the Pebble test runs in the main CI job or its own.
