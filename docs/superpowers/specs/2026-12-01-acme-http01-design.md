# Native ACME (HTTP-01), a root response, and robots.txt

Status: design, for approval. Date: 2026-12-01.
Supersedes the shelved PLAN §68; amends PLAN §11.3, §43, §57, §58, §67, §88.

## Intent

Mellomting should face the internet directly: obtain and renew its own TLS
certificates from an ACME CA, so no nginx or Caddy is needed in front. Let's
Encrypt is the default, but any CA that speaks RFC 8555 with HTTP-01 works,
including ones that require external account binding (ZeroSSL) and private
CAs (step-ca). On such a host Mellomting owns ports 80 and 443.

A public listener attracts scrapers, so two small unauthenticated responses
come with it: a configurable answer for `/`, and a fixed `robots.txt` that
disallows everything. Neither may add attack surface.

The guiding rule is simple, stable and unsurprising: few settings, fixed
behaviour, and nothing that can flood a CA however things go wrong.

## Goals

- ACME HTTP-01 against a configurable directory URL; Let's Encrypt
  production by default, so `domains` is the only required setting.
- One certificate per hostname, chosen by SNI; one broken hostname never
  blocks another.
- Certificates obtained and renewed while running and swapped in without a
  restart, including early renewal when the CA asks for it (ARI).
- A port-80 listener that answers challenges, serves `robots.txt`, and
  redirects browsers to HTTPS.
- `/`: an operator-chosen redirect or plain-text message.
- `/robots.txt`: always served, fixed content.

## Non-goals

- DNS-01 and TLS-ALPN-01; wildcard certificates; IP-address certificates.
- ACME profiles, and a configurable challenge port (HTTP-01 is port 80).
- Several Mellomting instances sharing certificates.
- On-demand issuance at handshake time; OCSP stapling.
- Automatic fallback to a second CA, or a silent switch to a staging CA.
- Serving any file: `/` is a redirect or text, never a page from disk.

## Anti-goals

- A static file server. Nothing derived from a request reaches the
  filesystem.
- A redirect whose target an attacker controls.
- Changing anything when ACME is not configured: sandbox, systemd unit,
  capabilities and listeners behave exactly as today.
- Logging a private key, account key, EAB MAC key, token or key
  authorization.
- A burst of requests or orders to the CA, from any cause.

## Constraints

- PLAN §4 invariants hold. ACME is opt-in, its wider sandbox is documented,
  and an external Caddy/nginx remains the strongest profile (PLAN §68).
- Listeners are bound before the sandbox; the sandbox then forbids binds.
- MPTCP disabled on every listener and dialer Mellomting owns (PLAN §61).
- Strict config decoding: unknown keys are refused.
- Dependency (PLAN §88): `github.com/mholt/acmez/v3`, pinned to a reviewed
  release (v3.1.7 at time of writing), importing only its `acme` package,
  which uses the standard library alone. The module's other requirements
  (Pebble, x/crypto, x/net) serve its tests and top-level package and are
  not compiled into Mellomting.

## Approaches

1. **`github.com/mholt/acmez/v3/acme`** — chosen. Caddy's ACME client:
   standard library only, ARI (`GetRenewalInfo`) and `replaces` built in,
   bounded retries (at most 10 attempts for signed requests, 3 for plain
   HTTP, 250 ms apart, 5xx retried only for requests without a body), and
   an injected `http.Client`. It runs at Caddy's scale. Cost: a
   third-party module with essentially one maintainer.
