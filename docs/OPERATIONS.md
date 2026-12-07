# Operations

Examples use an installed `mellomting` binary; for a local build, use
`bin/mellomting`. Commands find the configuration by themselves (see
[Without root](#without-root)); `--config-dir DIR`, after the command or
subcommand, names another. Nothing is looked up in the working directory.

## Installation

```sh
sudo bin/mellomting install
```

installs `/usr/local/bin/mellomting`; without `sudo`, `~/.local/bin/mellomting`.
It creates no configuration or auth files and refuses symlink destinations.

### systemd

On Linux, `sudo bin/mellomting install --systemd` also prepares the
unprivileged `mellomting` service account, `/etc/mellomting`
(`root:mellomting`, `0750`), the log, state and runtime directories, the
unit, and the logrotate policy. When none exist it writes an incomplete
configuration, a random pepper and an empty users file, each `0640`
`root:mellomting`. Existing configuration and auth files are never
rewritten, and custom auth paths remain operator-managed.

The service is not started. Complete the server and model entries, check
the configuration, and create a key first:

```sh
sudo editor /etc/mellomting/config.yaml
sudo /usr/local/bin/mellomting config check
sudo /usr/local/bin/mellomting key create production
sudo systemctl enable --now mellomting
```

The service listens on a Unix socket at `/run/mellomting/mellomting.sock` by
default.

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

Without `--config-dir`, root reads only `/etc/mellomting/config.yaml`.
Anyone else gets whichever of that and their own exists; with both, a
command refuses and names them, and `init` will not create the second. A
per-user configuration that is a symlink, or that someone else owns or can
write, is refused. `--config FILE` names a configuration outside a
configuration directory; the systemd unit and the LaunchAgent always pass
it.

If you enable accounting, set `accounting.path` under the state directory:
its default under `/var/log` needs root. On Linux, nothing starts a per-user
daemon at login.

### macOS with launchd

The daemon, proxy or agent, runs as the logged-in user. Download
`mellomting-darwin-arm64` and `SHA256SUMS` from the release, then:

```sh
shasum -a 256 -c --ignore-missing SHA256SUMS
chmod +x mellomting-darwin-arm64
./mellomting-darwin-arm64 install
mellomting init --server http://127.0.0.1:11434
mellomting key create me
mellomting install --launchd
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/mellomting.plist
```

A browser download is quarantined and Gatekeeper refuses to run it; clear
that with `xattr -d com.apple.quarantine mellomting-darwin-arm64` first.

The LaunchAgent starts the daemon at login and restarts it if it exits. It
runs only while you are logged in and the Mac is awake (`caffeinate -s`
keeps it awake on AC power). After editing the configuration or installing
a new binary, restart it:

```sh
launchctl kickstart -k gui/$(id -u)/mellomting
```

After rerunning `install --launchd`, reload the plist with `launchctl
bootout gui/$(id -u)/mellomting` and the `bootstrap` line above. To remove
everything, `bootout`, then delete the plist, `~/.local/bin/mellomting`,
`~/.config/mellomting` (which holds the key files),
`~/.local/state/mellomting` and `~/Library/Logs/mellomting`. The log is not
rotated.

### Debian package

`make deb` builds `dist/mellomting_<version>_<arch>.deb` for amd64 and
arm64. The package installs `/usr/bin/mellomting`, the unit, the logrotate
policy and `/usr/share/mellomting/config.yaml.example`, and creates the
service account and directories as `install --systemd` does. It writes
nothing into `/etc/mellomting` and does not start the service:

```sh
sudo apt install ./mellomting_<version>_<arch>.deb
sudo mellomting init --server http://127.0.0.1:8000 --config-dir /etc/mellomting
sudo mellomting key create production
sudo systemctl enable --now mellomting
```

An upgrade restarts a running service. Removing the package keeps
`/etc/mellomting`; purging deletes the configuration, auth files, state,
and accounting log, but keeps the service account.

### An edge for agents, from the Debian package

An edge with a public name and an ACME certificate, which inference
servers elsewhere attach to as [agents](#agents). As root on the edge,
with ports 80 and 443 reachable from the internet:

```sh
apt-get install ./mellomting_<version>_<arch>.deb
mellomting init --agents --host edge.example.org --acme
systemctl enable --now mellomting
mellomting key create gpu_lab --agent lab      # prints the agent key
mellomting key create alice --models 'lab/*'   # a client key for its models
```

As root next to the inference server, here vLLM on port 8000:

```sh
apt-get install ./mellomting_<version>_<arch>.deb
echo "$AGENT_KEY" | mellomting init --edge https://edge.example.org \
  --server http://127.0.0.1:8000
systemctl enable --now mellomting
```

`init --edge` checks the key with the edge before it writes
`/etc/mellomting/agent.key`. A model the server calls `qwen3` appears on
the edge as `lab/qwen3`; `mellomting top` on the edge shows the
attachment. To change the key, replace `agent.key` and restart the
service.

## API keys

```sh
mellomting key create NAME
mellomting key list
mellomting key disable ID
mellomting key enable ID
mellomting key revoke ID
```

`key create` prints only the new key to stdout, so
`KEY=$(mellomting key create ci --models my-model)` captures it. Save it:
it cannot be retrieved later. Keys are stored as HMAC-SHA-256 hashes with a
separate pepper file.

A key may use every model unless `--models` narrows it to a comma-separated
list of public names. The name is lowercase letters, digits and
underscores, starting with a letter, up to 32 characters; several keys may
share one. `--expires` takes a date (`2027-01-01`) or an RFC 3339
timestamp. Rate and concurrency flags are in `key create --help`.

The running daemon applies valid changes to the users file within about a
second; requests in flight continue. An invalid or unreadable file leaves
the previous key store active and logs an error. `sudo systemctl reload
mellomting`, or `SIGHUP`, checks at once.

## ACME certificates

With `server.tls.acme` (see [Configuration](CONFIGURATION.md#listener-and-tls))
Mellomting gets its certificates from an ACME CA over HTTP-01 and serves
them without a reverse proxy, taking ports 80 and 443. Before enabling it:

- **DNS.** Point both the A and the AAAA record of every domain at this
  host, or remove the AAAA record: validators prefer IPv6.
- **Port 80 from everywhere.** The CA validates from several vantage points,
  so do not allow-list addresses or geo-block port 80. It answers only
  challenges and `robots.txt`, refuses `/v1/`, and redirects everything
  else to HTTPS.
- **Staging first.** Set `directory_url` to Let's Encrypt staging,
  `https://acme-staging-v02.api.letsencrypt.org/directory`, until a
  certificate arrives, then remove it.
- **Capability.** On Linux, binding ports below 1024 needs
  `CAP_NET_BIND_SERVICE`. The shipped unit grants it, and serve drops it
  once its listeners are bound. A drop-in
  `/etc/systemd/system/mellomting.service.d/acme.conf` from an earlier
  release is no longer needed and can be deleted.
- **Without root.** A per-user daemon on Linux can bind the ports only after
  lowering the sysctl `net.ipv4.ip_unprivileged_port_start` to 80, which
  applies to every user on the host. macOS allows the binds as is.

Issuance runs in the background and never blocks startup. Until a domain has
a certificate, TLS handshakes for it fail. `mellomting top --once` prints
each domain's expiry, renewal time, next attempt and last error.

Failures back off to once a day, and a restart does not reset that. After
fixing the cause (DNS, a firewall, a CAA record), ask the daemon to try now:

```sh
sudo mellomting acme retry llm.example.net   # or no domain for all of them
```

This goes over the admin socket. The order ceilings and any `Retry-After`
from the CA still apply (PLAN §68).

Let's Encrypt no longer sends expiry emails; monitor certificate expiry from
outside the host.

ACME widens the sandbox, so a reverse proxy in front of a Unix socket or
loopback listener remains the stronger profile; see
[Hardening](../HARDENING.md).

## Agents

With `agents.enabled: true` (see [Configuration](CONFIGURATION.md#agents)),
remote inference servers attach themselves. `init --agents` writes it, and
needs no `--server` for an edge that agents alone serve; `--host` names the
edge and `--acme` obtains its certificates, listening on `:443`:

```sh
sudo mellomting init --agents --host edge.example.org --acme
```

On the edge, create one agent key per deployment, and client keys for the
namespace:

```sh
AGENT_KEY=$(mellomting key create gpu_lab --agent lab --expires 2027-01-01)
mellomting key create alice --models 'lab/*'
```

An agent key does nothing but attach: every other route rejects it. Its
namespace is the first segment of every model its agents register, so a
server advertising `qwen3` appears as `lab/qwen3`.

Next to the inference server, install Mellomting as on the edge and let
`init` write a configuration that attaches the server instead of serving
clients:

```sh
echo "$AGENT_KEY" | sudo mellomting init --edge https://edge.example.org \
  --server http://127.0.0.1:8000
sudo systemctl enable --now mellomting
```

`init --edge` reads the key from standard input and checks it with the edge
before writing anything, then writes `/etc/mellomting/agent.key` and a
`config.yaml` with an `attach` section (see
[Configuration](CONFIGURATION.md#attach)). The edge must be `https://`
unless it is a loopback IP address. The agent dials out over the edge's
normal listener, so the server needs no inbound access. Its models appear
in the edge's `/v1/models` and leave when it disconnects.

The agent waits for its server, detaches while the server is down, and
reconnects by itself after a network or edge failure. `mellomting agent
check` tests the key and the servers without the daemon. To rotate the key,
replace `agent.key` and restart the service. Revoking, disabling or
expiring the key on the edge detaches its agents at once.

Stopping the service drains: the edge stops routing to it at once, and
in-flight streams get up to `shutdown.grace_period` (default 30s) to
finish. Above 90 seconds, also raise the unit's `TimeoutStopSec`, or
systemd kills the drain. While the only agent serving a model drains, new
requests for that model get 404; run two agents per model for restarts
without a gap.

Less common:

- `init --edge` flags: `--server` repeats for several local servers and
  defaults to `http://127.0.0.1:8000`; `--backend-key-file` sends a bearer
  token to the local servers, which the edge never sees; `--ca-file`
  verifies the edge against your own CA; `--insecure-edge` sends the key
  over plain http to an edge off loopback.
- `--agent '*'` registers the advertised names unprefixed.
- `--register ID[=ALIAS],...` narrows an agent key to the listed advertised
  ids, each optionally served under an alias: `mellomting key create
  ollama_a --agent '*' --register qwen3-coder:30b=coder` serves that model
  as `coder`. Use it for servers that list everything they hold, such as
  Ollama. Unlisted models are ignored and do not count against
  `agents.max_models`. An alias contains no `/`, and under `*` neither does
  the served name.
- The edge ends a stream that goes `agents.stream_idle_timeout` without an
  event (`backend_stream_error` in the access log). Raise it for a server
  that pauses running requests while healthy, as SGLang does when its KV
  cache runs short.
- A configured model on the edge wins over an agent's model of the same
  name. When the edge registers none of an agent's models, the agent logs
  the edge's reason for each.
- A TLS terminator or reverse proxy in front of the edge must pass HTTP/1.1
  `Upgrade` requests through. CDNs and WAFs may not: see
  `docs/AGENT_INTERMEDIARIES.md` (open problem).

On the edge, `agent attached` and `agent detached` log lines give each
agent's models, the detach reason and the requests served, and `mellomting
top` has an agents table. Request log lines and accounting records name the
agent as the backend (`agent-<key name>-<n>`). On the agent,
`logging.level: debug` logs each relayed request's path, status, size and
duration (never bodies).

### Agent on macOS, without root

Follow [macOS with launchd](#macos-with-launchd), with `init --edge` in
place of `init --server` and `key create`:

```sh
echo "$AGENT_KEY" | mellomting init --edge https://edge.example.org \
  --server http://127.0.0.1:11434
```

`init` writes the configuration and `agent.key` to `~/.config/mellomting`.
`--server` defaults to vLLM's port; on a Mac, Ollama listens on 11434, LM
Studio on 1234, `llama-server` and `mlx_lm.server` on 8080. Any server that
lists its models at `/v1/models` attaches. While the Mac sleeps the agent
is gone from the edge, which returns 404 for models only it serves; it
reattaches on wake.

### Scaling to hundreds of sessions

One agent connection carries any number of concurrent streams. What limits
concurrency is configuration; raise every layer a request passes through:

| Layer | Setting | Default | For about 256 sessions |
| --- | --- | --- | --- |
| Agent | `agents.max_concurrency` (per attachment; match the engine, e.g. vLLM `--max-num-seqs`) | 8 | 256 |
| Agent queue | `agents.queue_size`, `agents.queue_timeout` | 32, 120s | as needed for bursts above the cap |
| Proxy | `server.max_inflight_requests` | 64 | 512 |
| Client key | `key create --concurrent-requests` | 8 | 256 or more |
| Burst of new requests | `limits.global_burst`, `limits.global_requests_per_second` | 200, 100/s | 1000, 500/s |
| Burst per source address | `limits.preauth_burst`, `limits.preauth_requests_per_second` | 200, 100/s | 1000, 500/s |

Above `agents.max_concurrency`, requests wait in the agent's queue; beyond
the queue they get 503. A request over any other limit gets 429 or 503 at
once.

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
agents report their own server's. vLLM and SGLang report the window; for
Ollama it is the model's `num_ctx`, else the window it is loaded with,
never the larger trained maximum; for llama.cpp it is what one slot can
use. A llama.cpp router lists only trained maximums, so its models have
no window. Capabilities come from SGLang and Ollama, and input modalities
from llama.cpp; vLLM reports none, and nothing is guessed. A server with
`metrics: false` is not read.

`server.models_compat: vllm` is for opencode v2's vLLM provider, which
discovers models only from cards that claim `owned_by: "vllm"`: generation
models claim that, carry `max_model_len`, and `GET /health` answers. It is
off by default because the claim is not true of every deployment. The
integrations in [contrib/](../contrib/README.md) do not need it.

## Health, logs, and usage

`/healthz`, `/readyz`, `/robots.txt` and, when `server.root` is set, `/` are
available without authentication. All inference requests require an API key.
Unsupported routes, including backend admin paths such as `/metrics`, return
`404`.

Operational logs are structured JSON to stdout/stderr (`journalctl -u
mellomting` under systemd). API keys, prompts, responses, and backend
credentials are never logged.

Every completed request writes one `request` line, the access log:

```json
{"time":"...","level":"INFO","msg":"request","request_id":"...","key_id":"a1b2",
 "key_name":"ci","remote":"198.51.100.9","user_agent":"codex-cli/1.2.3",
 "endpoint":"POST /v1/chat/completions","public_model":"my-model",
 "backend":"a","status":200,"duration_ms":8412,"bytes_in":712,"bytes_out":4108,
 "tokens_in":120,"tokens_out":480,"tokens_total":600,"usage_status":"exact",
 "retry_count":0,"queue_ms":0,"error_class":"ok"}
```

```sh
sudo journalctl -u mellomting -o cat | jq 'select(.msg == "request")'
```

- `remote` is the client address after `server.trusted_proxies` is applied,
  and `unix` for a Unix-socket client.
- `user_agent` is client-controlled: truncated and stripped of control
  characters, but not otherwise trusted.
- `usage_status` says whether the backend reported the token counts;
  `none` is a request with no usage due.
- `queue_ms` is the wait for a backend admission slot, summed over
  attempts.
- `affinity` is `home` when the request reached its session's replica,
  `spill` when that one was full and the next took it, and empty when it
  was not placed by session ([Session affinity](SESSION_AFFINITY.md)). A
  run of `spill` means the session's server is undersized for its share.

Each bound that can expire has its own `error_class`, so a `504` or `503`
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
`backend admission` line.

To see what a backend said when it rejected a request, raise
`logging.level` to `debug`. Every failed attempt then writes a `backend
attempt failed` line with the backend, class, `queue_ms`, `attempt_ms`,
and, when the backend answered, its `status` and the `upstream_type`,
`upstream_code` and `upstream_message` from its error body, each bounded
and stripped of control characters. Empty `upstream_*` fields mean the body
could not be read safely. The line is off by default because a rejection
message can quote the request that caused it.

When that message is relayed to the client (see
[Configuration](CONFIGURATION.md#servers-and-models)), an Info line
`relayed backend error detail` records the relay and its size, not its
text.

With accounting enabled, `mellomting usage report` reports per-key token and
request totals. Rotate the JSONL file with the supplied logrotate policy
(`deploy/mellomting.logrotate`), which uses `copytruncate`: the daemon
keeps the file open, so renaming it does not redirect the writer. A line
can be duplicated or lost between copying and truncating.

## Watching the daemon

`mellomting top` shows what the daemon is doing and what is holding it back,
through the admin socket: `/run/mellomting/admin.sock` under the systemd
unit, or the one `init` named in a per-user configuration. `mellomting top
--simulate` shows the view without a daemon, and `?` lists the keys and
explains the terms.

| View | Shows |
|------|-------|
| Overview | throughput, what is holding traffic back, recent log errors, and Serving: each model with its servers |
| Keys | in flight against `concurrent_requests`, rate, token quota |
| Models | request and token rates per model |
| Servers | edge admission beside the server's own load report |
| Requests | those in flight, or the last 64 to finish |
| Usage | token use per key, model or server, from the accounting log |
| Logs | the last 2000 log records the daemon holds |

- Server load reports come from `/metrics` (vLLM; SGLang started with
  `--enable-metrics`; `llama-server` started with `--metrics`) or
  `/api/ps` (Ollama); a server that publishes
  neither shows "no metrics". `metrics: false` on a server stops the
  reads, and an agent's operator can refuse with `attach.metrics: false`.
  An agent's server detail adds its host's GPUs (`attach.gpus`), one row
  each, with any GPU whose clocks are held down named below. A host runs
  one or more servers, each serving one or more models. Servers' `GPU`
  column sums a host's GPUs on its server's row; a host running several
  servers gets a row of its own above them, its GPUs in that row's
  detail. Only agents say which machine they are on. When any server
  reports GPUs, Serving adds `GPU` (mean busy, the hottest GPU, `!` for
  clocks held down or ECC errors) and `PWR`; a held GPU stays marked for
  30 seconds, as the driver's reasons flap, and is an Attention line, as
  are ECC errors. VRAM is left to the detail: vLLM takes its share at
  start, so a full GPU is normal, and `KV` is the pressure that matters.
- Serving puts each model over the servers that serve it, both by name,
  so rows stay put as traffic moves; colour, `STATE` and Attention mark
  what is wrong. A model's line sums its servers' slots. A server row
  shows its admission slots, its engine, its KV cache and the prefix-cache
  hit rate (`HIT`), and in `STATE` the one thing most worth knowing:
  a cooldown, an agent state, failures, preempting, requests queued at
  the edge or waiting in the engine, a full server, else `ok`. Slots and
  engine figures belong to the whole server, so a server shared by models
  (`∘`) repeats them under each. When the panel is short, every model gets
  a line before any opens into its servers; a folded model (`×2`) shows
  its servers' slots together and their failures, cooldowns and busy
  servers summed.
- `DECODE` and `PREFILL` are the tokens a second a server's engine
  generated and processed, a mean decaying over a minute as load
  averages do, from vLLM's, SGLang's
  and llama.cpp's own token counters, so they follow the work as it
  happens. A model's row is its share of each server's, by the tokens
  the edge counted there, so a shared server is not counted twice.
  Ollama counts no tokens: its decode is the output the edge counted as
  each request ended, marked `≈`, and it has no prefill. A server's
  detail adds a 10-second decaying mean, 5- and 15-minute means, the highest 10-second
  mean, and the decode speed of single streams. The header's two token
  graphs are every server's decode and prefill together; refusals are a
  count on the line below.
- The Usage view reads the accounting log and its rotations directly, so
  run `top` as a user who can read it.
- `r` (or `--redact`) masks IP addresses, key names and agent names for
  screenshots, keeping each one's first character.
- `--once`, or output that is not a terminal, prints plain text; `NO_COLOR`
  turns colour off.

The socket has mode `0600`, restricting access to the service account and
root. It exposes client addresses, user agents, and token usage. Nothing is
tracked when the socket is off: `server.admin_socket: disabled`, or an unset
socket whose directory is missing or not writable (the daemon logs `default
admin socket unavailable`).

## Sandbox

| Platform | Mechanism | Configured by |
| --- | --- | --- |
| Linux | Landlock | `security.landlock.mode` |
| macOS | Seatbelt | `security.seatbelt.mode` |

Both default to `best-effort`: apply the sandbox when available, otherwise
warn and run unconfined. Set `required` to refuse startup without it, or
`disabled` to skip it. `mellomting sandbox check` reports support and the
configured startup behavior.

Landlock needs ABI 4 (Linux 6.7) by default. On macOS, a process already
inside another sandbox may be unable to apply Seatbelt. In both cases
`best-effort` warns and runs unconfined, and `required` refuses to start.
[Hardening](../HARDENING.md) lists what the policy grants.

## Releases

Pushing a release tag (`0.2.0`, `v0.2.0`; a suffixed tag such as `0.2.0-rc1`
becomes a pre-release) runs `.github/workflows/release.yml`: it re-runs the
quality gates on the tagged commit, builds `make deb` and `make release`, and
publishes a GitHub release with the three static binaries, the Debian
packages, and `SHA256SUMS` over all of them. Verify a download with
`sha256sum -c --ignore-missing SHA256SUMS`.

## Troubleshooting

- Configuration errors: run `mellomting config check` and correct the named
  field. `config show-effective` prints the defaults.
- Sandbox startup errors: run `mellomting sandbox check`. `required`
  refuses startup without full confinement; choose `best-effort` only if
  running without the sandbox is acceptable.
- Connection failures: check that inference servers are reachable from the
  proxy host and permitted by `security.backend_network`.
- Pepper permission errors: use mode `0600` for a local file, or `0640` with
  an appropriate service group.
- Key changes not taking effect: check the daemon logs for a reload error
  and confirm the key command uses the same configuration as the daemon.
- ACME certificate missing: run `mellomting top --once` for the domain's
  last error, fix the cause, then `mellomting acme retry`. A `permission
  denied` binding port 80 or 443 means the unit lacks the capability (one
  from before it was granted there) or, for a per-user daemon, the sysctl
  is missing.
- `mellomting top` cannot reach the daemon: check that it reads the same
  configuration as the daemon, and the daemon log for `default admin socket
  unavailable`; outside the systemd unit, set `server.admin_socket` to a
  path in a directory you own.
