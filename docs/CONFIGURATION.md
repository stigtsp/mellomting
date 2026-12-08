# Configuration

On Linux or macOS, `mellomting init --backend http://127.0.0.1:8000` writes
three files: `config.yaml`, `users.yaml` (key hashes), and `auth.pepper`
(the secret used to hash keys). The inference server can be offline.
Setup refuses to overwrite existing files. Use `--dry-run` to print the
configuration before creating them.

For a per-user installation the default directory is
`$XDG_CONFIG_HOME/mellomting` (usually `~/.config/mellomting`). On Linux,
root uses `/etc/mellomting`. Use `--config-dir DIR` for another location.
See [configuration lookup](OPERATIONS.md#without-root) if both installations exist.

After editing `config.yaml`, run `mellomting config check` and restart the
proxy. The loader rejects unknown fields, duplicate keys, YAML anchors, and
multiple YAML documents. Use `mellomting config show-effective` to inspect
the resolved settings.

Existing configurations may use `servers` for `backends`. Run
`mellomting config upgrade --dry-run` to preview the change or
`mellomting config upgrade` to update the file.

## Backends and models

Give each backend a URL. Mellomting reads its models at startup and about
once a minute. By default, a model such as `qwen3` appears under its bare
name. Backends advertising the same public name share its traffic.
To keep a backend's models separate, give it a namespace:

```yaml
backends:
  local:
    url: http://127.0.0.1:8000
  gpu:
    url: http://127.0.0.1:8001
    namespace: lab
```

Clients can request `qwen3` from the first backend and `lab/qwen3` from the
second. A named namespace also supports upstream IDs containing `/`, such
as `org/model`. To limit a backend to selected models, name it in explicit
`models` entries. Those entries control everything exposed from that backend
and take precedence over discovered names.

An authenticated `GET /v1/models` returns the current list filtered by the
client key. Once the last poll is 15 seconds old, a listing can trigger a
shared background refresh.

Backend names are local labels. Model names are the names clients use.
`init` takes `--backend` several times (`--backend a=http://127.0.0.1:8000
--backend b=http://127.0.0.1:8001`). A model served by both, under a
different public name and with an output cap:

```yaml
backends:
  a:
    url: http://127.0.0.1:8000
  b:
    url: http://127.0.0.1:8001
models:
  chat:
    upstream_model: my-model
    backends: [a, b]
    policy:
      max_output_tokens: 32768
```

- `strategy`: `least-inflight` (the default with several backends) or
  `round-robin`. `least-inflight` sends a request to the backend with the
  fewest in flight, and of those tied to the one it chose longest ago, so
  a client that sends one request at a time alternates between idle
  backends. Backends carry no weight, so the weighted strategies are
  refused.
- `upstream_model`: the name sent to the backends; defaults to the public
  name.
- `type`: `generation` (the default), `embedding`, or `decision` (see
  [Decision models](#decision-models)).
- `policy.max_output_tokens` rejects higher client limits and supplies a
  limit when absent. It never raises a client-supplied limit.
- `policy.context_length` is the context window `/v1/models` advertises,
  in place of what the backends report (see
  [Operations](OPERATIONS.md#model-metadata)). It does not limit requests,
  and `max_output_tokens` may not exceed it.

Each backend admits a bounded number of requests at once and queues the rest.
Set the cap to what the engine runs concurrently — for vLLM, its
`--max-num-seqs`:

```yaml
backends:
  a:
    url: http://127.0.0.1:8000
    max_concurrency: 8   # requests forwarded at once, 1-1024
    queue_size: 32       # requests waiting for a slot, 0-4096; 0 never waits
    queue_timeout: 120s  # longest wait for a slot, at most 30m
```

The limits belong to the backend, not the model: every model on it shares
them. A key's own `concurrent_requests` defaults to the same 8, so a single
key is refused with `429` at its own limit rather than queued; raise it
with `key create --concurrent-requests` where one key should queue behind
itself.

Other backend keys:

- `api_key_file`: a protected file holding the backend's credential. Client
  credentials are stripped before forwarding; backend credentials come from
  configuration only.
- `request_timeout`: replaces the backend's request bound (at most 30m); its
  header bound never exceeds it. The daemon logs each backend's bounds in a
  `backend admission` line at startup.
- `relay_upstream_errors: false`: when a backend rejects a request with 400,
  413, 422 or 429, Mellomting appends the backend's own message, bounded and
  stripped of control characters, to its sanitized error; the status and
  error code do not change. Turn it off for a backend you do not trust with
  your clients, such as a third-party gateway: its rate-limit message can
  name the account behind the credential Mellomting sends it.
- `metrics: false`: stops the daemon reading the backend's load report (for
  `mellomting top`, while the admin socket is open) and, for explicitly mapped models, its model list (for
  [model metadata](OPERATIONS.md#model-metadata)).

### Decision models

A decision model (`POST /v1/systemone`) is declared by hand with
`type: decision`, because the backend has no `/v1/models` for discovery to
read:

```yaml
backends:
  clef:
    url: http://127.0.0.1:8011
models:
  clef-flash:
    type: decision
    backends: [clef]
```

`policy.max_output_tokens` is refused on a decision model. A backend whose
models are all `type: decision` gets a 30s request and header timeout and a
30s queue wait in place of the generation defaults, and its load report is
not read unless it sets `metrics: true`. A call past the bound gets a 504
`upstream_timeout` and is not retried. For a backend that takes seconds per
call, or computes one call at a time, raise `request_timeout` and set
`max_concurrency` to what the backend runs at once, so the rest wait in
Mellomting's queue, which does not count against the bound.
`queue_timeout` may not exceed the request bound.

## Listener and TLS

`server.listen` is one line: a value starting with `/` is a Unix socket,
anything else a TCP `host:port`. Quote IPv6 (`"[::1]:8080"`). `init` writes
`127.0.0.1:8080` unless `--listen` names another address or socket path.

A non-loopback TCP address given to `--listen` enables plaintext access on
that address; configure TLS before exposing it to an untrusted network.

To enable TLS on a TCP listener with your own certificate:

```yaml
server:
  tls:
    cert_file: /etc/mellomting/tls/cert.pem
    key_file: /etc/mellomting/tls/key.pem
```

The minimum is TLS 1.2. Restart after replacing a certificate.

To have Mellomting obtain and renew certificates itself over ACME HTTP-01,
from Let's Encrypt unless another CA is named:

```yaml
server:
  listen: ":443"
  hosts: [llm.example.net]
  tls:
    acme: true
```

ACME requires `server.hosts`: 1 to 10 lower-case DNS names, each getting
its own certificate; no IP addresses or wildcards. It names certificates only:
requests for other names are served. With a static certificate, startup
refuses one that does not cover every name listed.

For ACME, point DNS at the host and allow inbound TCP on port 80 for
HTTP-01 challenges. On Linux, use a build without cgo (including release
builds) and grant the service permission to bind privileged ports. See
[TLS and service capabilities](../HARDENING.md#tls).
`acme` cannot be combined with `cert_file`/`key_file`, and `acme: false` is
refused: omit the key.

`acme: true` takes every default. To set any of them, give a mapping:

| `tls.acme` key | Meaning |
|----------------|---------|
| `email` | optional contact address |
| `directory_url` | the CA's `https` directory; defaults to Let's Encrypt production |
| `storage_dir` | absolute; defaults to `/var/lib/mellomting/acme`, or `acme` under `~/.local/state/mellomting` for a per-user configuration. It may not be, or be above, the directory of the key files, configuration, accounting log or executable |
| `eab.key_id`, `eab.mac_key_file` | for a CA that requires account binding; the file holds the base64url MAC key, with the pepper's permission rules |
| `ca_root_file` | for a private CA: a PEM bundle that replaces the system roots when verifying the CA |

### Other server settings

| `server` key | Meaning |
|--------------|---------|
| `listen: {network: unix, address: PATH, mode: "0600"}` | a Unix socket with a mode other than `0660` |
| `root.redirect` | answer `GET /` with a 302 to this absolute https URL, without an API key |
| `root.text` | answer `GET /` with this plain text, at most 64 KiB; exclusive with `redirect` |
| `admin_socket` | absolute path of the socket `mellomting top` reads, mode `0600`, or `disabled`; see [Operations](OPERATIONS.md#watching-the-daemon) |
| `models_compat: vllm` | for opencode v2's vLLM provider; see [Operations](OPERATIONS.md#model-metadata) |

Any ingress answers `GET /robots.txt` with a fixed body that disallows all
crawling. Without `server.root`, `/` is 401 without a valid key and 404
with one.

`admin_socket` defaults to `/run/mellomting/admin.sock`, which exists only
under the systemd unit; elsewhere an unset socket is given up with a
warning. A path you set must bind or startup stops, and a second daemon on
the same host needs a path of its own.

## Accounting and limits

To record backend-reported token usage:

```yaml
accounting:
  enabled: true
  path: /var/log/mellomting/usage.jsonl
```

The directory must exist and be writable by the service user; the systemd
installer prepares it. Missing backend usage is recorded as unknown, not an
exact count. See [Operations](OPERATIONS.md#health-logs-and-usage) for
reports and rotation.

Global rate limits and retries:

```yaml
limits:
  global_requests_per_second: 100
  global_burst: 200
retry:
  max_attempts: 3
```

The global limit counts authenticated requests only; unauthenticated ones
are charged to their source (an IPv4 address or an IPv6 /64) under
`preauth_requests_per_second` and `preauth_burst`.

Retries are disabled by default. Only eligible failures are retried, and no
request is retried after response bytes reach the client. A request that
has taken a queue slot on a busy backend waits there rather than moving to
an idle replica.

Per-key limits are set when creating a key:

```sh
mellomting key create ci --models my-model \
  --requests-per-second 10 --burst 20 --concurrent-requests 4
```

A queued request keeps its global and per-key in-flight slots until it is
admitted or its client hangs up, so size `server.max_inflight_requests`
against how long one stalled server can hold them.

A `least-inflight` model keeps each conversation on one server, by the
session ID its client sends, so the server's prefix cache is reused
([Session affinity](SESSION_AFFINITY.md)). To route by load alone:

```yaml
routing:
  session_affinity: false
```

## Connectors

A connector attaches an inference server the proxy cannot reach, for example a
GPU instance without inbound access, by dialing out to the proxy. The models
it advertises are registered under its key's namespace; no configuration
change or restart is needed per model. `connectors.enabled: true` is enough; the
other keys, shown with their defaults, bound what connectors may take:

```yaml
connectors:
  enabled: true
  max_attachments: 16          # concurrently attached connectors, all keys
  max_attachments_per_key: 8   # one connector key's share
  max_concurrency: 8           # requests forwarded at once per connector; a connector may ask for fewer
  queue_size: 32               # requests waiting for a slot, per connector
  queue_timeout: 120s          # longest wait for a slot
  stream_idle_timeout: 10m     # longest gap between a stream's events, at most 30m
  max_models: 16               # models one connector may register; more refuses the attach
  max_quota_tokens: 262144     # most one request to an attached model counts against a client's quota
```

With connectors enabled, `backends` and `models` may be omitted, and the proxy
serves attached models only. Configured models take precedence over
attached ones with the same name. See [Operations](OPERATIONS.md#connectors) for
keys and setting up a connector host, and PLAN §104 for the design.

Connectors were called agents before: `agents:` here and `agent:` on a key
in the users file still load.

## Attach

`attach` makes the daemon the other end: a connector that dials an edge with
a connector key and serves the edge's requests from local inference servers.
`mellomting init --edge` writes it:

```yaml
attach:
  edge: https://edge.example.org
  key_file: /etc/mellomting/connector.key
  backends: ["http://127.0.0.1:8000"]
  # backend_key_file: /etc/mellomting/backend.key   # bearer token for the servers
  # ca_file: /etc/mellomting/edge-ca.pem            # CAs for the edge (default: system roots)
  # insecure_edge: true                             # allow plain http off loopback
  # metrics: false                                  # refuse the edge's reads of the servers' load
  # gpus: false                                     # keep the host's GPU figures out of them
  # max_concurrency: 1                              # requests each server takes at once (default: ask it)
```

`max_concurrency` tells the edge how many requests each server takes at
once, so the edge queues the rest instead of crowding a small GPU. The
edge admits no more than that or its own `connectors.max_concurrency`. Unset,
the connector asks each server when it attaches: SGLang reports
`max_running_requests` and llama.cpp its slots (`--parallel`). vLLM and
Ollama report nothing usable (`--max-num-seqs` and `OLLAMA_NUM_PARALLEL`
are not exposed), so their servers get the edge's setting unless this is
set. With `metrics: false` the server is not asked.

`gpus` (on unless `metrics: false`) sends the host's GPU figures with the
servers' load reports: busy, memory, temperature, power, clocks, why
clocks are held down, ECC errors and the driver's version, read from
`nvidia-smi` when it is on `PATH`. The connector starts it once, before the
sandbox, and reads its loop output; a host without it logs nothing above
debug, and a broken one (a driver upgraded without a reboot reports
"Driver/library version mismatch") is one warning at startup. A child
that exits is not started again until the connector restarts. The shipped
systemd unit leaves `/dev` visible (`PrivateDevices=no`) for it.

Run as anyone but root, `init --edge` writes these files under
`~/.config/mellomting` instead; see [Operations](OPERATIONS.md#without-root).

A daemon that attaches serves no clients, so a configuration with `attach`
may set only `logging`, `shutdown`, and the sandbox modes under `security`.
`shutdown.grace_period` is the longest a restart waits for in-flight
streams.

Every model a server lists in `/v1/models` is served on every endpoint,
`/v1/systemone` included. A decision server without `/v1/models` cannot
attach; configure it on the edge as `type: decision`.

## Security

Backend connections default to loopback addresses. Remote servers need an
explicit network policy (`security.backend_network`); `init` derives a
restricted policy for supplied remote IP addresses.

Keep credentials in protected files. The users file and pepper are
`users.yaml` and `auth.pepper` beside `config.yaml`; set `auth.users_file`
and `auth.pepper_file` (absolute paths) to keep them elsewhere. The sandbox
grants read access to the users file's whole directory, so give it a
directory of its own: `/` is refused, and shared ones such as `/etc` warn.

The sandbox (Landlock on Linux, Seatbelt on macOS) defaults to
`best-effort`: apply when available and warn otherwise. `required` refuses
startup without it; `disabled` skips it. `init --sandbox MODE` writes the
mode, and `mellomting sandbox check` reports capability and the configured
policy. A backend URL with a hostname instead of an IP literal adds name
resolution to the sandbox policy. See [Operations](OPERATIONS.md#sandbox)
and [Hardening](../HARDENING.md).
