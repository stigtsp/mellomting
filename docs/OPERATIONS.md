# Operations

Examples use an installed `mellomting` binary and `/etc/mellomting/config.yaml`.
For a local build, use `bin/mellomting` and append `--config-dir .` to
commands that read configuration. The configuration flag follows the command
or subcommand; there is no automatic lookup in the working directory.

## Sandbox

Sandbox support depends on the platform:

| Platform | Mechanism | Configured by |
| --- | --- | --- |
| Linux | Landlock | `security.landlock.mode` |
| macOS | Seatbelt | `security.seatbelt.mode` |

Both default to `best-effort`: apply the sandbox when available and warn
otherwise. Set `required` to refuse startup without it, or `disabled` to skip
it. Only the setting for the current platform applies.

Check support and the configured startup behavior:

```sh
mellomting sandbox check
```

On macOS, a process already inside another sandbox may be unable to apply
Seatbelt. In `required` mode, this prevents startup.

Landlock's `minimum_abi` defaults to 4, which needs Linux 6.7 or newer.
Signal and abstract-socket scoping apply from ABI 6 (Linux 6.12).
With a lower ABI, `best-effort` runs without a sandbox and logs a warning;
`required` refuses startup.

## API keys

```sh
mellomting key create NAME
mellomting key list
mellomting key disable ID
mellomting key enable ID
mellomting key revoke ID
```

A key may use every model unless `--models` narrows it to a comma-separated
list of public names. The name must start with a lowercase letter and contain
only lowercase letters, digits and underscores, up to 32 characters; several
keys may share one. `--expires` takes a date (`2027-01-01`) or an RFC 3339
timestamp.

`key create` prints only the new key and a newline to stdout; confirmation
and apply instructions go to stderr. To capture it in a script:

```sh
KEY=$(mellomting key create ci --models my-model)
```

Save the key securely. It cannot be retrieved later. Keys are stored as
HMAC-SHA-256 hashes with a separate pepper file. Their format is
`sk-<username>-<keyid>-<secret>`, with a 16-character hex ID and a 256-bit secret.

Key commands update the users file. The running daemon applies valid changes
automatically within about a second. Existing requests continue normally.
Invalid or unreadable updates leave the previous key store active and log an
error. To trigger an immediate check:

```sh
sudo systemctl reload mellomting
```

Without systemd, send the daemon `SIGHUP`. Automatic checks use modification
time, file identity, size, and permissions. If an editor changes a file in
place while preserving all of those, use SIGHUP to force a reload.

## Agents