2. `golang.org/x/crypto/acme` — first choice, rejected after review: it
   retries 429, 5xx and redirects internally without limit until the
   context ends (golang/go#40376), polls in a tight loop on a stale
   `Retry-After` (golang/go#80902), and has neither ARI nor `replaces`
   (golang/go#60958, open since 2023). Without ARI there is no early
   renewal on revocation now that OCSP is gone; without `replaces` a
   renewal is not exempt from Let's Encrypt's rate limits.
3. A hand-written RFC 8555 client — rejected: about 1,000 lines of
   security-sensitive protocol code to own.

certmagic is ruled out by its dependency tree (zap, miekg/dns, libdns, and
more).

## Configuration

```yaml
server:
  listen:
    network: tcp
    address: ":443"
  tls:
    acme:
      domains: [llm.example.net, api.example.net]  # required, at most 10
      email: ops@example.net                        # optional
      directory_url: https://acme-v02.api.letsencrypt.org/directory  # default
      storage_dir: /var/lib/mellomting/acme         # default, see below
      eab:                                          # optional, both together
        key_id: kid-123
        mac_key_file: /etc/mellomting/acme-eab.key
      ca_root_file: /etc/mellomting/ca.pem          # optional: CA's own TLS roots
  root:                                             # optional; one field
    redirect: https://example.net/
    # text: "Mellomting inference endpoint."
```

The minimal configuration is `domains` alone; Let's Encrypt production,
no account email, and the default storage directory then apply.

Validation (config check fails closed):

- `acme` requires `listen.network: tcp` and a listen port other than 80;
  it is refused together with `cert_file`/`key_file`.
- `domains`: 1 to 10 lower-case DNS names, no IP literals, no `*`, no
  trailing dot, no duplicates.
- `directory_url`: `https`, no userinfo, query or fragment. A URL containing
  `staging` logs a warning at startup that certificates will not be trusted.
- `eab.mac_key_file` follows the secret-file rules (PLAN §26/§28) and holds
  the base64url MAC key; `key_id` and `mac_key_file` come together.
- `storage_dir`: absolute. Default: `/var/lib/mellomting/acme` when the
  configuration was found at the system path, else
  `$XDG_STATE_HOME/mellomting/acme` (the per-user state directory serve
  already computes). `config check` warns when a system install's
  `storage_dir` lies outside `/var/lib/mellomting`, which the unit's
  `ProtectSystem=strict` leaves read-only.
- `root`: exactly one of `redirect` (absolute `https` URL, no userinfo) or
  `text` (at most 64 KiB).
- `root` and `robots.txt` are independent of ACME and apply on any ingress.

## Startup

1. Load config, keys and pepper as today.
2. Read `ca_root_file` and the EAB MAC key into memory.
3. Create `storage_dir/<issuer>/<domain>/` for every configured domain
   (mode 0700) and read what is stored: the account, and each domain's
   certificate and attempt record. A certificate is loaded only if its sole
   name is that domain. If `directory_url` changed, still-valid
   certificates under the previous issuer's directory are loaded too, and
   served until the new issuer's arrive.
4. Bind the ingress (`:443`) and the HTTP listener on `:80` (all
   addresses, IPv4 and IPv6), both with MPTCP off. A permission error names
   the systemd drop-in, or `net.ipv4.ip_unprivileged_port_start` for a
   per-user install.
5. With `tls.acme` configured, on Linux: clear the permitted, effective and
   inheritable capability sets on all threads (`syscall.AllThreadsSyscall`
   with `capset`), then `PR_CAP_AMBIENT_CLEAR_ALL`. `AllThreadsSyscall`
   needs a build without cgo; on a cgo build serve refuses ACME with a
   clear error, and `config check` reports it. Without `tls.acme` this step
   does not run.
6. Apply the sandbox, with the HTTP listener in `Policy.Listeners`.
7. Start the HTTP listener, then the ingress, then the ACME manager.

Issuance never blocks startup. Until a domain has a certificate, handshakes
for it fail; its state (none, valid until, next renewal, last error) is on
the admin socket for `mellomting top` and in the logs.

## Ports 80 and 443

- The unit keeps `CapabilityBoundingSet=` empty. A shipped drop-in,
  `deploy/mellomting-acme.conf` (installed as
  `mellomting.service.d/acme.conf`), adds `CAP_NET_BIND_SERVICE` to the
  bounding and ambient sets. `install --systemd` writes it when the
  configuration has `tls.acme`; the docs say to add it when enabling ACME
  later.
- The capability serves the two binds and is then dropped (Startup 5), so
  the confined process holds none whatever the Landlock mode or ABI.
  Landlock alone would not do: `best-effort` mode and ABIs below 4 have no
  network rules, and Landlock never covers UDP.
- macOS lets unprivileged processes bind low ports. The Seatbelt profile
  (`deny default`, no `network-bind`) refuses binds after startup.

## The port-80 listener

A dedicated `http.Server`, not the ingress mux, so no API route is
reachable over plain HTTP. Short fixed timeouts, no request body accepted,
and its own connection cap so idle connections cannot starve the ingress
of file descriptors, with a per-source cap (IPv4 address or IPv6 /64) so
one host cannot hold every slot against the validators. The values are
the `http01*` constants in `cmd/mellomting/serve_acme.go`.

- Requests whose target is not origin-form (absolute-form, CONNECT,
  `OPTIONS *`) or contains `#`: 400.
- `GET /.well-known/acme-challenge/<token>`: answered only when the token
  is pending in this process and the Host header (port stripped, compared
  case-insensitively) is a configured domain. The body is the key
  authorization, `text/plain`. Anything else under the prefix: 404.
- `GET`/`HEAD /robots.txt`: the fixed robots body.
- Any path under `/v1/`, any method: 403 with a fixed plain-text body
  saying to use HTTPS. A client sending its key over plain HTTP is told,
  not silently redirected into working.
- Other `GET`/`HEAD`: 308 to `https://<host><path>[?<query>]`, built from
  `r.URL.EscapedPath()` (which starts with `/`) and `RawQuery`, never from
  `RequestURI`. `<host>` is the Host header only when it names a configured
  domain, else the first configured domain; the ingress port is added when
  it is not 443.
- Other methods: 405.

## Ingress additions

Two exact unauthenticated paths, `GET`/`HEAD` only, before authentication
like `/healthz`, not counted against any key, revealing nothing about
backends or keys (PLAN §69's rule extends to them):

- `/robots.txt`: `User-agent: *` / `Disallow: /`, `text/plain`, built in.
- `/`, when `server.root` is set: `redirect` answers 302 to the configured
  URL; `text` answers `text/plain; charset=utf-8`. Both send
  `X-Content-Type-Options: nosniff` and `Cache-Control: no-store`. Unset,
  `/` stays 404.

## Certificates

- One certificate per domain, each with its own key, renewal time and
  attempt record.
- `tls.Config.GetCertificate` looks the SNI name up (lower-cased, exact) in
  an atomically swapped map. No SNI, or an unknown name, gets the first
  configured domain that has a certificate. TLS 1.2 minimum (PLAN §97).
  Handshake failures from scanners are logged at most once a minute.
- Certificate and account keys are ECDSA P-256; a new key per certificate.
  Each CSR has one DNS SAN, no CN.
- A new certificate is checked before use: it parses, its key matches, and
  its only name is its domain. One whose validity starts in the future is
  stored and swapped in at its start time, never discarded; Mellomting logs
  a clock-skew error when the CA's `Date` header and the local clock
  disagree by more than a minute.
- An expired certificate keeps being served while renewal retries.

## Renewal

- **When.** Each domain has one stored renewal time, recomputed only when
  its inputs change:
  - With ARI: a random time in the CA's suggested window, stored with the
    window in `certificate.json`; a new time is drawn only when the window
    changes. A window already past means now.
  - Without ARI: when one third of the lifetime remains, or one half for
    certificates valid under 10 days.
  - Never later than when one tenth of the lifetime remains, whatever ARI
    says.
- **Checking.** A 10-minute tick compares wall-clock time with each stored
  renewal time, so suspends and clock corrections are caught. ARI is
  re-fetched every 6 hours with up to 30 minutes of jitter, or at the
  response's `Retry-After` clamped to between 1 and 24 hours.
- **Ordering.** A renewal order carries `replaces` with the old
  certificate's ARI identifier. On `alreadyReplaced`, or a CA refusing the
  replacement because another account issued the old certificate, the
  order is retried once without it.
- **Interrupted orders.** The certificate key and order URL are stored
  before finalizing. The next attempt first checks that order: if it is
  valid and not expired, its certificate is downloaded instead of placing a
  new order. Finalize gets 60 seconds, and the download is retried within
  the attempt.
- After each success the next renewal time is logged and published on the
  admin socket.

## Not flooding the CA

Whatever goes wrong (DNS pointing elsewhere, port 80 blocked, a full disk,
a restart loop, a misbehaving CA or library), Mellomting stays far inside
Let's Encrypt's limits.

- **A request-rate limit below the library.** The `http.Client` given to
  acmez has a transport that allows at most one request per second to the
  CA (burst 5) across all domains and goroutines. No retry or polling loop,
  in acmez or in Mellomting, can exceed it. acmez's own polling waits 250 ms
  by default and not at all on a `Retry-After` in the past; the client sets
  `PollInterval` to 2 s and `PollTimeout` to 2 min, and each attempt has a
  5-minute deadline.
- **One order at a time.** A single goroutine owns all issuance. Domains
  due together are taken in configuration order.
- **Attempts persist.** Before placing an order, its time is written to
  the domain's `attempts.json` (count of consecutive failures, earliest
  next attempt, recent order times). If that write fails, no order is
  placed. A domain directory created in this run means never attempted; an
  existing directory whose record is missing or unreadable means it failed
  just now. A restart therefore never resets the backoff.
- **Schedule.** After a failure: 10 minutes, 1 hour, 6 hours, then once a
  day, as Let's Encrypt's integration guide asks. That is two attempts in
  the first hour at most.
- **Ceilings, regardless of schedule.** Per domain, at most 3 orders in
  any rolling hour and 10 in any rolling day; across all domains, at most
  10 orders in any rolling hour (the sum of the domains' records). Reaching
  one logs an error and waits.
- **The CA's word wins.** A `rateLimited` problem, a 429 or 503, or a
  `Retry-After` on an order pushes the next attempt to at least that time.
- **Errors that need the operator** (`unauthorized`, `rejectedIdentifier`,
  `caa`, `badCSR`, `externalAccountRequired`, a deactivated account) go
  straight to the daily retry. The log line keeps the CA's URL intact, such
  as Let's Encrypt's unpause link.
- **Account.** The account key is written to disk before registering, so a
  failing disk cannot register an account per attempt. Registration counts
  as an attempt. `accountDoesNotExist` (a reset private CA) re-registers
  once; a deactivated account waits for the operator.
- **No duplicates.** An order is placed only when a domain has no usable
  certificate or its renewal time has come. A certificate is written to
  disk before it is swapped in; if the write fails it is served from
  memory and not re-ordered before its renewal time (a restart during a
  disk failure can still cost one duplicate, which the docs mention).
- **Retrying sooner after a fix.** `mellomting acme retry [domain]` asks
  the daemon over the admin socket to clear a domain's backoff schedule.
  The ceilings and any CA `Retry-After` still apply, so it cannot flood.

## The ACME client's connections

- acmez gets Mellomting's `http.Client`: the system root pool loaded before
  the sandbox, or `ca_root_file`; MPTCP off; redirects refused.
- Its transport pins every request (account, order, authorization,
  challenge, certificate and ARI URLs alike) to the directory URL's scheme,
  host and port. A URL on another host fails with a clear error and no
  connection. No address class is refused, since the operator named the
  host and a private CA on a private address must work.
- Every response body is bounded (1 MiB).
- `security.backend_network` governs backends only.

## Storage

```text
<storage_dir>/
  <issuer>/                  # directory URL host, "-", hash of host, port and path
    account.key              # PEM
    account.json             # account URL
    <domain>/
      certificate.pem        # chain
      certificate.key        # PEM
      certificate.json       # not-after, ARI window, chosen renewal time
      order.json             # in-flight order URL, while one exists
      attempts.json          # failures, next attempt, recent order times
```

- Directories 0700, files 0600. A file is written to a new temporary name
  (`O_CREAT|O_EXCL`), fsynced, and renamed into place, then the directory
  is fsynced: a lost rename would bring back an older, valid
  `attempts.json` that omits the order just placed.
- A domain is a directory name only after validation, so it holds no `/`
  or `..`.
- Removing a domain stops serving and renewing it; its directory stays.
- One Mellomting per storage directory.

## Sandbox (amends PLAN §58, §60)

With `tls.acme` configured the policy gains:

- Landlock on `storage_dir`: `ReadFile`, `WriteFile`, `MakeReg`,
  `RemoveFile`. No `MakeDir` (directories exist from startup), no `Refer`
  (renames stay within one directory, and Refer is unavailable on ABI 1),
  no `Truncate` (temporary files are created fresh).
- Seatbelt on the `storage_dir` subpath, as written and as resolved:
  `file-read*`, `file-write-create`, `file-write-data`,
  `file-write-unlink`.
- TCP connect to the directory URL's port. Landlock and Seatbelt filter by
  port, not address, so this permits any destination on that port; the
  client's host pinning is the control, and the docs say so.
- Name resolution, since the CA is named by host.
- The HTTP listener in `Policy.Listeners`, so Seatbelt accepts on it.

## Logging (amends PLAN §43)

- Info: certificate obtained or renewed (domain, issuer host, not-after,
  next renewal), account registered.
- Warn: a failed attempt, with the ACME problem `type` and `detail`, the
  detail capped at 512 bytes but never cutting a URL. This is a second
  carve-out beside §43's backend diagnostic: CA problem documents carry no
  client data. An error response that is not a problem document is logged
  as its status only, never its body.
- Error: a failure after the renewal time has passed; a ceiling reached;
  an operator-class error; clock skew; expiry.
- Never: keys, MAC keys, tokens, key authorizations.

## Documentation

- PLAN §68 rewritten as implemented; §67 notes the ACME sibling; §11.3
  lists `/`, `/robots.txt` and the port-80 handler; §43, §57, §58 updated;
  §88 gains acmez with its reason.
- CONFIGURATION.md: the `acme` and `root` blocks.
- OPERATIONS.md:
  - DNS: A and AAAA must both point at this host. Validators prefer IPv6
    and fall back to IPv4 only on timeout, so a stale AAAA fails every
    time.
  - Port 80 must be reachable from everywhere: validation comes from
    several vantage points, so no IP allow-listing or geo-blocking.
  - Test with Let's Encrypt staging first.
  - The systemd drop-in; per-user installs and low ports.
  - Let's Encrypt no longer sends expiry emails: monitor expiry externally.
  - `mellomting acme retry` after fixing a problem.
  - The wider sandbox, and that external Caddy/nginx remains the strongest
    profile.
- HARDENING.md, THREAT_MODEL.md: the new unauthenticated paths, the port-80
  listener, and the ACME sandbox widening.

## Testing

- Config validation: every rule above.
- Port-80 handler: Host match, unknown token 404, wrong method, `/v1/`
  refusal, non-origin-form targets, and a fuzz test asserting that the
  redirect host is always a configured domain.
- Root and robots responses and headers.
- Renewal-time computation with and without ARI, for 6-day and 90-day
  certificates; ARI window persistence; the one-tenth ceiling.
- Fake-clock tests of the schedule, ceilings, `Retry-After` handling,
  operator-class errors, and the attempts file (new directory, unreadable
  file, failed write).
- The client transport: request-rate limit holds under a library retry
  loop; off-host URLs and redirects are refused without a connection;
  body bound.
- Landlock acceptance (ABI 1, 3, 8): the real write-fsync-rename path in
  `storage_dir` works; writes elsewhere and any bind fail.
- Seatbelt: the same, plus accepts on port 80.
- Capabilities: after startup with ACME, `/proc/self/status` shows empty
  permitted, effective, inheritable and ambient sets on every thread;
  without ACME, startup is unchanged.
- Integration against Pebble in CI: obtain and serve; two consecutive
  renewals of minutes-long certificates without a restart or dropped
  connections; ARI-driven renewal with `replaces`; several domains with one
  made to fail; CA outage and recovery; a restart loop staying within the
  ceilings; an order interrupted after finalize resumed without a second
  order.
- Fuzz (PLAN §80 gains these): challenge path and Host parsing, redirect
  construction, the stored JSON files.

## Calls made without asking

- The capability is dropped after binding, only when ACME is configured.
- ACME requests are pinned to the directory URL's host; no address class
  is refused.
- Certificate state goes to the admin socket and logs, not `/readyz`.
- `install --systemd` writes the capability drop-in only with `tls.acme`.
- `/` redirects with 302; root responses send `Cache-Control: no-store`.
- Unknown SNI gets the first domain that has a certificate.
- `mellomting acme retry` goes over the admin socket, which until now only
  published state.
- Plain-HTTP `/v1/` requests get 403, not a redirect.

## Left to the builder

- Package layout (expected: `internal/acme` for the manager, storage and
  port-80 handler; root and robots in `internal/httpapi`).
- Exact log field names, following existing conventions.
- Whether the Pebble tests run in the main CI job or their own.
