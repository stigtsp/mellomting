# Configuration

Start with `mellomting init --server http://127.0.0.1:8000 --config-dir .`.
It discovers models once; changes at the inference server do not automatically
change the proxy's public models. Edit the generated file to update them.
Use `--dry-run` to print the configuration without creating files. Creating
files with `init` requires Linux or macOS. Without `--config-dir`, `init` run as
root writes `/etc/mellomting`, and run as anyone else writes
`~/.config/mellomting`; other commands find either without `--config-dir`
([Operations](OPERATIONS.md#without-root)).

Examples here assume an installed binary. For a local build, use
`bin/mellomting`. YAML examples are additions or edits to the generated file.
Run `mellomting config check --config-dir .` after editing, then restart
the proxy to apply configuration changes. Unknown fields, duplicate keys,
YAML anchors, and multiple YAML documents are rejected.

## Servers and models

Server names are local labels. Model names are the names clients use.
To discover several servers during setup, repeat `--server`:

```sh
mellomting init --config-dir . \
  --server a=http://127.0.0.1:8000 \
  --server b=http://127.0.0.1:8001
```

For a model served by both servers:

```yaml
servers:
  a:
    url: http://127.0.0.1:8000
  b:
    url: http://127.0.0.1:8001
models:
  my-model:
    servers: [a, b]
```

With several servers, the default strategy is `least-inflight`; `strategy`
also takes `round-robin`. Servers carry no weight, so the weighted
strategies are refused.
To expose a different public name, set `upstream_model`:

```yaml
models:
  chat:
    upstream_model: my-model
    servers: [a, b]
    policy:
      max_output_tokens: 32768
```

The output cap rejects higher client limits and supplies a limit when absent.
It never raises a client-supplied limit. For embedding models, set
`type: embedding`; discovery defaults to `type: generation`.

`policy.context_length` is the context window `/v1/models` advertises for
the model. Without it the edge advertises what the model's servers report,
the smallest window across them, re-read every minute (see
[Operations](OPERATIONS.md#model-metadata)). Set it when a server reports
none or more than clients should send. It does not limit requests, and
`max_output_tokens` may not exceed it.

A decision model is declared the same way, `type: decision`, because the
server has no `/v1/models` for discovery to read. Adding a decision server
is this, and nothing else:

```yaml
servers:
  clef:
    url: http://127.0.0.1:8011

models:
  clef-flash:
    type: decision
    servers: [clef]
```

`policy.max_output_tokens` is refused on a decision model: it has no
generative output to cap. A server takes the decision timeouts when every
model routed to it is `type: decision`; a server shared with generation
models keeps the generation timeouts. An explicit `queue_timeout` above the
server's own request bound is refused, naming the server.

The 30s bound suits a server that answers in milliseconds. A server that
takes seconds per call needs more, and so does one that computes one call
at a time: the bound starts when Mellomting forwards the call, so a call
waiting behind others on the server spends that wait against it, while a
call waiting in Mellomting's own queue does not. A call past the bound gets
a 504 `upstream_timeout` and is not retried; the server may go on computing
it. Raise the bound with `request_timeout` (at most 30m), and set
`max_concurrency` to what the server runs at once, so the rest wait in
Mellomting's queue instead:

```yaml
servers:
  karpo:
    url: http://127.0.0.1:18440
    max_concurrency: 1     # the server computes one call at a time
    request_timeout: 2m    # one call's compute, with room to spare
    queue_timeout: 2m      # the wait for the slot, at most request_timeout
```

| Setting | Decision server | Generation server |
|---------|-----------------|-------------------|
| Request timeout (`request_timeout`) | 30s | 30m |
| Header timeout | the request timeout | 300s, or the request timeout if lower |
| Queue wait default | 30s | 120s |
| Load report read by `top` | no | yes |

If a server requires authentication, add `api_key_file` to its entry, pointing
to a protected file containing its credential. Client credentials are stripped
before forwarding; server credentials come from configuration only.

A server that rejects a request answers with its own error message, such as
"maximum context length exceeded". Mellomting appends that message, bounded and
stripped of control characters, to its own sanitized one, so the client can
see what to fix. Only the message grows; the status and error code do not
change, and only the statuses that describe the client's request (400, 413,
422, 429) are relayed — a server error's text is the operator's business.

Turn it off for a server you do not trust with your clients, such as a
third-party gateway: its rate-limit message can name the account behind the
credential Mellomting sends it.

```yaml
servers:
  gateway:
    url: http://10.0.0.5:8000
    relay_upstream_errors: false
```

See [Operations](OPERATIONS.md) for how relays are logged.

While the admin socket is open, the daemon reads each server's own load
report for `mellomting top`. A server that serves only decision models is
not read, since decision servers publish no report; `metrics: true` reads it
anyway. The daemon also reads each server's model list every minute for
[model metadata](OPERATIONS.md#model-metadata). To stop both for a server:

```yaml
servers:
  a:
    url: http://127.0.0.1:8000
    metrics: false
```

Each server admits a bounded number of requests at once and queues the rest.
Set the cap to what the engine runs concurrently — for vLLM, its
`--max-num-seqs`:

```yaml
servers:
  a:
    url: http://127.0.0.1:8000
    max_concurrency: 8   # requests forwarded at once, 1-1024
    queue_size: 32       # requests waiting for a slot, 0-4096; 0 never waits
    queue_timeout: 120s  # longest wait for a slot, at most 30m
```

The limits belong to the server, not the model: every model listed under one
server shares them, so two models on one vLLM instance forward at most
`max_concurrency` requests to it between them. With `queue_size: 0` a busy
server refuses at once, and a model with another replica falls back to it.

## Listener and TLS

Local `init` defaults to `127.0.0.1:8080`. Use `--listen` during initialization
to select another IP address and port, or an absolute Unix socket path.
Choosing a non-loopback TCP address explicitly enables plaintext access on
that address; configure TLS before exposing it to an untrusted network.

`server.listen` is one line: a value starting with `/` is a Unix socket,
anything else a TCP `host:port`. Quote IPv6 (`"[::1]:8080"`), which YAML
would otherwise read as a list. For a socket mode other than `0660`, use
the mapping:

```yaml
server:
  listen: {network: unix, address: /run/mellomting/mellomting.sock, mode: "0600"}
```

To enable TLS on a TCP listener:

```yaml
server:
  tls:
    cert_file: /etc/mellomting/tls/cert.pem
    key_file: /etc/mellomting/tls/key.pem
```

Both files are required. TLS requires version 1.2 or newer. Restart after
replacing a certificate. TLS cannot be configured on a Unix listener.
With `server.hosts` set, startup refuses a certificate that does not cover
every name listed.

To have Mellomting obtain and renew certificates itself over ACME HTTP-01
instead, from Let's Encrypt unless another CA is named:

```yaml
server:
  listen: ":443"
  hosts: [llm.example.net]
  tls:
    acme: true
```

`acme: true` takes every default. To set any of them, give a mapping instead:

```yaml
server:
  tls:
    acme:
      email: ops@example.net                # optional; a plain address
      directory_url: https://acme-staging-v02.api.letsencrypt.org/directory
      storage_dir: /var/lib/mellomting/acme
      # eab:                                # only for a CA that requires account binding
      #   key_id: kid-123
      #   mac_key_file: /etc/mellomting/acme-eab.key
      # ca_root_file: /etc/mellomting/ca.pem  # only for a private CA
```

- `server.hosts` (required): 1 to 10 lower-case DNS names, each getting its
  own certificate. No IP addresses, wildcards, trailing dots or
  duplicates. It names certificates only; requests for other names are
  served. A listener without TLS refuses it.
- `directory_url`: an `https` URL without userinfo, query or fragment.
  Defaults to Let's Encrypt production. A URL containing `staging` logs a
  warning at startup, since clients will not trust its certificates.
- `storage_dir`: absolute. Defaults to `/var/lib/mellomting/acme` for the
  system configuration, else `acme` under the per-user state directory
  (`~/.local/state/mellomting`). `config check` warns when a system install
  names a directory outside `/var/lib/mellomting`, which the unit leaves
  read-only. It may not be `/`, nor the directory of the users file, the
  pepper, the EAB MAC key, the CA roots, the accounting log, the
  configuration file or the `mellomting` executable, nor any directory
  above them. Once it exists the check follows symlinks and compares
  directories by identity, so a link or another spelling does not get
  past it, and nothing under it may be a symlink.
- `eab`: `key_id` and `mac_key_file` together. The file holds the
  base64url MAC key and follows the same permission rules as the pepper.
- `ca_root_file`: a PEM bundle that replaces the system roots when
  verifying the CA's own TLS certificate.

Omit `acme` to disable it; `acme: false` is refused.
`acme` cannot be combined with `cert_file`/`key_file`, needs a TCP listener,
and the listener cannot use port 80, which Mellomting takes for challenges.
On Linux it needs a build without cgo; release builds are, but `go build`
on a host with a C compiler is not unless `CGO_ENABLED=0` is set, and
`config check` reports it. See [Operations](OPERATIONS.md#acme-certificates)
before enabling it.

Any ingress answers `GET /robots.txt` with a fixed body that disallows all
crawling. Without `server.root`, `/` is like any path outside the
allow-list: 401 without a valid key, 404 with one. `server.root` sets
exactly one of:

```yaml
server:
  root:
    redirect: https://example.net/     # absolute https URL, no userinfo; answered with 302
    # text: "Mellomting inference endpoint."   # plain text, at most 64 KiB
```

Neither depends on TLS or ACME, and neither needs an API key.

`mellomting top` reads the admin socket, `/run/mellomting/admin.sock` unless
configured otherwise:

```yaml
server:
  admin_socket: /home/me/.local/state/mellomting/admin.sock   # or: disabled
```

Use an absolute path different from the client listener. The socket has mode
`0600`. `/run/mellomting` exists only under the systemd unit, and only its
service account can write there. Left unset, the socket is given up with a
warning where that directory is missing or not writable; a path you set,
`/run/mellomting/admin.sock` included, must bind or startup stops. A socket
another daemon is listening on always stops startup, so a second daemon on
the same host needs a path of its own. See [Operations](OPERATIONS.md).

For opencode v2's vLLM provider, which reads only vLLM's model cards (the
opencode plugin in `contrib/` does not need it):

```yaml
server:
  models_compat: vllm
```

See [Operations](OPERATIONS.md#model-metadata) for what it changes.

## Accounting and limits

To record backend-reported token usage:

```yaml
accounting:
  enabled: true
  path: /var/log/mellomting/usage.jsonl
```

The directory must exist and be writable by the service user. The systemd
installer prepares this directory. See [Operations](OPERATIONS.md) for reports
and rotation. Missing backend usage is recorded as unknown, not an exact count.

Optional global rate limits and retries:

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
request is retried after response bytes reach the client. Fallback to another
replica happens when a backend refuses admission, so it waits out the queue
first: with several replicas and retries enabled, a request that has taken a
queue slot on a busy backend waits there rather than moving to an idle one.

Per-key limits are set when creating a key:

```sh
mellomting key create ci --config-dir . --models my-model \
  --requests-per-second 10 --burst 20 --concurrent-requests 4
```

## Agents

An agent attaches an inference server the proxy cannot reach, for example a
GPU instance without inbound access, by dialing out to the proxy. The models
it advertises are registered automatically under its key's namespace; no
configuration change or restart is needed per model. Enable it with:

```yaml
agents:
  enabled: true
  max_attachments: 16          # concurrently attached agents, all keys
  max_attachments_per_key: 8   # one agent key's share
  max_concurrency: 8           # requests forwarded at once per agent
  queue_size: 32               # requests waiting for a slot, per agent
  queue_timeout: 120s          # longest wait for a slot
  stream_idle_timeout: 10m     # longest gap between a stream's events, at most 30m
  max_models: 16               # models one agent may register; more refuses the attach
  max_quota_tokens: 262144   # most one request to an attached model counts against a client's quota
```

The values shown are the defaults; `config show-effective` prints what
applies. Keep `max_attachments_per_key` times the number of agent keys at or
under `max_attachments`, or a few keys can hold every slot.

With agents enabled, `servers` and `models` may be omitted, and the proxy
serves attached models only. Configured models always take precedence over
attached ones with the same name. See [Operations](OPERATIONS.md#agents) for
keys and setting up an agent host, and PLAN §104 for the design.

## Attach

`attach` makes the daemon the other end: an agent that dials an edge with
an agent key and serves the edge's requests from local inference servers.
`mellomting init --edge` writes it:

```yaml
attach:
  edge: https://edge.example.org
  key_file: /etc/mellomting/agent.key
  servers: ["http://127.0.0.1:8000"]
  # backend_key_file: /etc/mellomting/backend.key   # bearer token for the servers
  # ca_file: /etc/mellomting/edge-ca.pem            # CAs for the edge (default: system roots)
  # insecure_edge: true                             # allow plain http off loopback
  # metrics: false                                  # refuse the edge's reads of the servers' load
```

Every model a server lists in `/v1/models` is served on every endpoint,
`/v1/systemone` included, and the server refuses the calls it does not
serve; its rejection message reaches the client. An Ollama server with
decision models attaches like this with no further configuration. A
decision server without `/v1/models` cannot attach; configure it on the
edge as `type: decision` (SYSTEMONE_PLAN §D13).

A daemon that attaches serves no clients, so a configuration with `attach`
may set only `logging`, `shutdown`, and the sandbox modes under `security`;
any other section is refused. `shutdown.grace_period` is the longest a
restart waits for in-flight streams.

Run as anyone but root, `init --edge` writes these files under
`$XDG_CONFIG_HOME/mellomting` (default `~/.config/mellomting`) instead of
`/etc/mellomting`; see [Operations](OPERATIONS.md#without-root).

## Security and defaults

Backend connections default to loopback addresses. Remote servers need an
explicit network policy; `init` derives a restricted policy for supplied
remote IP addresses. Keep credentials in protected files. The users file and
pepper are `users.yaml` and `auth.pepper` beside `config.yaml`; set
`auth.users_file` and `auth.pepper_file` (absolute paths) to keep them
elsewhere.

The sandbox uses Landlock on Linux and Seatbelt on macOS. It defaults to
`best-effort`: apply when available and warn otherwise. `required` refuses
startup without it; `disabled` skips it. Run
`mellomting sandbox check --config-dir .` to inspect capability and
configured policy. A backend URL with a hostname instead of an IP literal
adds name resolution to the sandbox policy; the `sandbox enforced` log line
lists it. See [Hardening](../HARDENING.md).

| Setting | Default |
|---------|---------|
| Logging | JSON at `info` |
| Accounting | Disabled |
| Global rate | 100 requests/s, burst 200 |
| Request body / response size | 16 MiB / 64 MiB |
| Global in-flight requests | 64 |
| Backend timeouts | Connect 3s, headers 300s, request 30m, stream idle 120s (headers/request 30s/30s on a decision-only server) |
| Server admission | 8 in flight, queue 32, queue wait 120s |
| Retry attempts | 1 |

Backend timeouts assume a local inference server. Generation servers get the
defaults above; a server whose models are all `type: decision` gets the
decision bounds from the table in [Servers and models](#servers-and-models)
instead. A server's `request_timeout` replaces its request bound, and its
header bound never exceeds it; the other timeouts have no configuration key. A large request waits
tens of seconds on scheduler admission and prefill before its first
response byte, so the header bound covers that wait instead of reporting it
as a backend failure. `config show-effective` shows only a `request_timeout`
written in the configuration; the daemon logs each backend's bounds in a
`backend admission` line at startup.

Whichever in-flight limit is lowest decides when work starts queueing. A
key's own `concurrent_requests` is 8 by default, the same as a server's
default in-flight cap, so a single key is refused with `429` at the per-key gate
rather than queued; raise `concurrent_requests` for a deployment where one
key should be able to queue behind itself. Above that point, excess work
waits in Mellomting's queue, where `queue_size` bounds it and a client
disconnect drains it, rather than in the inference server's own queue, where
neither is true. A queued request keeps its global and per-key in-flight
slots until it is admitted or its client hangs up, so the queue wait is also
how long one stalled server can hold them — size `max_inflight_requests`
against that.

Use `mellomting config show-effective --config-dir .` to inspect all
effective settings. The [design reference](PLAN.md) describes the complete
schema and policy semantics.