With `agents.enabled: true` (see [Configuration](CONFIGURATION.md#agents)),
remote inference servers attach themselves. On the proxy (the "edge"),
create one agent key per deployment, and client keys for the namespace:

```sh
AGENT_KEY=$(mellomting key create gpu_lab --agent lab --expires 2027-01-01)
mellomting key create alice --models 'lab/*'
```

An agent key does nothing but attach: every other route rejects it. Its
namespace is the first segment of every model its agents register, so a
server advertising `qwen3` appears as `lab/qwen3`. `--agent '*'` registers
the advertised names unprefixed. A client key's `NAMESPACE/*` entry grants
every model under that namespace.

`--register` narrows an agent key to the listed advertised ids, each
optionally served under an alias (`ID=ALIAS`). Use it for servers that list
everything they hold, such as Ollama: two hosts can each serve one model at
the root, under names you choose:

```sh
mellomting key create ollama_a --agent '*' --register qwen3-coder:30b=coder
mellomting key create ollama_b --agent '*' --register gpt-oss:20b
mellomting key create alice --models coder,gpt-oss:20b
```

Clients see `coder` and `gpt-oss:20b`; the edge sends `qwen3-coder:30b`
upstream for `coder`. Unlisted models are ignored, and `agents.max_models`
counts only the listed ones, so a host listing many models still attaches.
An alias contains no `/`, and under `*` neither does the served name, so
`org/model` ids need an alias there. Editing the list (re-create the key)
detaches the key's agents; they re-attach under the new list.

Next to the inference server, install Mellomting as on the edge (the Debian
package, or `install --systemd`) and let `init` write a configuration that
attaches the server instead of serving clients:

```sh
echo "$AGENT_KEY" | sudo mellomting init --edge https://edge.example.org \
  --server http://127.0.0.1:8000
sudo systemctl enable --now mellomting
```

`init --edge` checks the key with the edge before writing anything; a
refused key, or agents not enabled on the edge, aborts with nothing
written. It reports whether each `--server` answers yet (one still loading
is fine: the agent waits for it), then writes `/etc/mellomting/agent.key`
and a `config.yaml` whose `attach` section names it (see
[Configuration](CONFIGURATION.md#attach)). `--server` defaults to
`http://127.0.0.1:8000`; repeat it for several local servers, each attached
on its own connection. `--backend-key-file` sends a bearer token to the
local servers, which the edge never sees, and `--ca-file` verifies the edge
against your own CA; both are copied beside the configuration. The edge
must be `https://` unless it is a loopback IP address; `--insecure-edge` sends
the key over plain http anyway.

To rotate the key, replace `agent.key` and restart the service.
`mellomting agent check` repeats the key check and probes the servers, for
scripts that want to fail fast. The agent recovers by itself:

- It waits until the local server lists a model before attaching
  (`waiting for backend`).
- It detaches while the server is down (`backend unavailable; detaching`)
  and reattaches when it returns. A failed health check is not counted
  while requests are in flight, so a busy server is never cut off.
- When its model list changes it opens a new attachment before draining
  the old one, so in-flight streams finish. At an attachment cap it
  replaces the attachment in place, with a gap of one handshake.
- It reconnects with jittered backoff when the connection drops, the
  network goes silent, or the edge restarts.
- While its key is disabled or revoked it keeps retrying, logging
  `agent disconnected; reconnecting` with
  `error="edge refused attach: 401 Unauthorized"`.
- When the edge registers none of its models it logs the edge's reason
  for each, such as `error="edge refused the attachment: no servable
  models: qwen3: model name is configured statically"`: a configured
  model of that name on the edge wins over an agent's.

Stopping the service drains instead of cutting streams: the edge stops
routing to it at once (`top` shows `draining`), and in-flight streams get
up to `shutdown.grace_period` (default 30s) to finish. Set it above your
longest expected stream; above 90 seconds, also raise the unit's
`TimeoutStopSec` with a drop-in, or systemd kills the drain. While the only
agent serving a model drains, new requests for that model get 404; run two
agents per model for restarts without a gap.

The edge ends a stream that goes `agents.stream_idle_timeout` (default
10m) without an event: the access line shows `backend_stream_error` with
a duration just past it and few `bytes_out`. A server that pauses running
requests when its KV cache runs short, as SGLang does when it retracts
them, can be silent that long while healthy; raise the bound for it.

### Agent on macOS, without root

A Mac that serves models to an edge needs no root and no service account:
the agent runs as the logged-in user. Download `mellomting-darwin-arm64`
and `SHA256SUMS` from the release, then:

```sh
shasum -a 256 -c --ignore-missing SHA256SUMS
chmod +x mellomting-darwin-arm64
./mellomting-darwin-arm64 install
echo "$AGENT_KEY" | mellomting init --edge https://edge.example.org \
  --server http://127.0.0.1:11434
mellomting install --launchd
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/mellomting.plist
```

A browser marks what it downloads as quarantined, and Gatekeeper refuses to
run the binary; clear it with `xattr -d com.apple.quarantine
mellomting-darwin-arm64` first (`curl` sets no such mark). The copy
`install` makes in `~/.local/bin` carries none. If that directory is not on
your `PATH`, `install` says so: add it, or use the full path.

`init` writes the configuration and `agent.key` to `~/.config/mellomting`,
as for a proxy (see [Without root](#without-root)); an agent has no admin
socket. The log shows `agent attached` with the models the edge took, and
`mellomting agent check` tests the key and servers without the daemon.

`--server` defaults to vLLM's port. Local servers on a Mac usually listen
elsewhere: Ollama on 11434, LM Studio on 1234, `llama-server` and
`mlx_lm.server` on 8080. Any server that lists its models at `/v1/models`
attaches.

An agent reports what its server says of each model, as the edge reads
configured servers (see [Model metadata](#model-metadata)), and
reattaches when a window or capability changes.

`install --launchd` writes `~/Library/LaunchAgents/mellomting.plist`,
which starts the agent at login and restarts it if it exits. It allows
`shutdown.grace_period` plus ten seconds for a drain before launchd kills
the process. After replacing `agent.key` or editing the configuration,
restart it:

```sh
launchctl kickstart -k gui/$(id -u)/mellomting
```

To upgrade, install the new binary over the old one and restart the job:

```sh
./mellomting-darwin-arm64 install
launchctl kickstart -k gui/$(id -u)/mellomting
```

launchd reads the plist only when the job is loaded, so after rerunning
`install --launchd` (a new binary path or grace period), reload it:

```sh
launchctl bootout gui/$(id -u)/mellomting
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/mellomting.plist
```

To remove the agent, run `launchctl bootout gui/$(id -u)/mellomting`, then
delete `~/Library/LaunchAgents/mellomting.plist`, `~/.local/bin/mellomting`,
`~/.config/mellomting` (which holds `agent.key`),
`~/.local/state/mellomting` and `~/Library/Logs/mellomting`. The log is not
rotated.

The agent runs only while you are logged in and the Mac is awake. During
sleep it is gone from the edge, which returns 404 for models only it
serves, and it reattaches on wake. Keep the Mac awake with
`caffeinate -s` (on AC power) or serve the same models from a second
agent.

Seatbelt applies as on any macOS daemon. A process started inside
another sandbox cannot apply it: `best-effort` warns and runs
unconfined, `required` refuses to start.

### Scaling to hundreds of sessions

One agent connection carries any number of concurrent streams: each is an
HTTP/2 stream with its own flow control, so a client that stops reading
does not stall the others. The test suite runs 256 concurrent streams
through one agent. What limits concurrency is configuration; raise every
layer a request passes through:

| Layer | Setting | Default | For about 256 sessions |
| --- | --- | --- | --- |
| Agent | `agents.max_concurrency` (per attachment; match the engine, e.g. vLLM `--max-num-seqs`) | 8 | 256 |
| Agent queue | `agents.queue_size`, `agents.queue_timeout` | 32, 120s | as needed for bursts above the cap |
| Proxy | `server.max_inflight_requests` | 64 | 512 |
| Client key | `key create --concurrent-requests` | 8 | 256 or more |
| Burst of new requests | `limits.global_burst`, `limits.global_requests_per_second` | 200, 100/s | 1000, 500/s |
| Burst per source address | `limits.preauth_burst`, `limits.preauth_requests_per_second` | 200, 100/s | 1000, 500/s |

Above `agents.max_concurrency`, requests wait in the agent's queue (shown
as QUEUE in `mellomting top`); beyond the queue they get 503. A request
over any other limit gets 429 or 503 at once.

On the edge, `agent attached` lists each agent's models and context
windows. `agent detached` gives the reason (connection closed or lost, agent
key no longer active, discovery failed, edge shutting down), how long the
agent was attached, and the requests it served. `mellomting top` adds an
agents table: slots in use out of `max_concurrency`, queued requests, open
streams, requests and transport failures per agent. Each request row names
the agent serving it. Request log lines and accounting records name the
agent as the backend (`agent-<key name>-<n>`).

On the agent, `agent status` lines report active and total requests every
minute while there is traffic, and `logging.level: debug` logs each
relayed request's path, status, size and duration (never bodies).
Revoking, disabling or expiring the agent key detaches its agents at once.
A TLS terminator or reverse proxy in front of the edge must pass HTTP/1.1
`Upgrade` requests through; the agent always requests HTTP/1.1.
CDNs and WAFs may not: see `docs/AGENT_INTERMEDIARIES.md` (open problem).

## Installation

To install just the binary from a local build:

```sh
sudo bin/mellomting install
```

This installs `/usr/local/bin/mellomting`. Run without `sudo`, it installs
`~/.local/bin/mellomting` instead, and says so if that directory is not on
your `PATH`.
Binary installation creates no configuration or auth files. It uses atomic
replacement, sets mode `0755`, and refuses symlink destinations.

On Linux with systemd, `sudo bin/mellomting install --systemd` also prepares:

- The unprivileged `mellomting` service account.
- `/etc/mellomting` owned by `root:mellomting`, mode `0750`.
- Log, state, and runtime directories owned by `mellomting:mellomting`, mode `0750`.
- The service unit and logrotate policy, followed by `systemctl daemon-reload`.
- An incomplete configuration, random pepper, and empty users file when new,
  each mode `0640`, owned by `root:mellomting`.

The service is not started automatically. Complete the server and model
entries, validate the configuration, and create a key before starting it.
The unit uses the installed binary path, including a custom `--prefix`.

Existing configuration and auth files are never rewritten. With an existing
configuration, a missing default auth file is created only when the
configuration explicitly names that exact default path. Custom auth paths
remain operator-managed.

On macOS, `bin/mellomting install --launchd` installs the binary in
`~/.local/bin` and a LaunchAgent for the current user instead; see
[Agent on macOS, without root](#agent-on-macos-without-root).

### Without root

A proxy for your own use, on Linux or macOS, can run as you. Run as anyone
but root, `install` puts the binary in `~/.local/bin`, and `init` writes the
configuration, users file and pepper to `$XDG_CONFIG_HOME/mellomting`
(default `~/.config/mellomting`) and names an admin socket in
`$XDG_STATE_HOME/mellomting` (default `~/.local/state/mellomting`),
creating both at 0700:

```sh
bin/mellomting install
mellomting init --server http://127.0.0.1:11434
mellomting key create me
mellomting serve
```

Without `--config-dir`, every command picks the configuration the same way.
Root reads only `/etc/mellomting/config.yaml` and never looks at `HOME`.
Anyone else gets whichever of that and their own exists; with both, a
command refuses and names them, rather than guess which key store you
meant, and `init` will not create the second. On a host with a system
install, use `sudo` for it or `--config-dir` for a separate one. A per-user
configuration that is a symlink, or that someone else owns or can write,
is refused. `serve` logs the path it loaded; the systemd unit and the
LaunchAgent always pass `--config` with the file, so what a managed daemon
loads never depends on its environment. `--config FILE` names a
configuration outside a configuration directory; it and `--config-dir`
exclude each other.

If you enable accounting, set `accounting.path` under the state directory
too: its default under `/var/log` needs root. On macOS, `install
--launchd` runs the proxy at login just as it runs an agent; see
[Agent on macOS, without root](#agent-on-macos-without-root). On Linux,
nothing starts a per-user daemon at login: `install --systemd` sets up only
the system service.

### Debian package

`make deb` builds `dist/mellomting_<version>_<arch>.deb` for amd64 and arm64
on any host with Go; it fetches nfpm through `go run`. The package installs:

- `/usr/bin/mellomting`.
- The service unit at `/lib/systemd/system/mellomting.service`, identical to
  `deploy/mellomting.service` except for the binary path.
- The logrotate policy at `/etc/logrotate.d/mellomting`, as a conffile.
- The configuration example at `/usr/share/mellomting/config.yaml.example`.

On install it creates the `mellomting` service account and the configuration,
log, and state directories with the same owners and modes as
`install --systemd`. It writes nothing into `/etc/mellomting` and neither
enables nor starts the service, and it does not install the ACME capability
drop-in (see [ACME certificates](#acme-certificates)). Generate the configuration and auth files in
place, create a key, then start the service:

```sh
sudo apt install ./mellomting_<version>_<arch>.deb
sudo mellomting init --server http://127.0.0.1:8000 --config-dir /etc/mellomting
sudo mellomting key create production
sudo systemctl enable --now mellomting
```

Because `/etc/mellomting` is owned by `root:mellomting`, `init` writes its files
with that group and mode `0640`, so the service can read them. On upgrade a
running service is restarted so the new binary takes effect. Removing the
package stops the service and keeps `/etc/mellomting`; purging deletes the
configuration, auth files, state, and accounting log, but keeps the service
account.

### Releases

Pushing a release tag (`0.2.0`, `v0.2.0`; a suffixed tag such as `0.2.0-rc1`
becomes a pre-release) runs `.github/workflows/release.yml`: it re-runs the
quality gates on the tagged commit, builds `make deb` and `make release`, and
publishes a GitHub release with the three static binaries, the Debian
packages, and `SHA256SUMS` over all of them. The embedded version must equal
the tag, so a release is always built from exactly the tagged tree. Verify a
download against the published sums:

```sh
sha256sum -c --ignore-missing SHA256SUMS
```

## ACME certificates

With `server.tls.acme` (see [Configuration](CONFIGURATION.md#listener-and-tls))
Mellomting gets its certificates from an ACME CA over HTTP-01 and serves
them without a reverse proxy, taking ports 80 and 443. Before enabling it:

- **DNS.** Point both the A and the AAAA record of every domain at this
  host, or remove the AAAA record. Validators prefer IPv6 and fall back to
  IPv4 only on a timeout, so a stale AAAA record fails every time.
- **Port 80 from everywhere.** The CA validates from several vantage points
  at once, so do not allow-list addresses or geo-block port 80. Port 80
  answers only challenges and `robots.txt`, refuses `/v1/` with a message
  to use HTTPS, and redirects everything else to HTTPS. It listens on the
  ingress's address, so an ingress bound to one IP takes port 80 there only.
- **Staging first.** Set `directory_url` to Let's Encrypt staging,
  `https://acme-staging-v02.api.letsencrypt.org/directory`, until a
  certificate arrives, then remove it. Production starts with a fresh
  attempt record, and the untrusted staging certificate is served until the
  production one arrives.
- **Capability.** On Linux, binding ports below 1024 needs
  `CAP_NET_BIND_SERVICE`. `sudo mellomting install --systemd` writes the
  drop-in `/etc/systemd/system/mellomting.service.d/acme.conf` that grants it
  when the configuration already has `tls.acme`. When you enable ACME later,
  or installed the Debian package (which does not install the drop-in), copy
  `deploy/mellomting-acme.conf` from the source tree to that path, then run
  `sudo systemctl daemon-reload` and restart. serve drops the capability
  once both ports are bound. When you turn ACME off, remove the drop-in
  yourself; serve warns at startup while it is still in place.
- **Without root.** A per-user daemon on Linux can bind the ports only after
  lowering the sysctl `net.ipv4.ip_unprivileged_port_start` to the lowest
  port it listens on (80), which applies to every user on the host. macOS
  allows the binds as is.

Issuance runs in the background and never blocks startup. Until a domain has
a certificate, TLS handshakes for it fail. To see each domain's state:

```sh
mellomting top --once
```

prints, after the snapshot, each domain's expiry, renewal time, next attempt
and last error (output piped from `top` does too; the interactive view does
not). The daemon logs `acme certificate obtained` with the next renewal time,
`acme attempt failed` at warn with the CA's problem, and an error when a
renewal is overdue, the CA's answer needs the operator, an order ceiling is
reached, or a certificate expired.

Failures back off to once a day, and a restart does not reset that, so after
fixing the cause (DNS, a firewall, a CAA record), ask the daemon to try now:

```sh
sudo mellomting acme retry llm.example.net   # or no domain for all of them
```

This goes over the admin socket, so it does not work with
`server.admin_socket: disabled`. The order ceilings and any `Retry-After`
from the CA still apply; PLAN §68 lists them. A missing or corrupt
`attempts.json` counts as the hourly ceiling reached, so that domain waits
an hour whatever `acme retry` says.

Let's Encrypt no longer sends expiry emails. Monitor certificate expiry from
outside the host, as you would any other public endpoint.

ACME widens the sandbox: the daemon may read, write, create and remove files
in `storage_dir`, connect to the CA's port (443 for Let's Encrypt) on any
host, and resolve names, which on Linux means reading most of `/etc`. The
CA client itself refuses every host but the CA's. Where that matters, keep
Mellomting on a Unix socket or loopback listener behind Caddy or nginx,
which remains the stronger profile; see [Hardening](../HARDENING.md).

## Model metadata

`/v1/models` tells clients what each model takes, so they can size
prompts and offer tools without per-model client configuration. Each field
is omitted when unknown:

| Field | Source |
|---|---|
| `context_length` | `policy.context_length`, else the smallest window the model's servers report |
| `max_output_tokens` | `policy.max_output_tokens`; not on embedding models |
| `supported_parameters` | `tools` and `reasoning`, when every reporting server has them |
| `architecture.input_modalities` | `text`, plus `image` and `audio` when every reporting server takes them |
| `type` | the model's configured `type`: `generation`, `embedding` or `decision`; not on attached models |

The edge reads its configured servers at startup and every minute, and
agents report their own server's. vLLM and SGLang list the window in
`/v1/models`. Ollama does not, so the window comes from its API: the
model's `num_ctx`, else the window `/api/ps` shows it loaded with, never
the larger trained maximum, since Ollama silently cuts a prompt longer
than the window it runs. A model with neither, not yet loaded, has no
window until it is. Capabilities come from SGLang's `/get_model_info`
(the tool-call and reasoning parsers it was started with, image and audio
input) and Ollama's `/api/show`. vLLM reports none, so its models carry
none; nothing is guessed. A server that cannot be read keeps what it last
reported, and one with `metrics: false` is not read.

opencode v2's vLLM provider discovers models only from cards that claim
`owned_by: "vllm"` and reads `max_model_len`. `server.models_compat: vllm`
makes generation models claim that, adds `max_model_len`, and answers
`GET /health`. It is off by default because the claim is not true of
every deployment.

The integrations in `contrib/` for opencode, pi and maki read Mellomting's
own fields instead, so the agent also learns tool calling, image input,
output caps and which models reason, and none of them needs
`models_compat`; see [Coding agent integrations](../contrib/README.md).

## Health, logs, and usage

`/healthz`, `/readyz`, `/robots.txt` and, when `server.root` is set, `/` are
available without authentication. All inference requests require an API key. Unsupported routes, including backend admin
paths such as `/metrics`, return `404`.

Operational logs are structured JSON to stdout/stderr. API keys, prompts,
responses, and backend credentials are never logged. For a systemd service:

```sh
sudo journalctl -u mellomting
```

Every completed request writes one `request` line, which is the access log:

```json
{"time":"...","level":"INFO","msg":"request","request_id":"...","key_id":"a1b2",
 "key_name":"ci","remote":"198.51.100.9","user_agent":"codex-cli/1.2.3",
 "endpoint":"POST /v1/chat/completions","public_model":"my-model",
 "backend":"a","status":200,"duration_ms":8412,"bytes_in":712,"bytes_out":4108,
 "tokens_in":120,"tokens_out":480,"tokens_total":600,"usage_status":"exact",
 "retry_count":0,"queue_ms":0,"error_class":"ok"}
```

`remote` is the client address after `server.trusted_proxies` is applied, and
`unix` for a Unix-socket client. `user_agent` is client-controlled: it is
truncated and stripped of control characters, but not otherwise trusted.
`usage_status` says whether the backend reported the token counts or they are
unknown; `none` is a request with no usage due (refused, failed, or a stored
response read or cancelled). `queue_ms` is the time spent waiting for a backend admission slot,
summed over attempts; the rest of `duration_ms` is the backend's. To read only
the access log:

```sh
sudo journalctl -u mellomting -o cat | jq 'select(.msg == "request")'
```

`error_class` says which kind of failure occurred, not which request was
malformed. Each bound that can expire has its own class, so a `504` or `503`
names the setting to look at:

| class | bound that ran out |
|-------|--------------------|
| `backend_dial_timeout` | `connect_timeout` |
| `backend_header_timeout` | `header_timeout`: no response header, so queueing and prefill inside the engine |
| `backend_timeout` | `request_timeout` on a non-streaming request |
| `queue_full` | `queue_size`: no slot to wait in |
| `queue_timeout` | `queue_timeout`: waited, but no concurrency slot came free |
| `body_budget` | memory for request bodies being read, `max_buffered_request_bytes` × `max_inflight_requests` |

The timeouts in force for each backend are logged at startup on the
`backend admission` line. When the class alone is not enough — to tell a chat-template
mismatch from a tool-schema, output-limit, or context-window failure, or to
see which backend timed out during a wave of `504`s — raise `logging.level`
to `debug`. Every failed attempt then writes a line of its own, carrying what
the backend said when it answered at all:

```json
{"time":"...","level":"DEBUG","msg":"backend attempt failed","request_id":"...",
 "backend":"a","error_class":"backend_4xx","queue_ms":0,"attempt_ms":912,"status":400,
 "upstream_type":"BadRequestError","upstream_code":"400",
 "upstream_message":"only one system message is allowed"}
```

A failure with no response at all — a header timeout, a refused connection, a
full queue — carries the class and the backend but no `status` or
`upstream_*` fields, because there was nothing to read. `queue_ms` and
`attempt_ms` split each attempt between waiting for admission and waiting on
the backend.

Only the `type`, `code`, and `message` members of an OpenAI-shaped error body
are read, each bounded and stripped of control characters; everything else in
the body is discarded unparsed. The debug line is off by default because a
rejection message can quote the request that caused it.

When the backend answered with a status but a body this cannot read — not
JSON, or past the parse bound — the `upstream_*` fields are present and
empty. That is the answer: the backend refused the request and said nothing
that can safely be repeated. A body past `max_response_bytes` is a different
failure (`backend_5xx`) and never reaches this point.

None of this covers a backend that reports a failure inside a stream it has
already answered `200` to: that reaches the client as stream content and is
logged as `backend_stream_error` or `ok`, not as a rejection.

Three shapes are read: the nested `{"error": {...}}`, the flat `{"object":
"error", ...}`, and `{"error": "<text>"}`. SGLang uses the flat one on chat
completions and the nested one on `/v1/responses`; SystemOne servers such as
Clef, and Ollama, use the string, which fills only `upstream_message`.

The same message is also handed to the client, appended to the sanitized
error, unless `relay_upstream_errors: false` is set on that server's entry
under `servers:` (see [Configuration](CONFIGURATION.md)). Its status, `type`,
and `code` do not change. Only 400, 413, 422 and 429 are relayed: a 5xx says
the server broke rather than that the request was wrong, and its text is where
a traceback or a model path would appear. The debug log above carries those
either way.

Every relay writes an Info line, with the size of what was handed out but not
its text, so the default log stays free of anything the message quoted:

```json
{"time":"...","level":"INFO","msg":"relayed backend error detail",
 "request_id":"...","backend":"a","status":400,"message_bytes":34}
```

The text itself is on the debug `backend attempt failed` line for the same
`request_id`.

With accounting enabled, `mellomting usage report` reports per-key token and
request totals. Use the supplied logrotate policy for the JSONL file; it uses
`copytruncate` because the sandbox retains access to the open file. Renaming
the file does not redirect the running writer to a replacement.

## Watching the daemon

`mellomting top` shows what the daemon is doing and what is holding it back,
through the admin socket: `/run/mellomting/admin.sock` by default, which the
systemd unit's runtime directory holds, or the one `init` named in a
per-user configuration. `top` finds the configuration as other commands do
(see [Without root](#without-root)). To try the view without a
daemon, run `mellomting top --simulate`.

It opens on **Overview**: throughput graphs for the last five minutes, an
attention box listing what is holding traffic back (a key refused at its
`concurrent_requests`, a server in cooldown, vLLM queueing behind the edge,
accounting dropping records), the busiest keys, servers and models, and the
live requests. A refusal is counted apart from errors: it never reaches a
backend. *Offered* requests are those *completed*, those that *failed*,
client errors (4xx), and those a limit *refused*.

The other views are **Keys** (in flight against `concurrent_requests`, rate
against `requests_per_second`, token quota), **Models**, **Servers** (edge
admission beside the server's own report: vLLM and SGLang running, waiting
and KV cache use; Ollama's loaded models), **Requests** (those in flight;
`f` switches to the last 64 to finish, with status, result and timings, and
a request's detail shows how it ended once it does), and **Usage** (token
use per key, model or server over 1 hour, 24 hours and 7 days, from the
accounting log, split into input, cached input, output and reasoning output;
`s` sorts by any of the three, `d` switches between keys, models and
servers, and `w` lists the last 31 days one row each, a day's detail split
by what `d` picks). Days are local dates. Enter opens a detail box for the
selected item. **Logs** shows the daemon's log since it started: the last
2000 records it holds, with access lines evicted first and hidden until `v`;
it follows the newest record until you move up (`F` or End follows again),
folds identical lines into one with a count, and `=` keeps the selected
request's lines. Overview names the log's errors and warnings of the last
five minutes. `?` lists the keys and explains the windows and terms.

Server reports come from `/metrics` (vLLM; SGLang started with
`--enable-metrics`) or `/api/ps` (Ollama). A server that publishes neither
shows "no metrics". To stop reading one, set `metrics: false` on it. A
decision-only server is not read at all unless it has `metrics: true`. An
agent's operator can refuse with `attach.metrics: false`.

A server's detail also shows what the engine says of itself: its version
(read once a minute from vLLM's `/version`, SGLang's `/get_server_info` or
Ollama's `/api/version`), its KV cache capacity and type, SGLang's
`max_running_requests`, each loaded Ollama model's size and quantization,
and the engine's own time to first token over the last minute. Unlike the
edge's first-byte latency, that excludes the network and the edge's queue,
so a gap between the two points at the path rather than the engine.

The Usage view reads the accounting log and its rotations directly, so run
`top` as a user who can read it; if it cannot, that view says so and the rest
still work.

`r` (or `--redact`) masks IP addresses, key names and agent names for
screenshots and screen sharing, keeping each one's first character
(`c░░░░░░░░░░░░`); a key's agent namespace goes too, as a model name's
prefix. A name is masked where it is a name: a configured server, a log
message or a hint that shares a word with a key stays readable. User
agents and log fields `top` does not know are the exception, with every
known name masked wherever it appears in them. `--once`, or output
that is not a terminal, prints plain text; `NO_COLOR` turns colour off. A
daemon older than this `top` gets the old request table.

The socket has mode `0600`, restricting access to the service account and
root. It exposes client addresses, user agents, and token usage. Nothing is
tracked when the socket is off: `server.admin_socket: disabled`, or an unset
socket whose directory is missing or not writable (the daemon logs `default
admin socket unavailable`).

## Troubleshooting

- Configuration errors: run `mellomting config check` and correct the named
  field. Use `config show-effective` to inspect defaults.
- Sandbox startup errors: run `mellomting sandbox check`. The required mode
  refuses startup without full confinement. Use a supported Linux kernel, or
  explicitly choose `best-effort` if running without the sandbox is acceptable.
- Connection failures: check that inference servers are reachable from the
  proxy host and permitted by `security.backend_network`.
- Pepper permission errors: use mode `0600` for a local file, or `0640` with
  an appropriate service group. The setup commands create these modes for you.
- Key changes not taking effect: check the daemon logs for a reload error
  and confirm the key command uses the same configuration as the daemon.
- ACME certificate missing: run `mellomting top --once` for the domain's
  last error, fix the cause, then `mellomting acme retry`. A `permission
  denied` binding port 80 or 443 at startup means the capability drop-in
  or, for a per-user daemon, the sysctl is missing (see
  [ACME certificates](#acme-certificates)).
- `mellomting top` cannot reach the daemon: check that it reads the same
  configuration the daemon was started with, and the daemon log for `default
  admin socket unavailable`; outside the systemd unit, set
  `server.admin_socket` to a path in a directory you own.
