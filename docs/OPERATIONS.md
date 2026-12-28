# Operations

Examples use the installed `mellomting` binary. From a checkout, use
`bin/mellomting`. To select another configuration directory, pass
`--config-dir DIR` after the command or subcommand. See [Without root](#without-root)
for the default lookup order.

## Installation

Run `sudo bin/mellomting install` to install `/usr/local/bin/mellomting`,
or `bin/mellomting install` for `~/.local/bin/mellomting`. This creates
only the binary and refuses symlink destinations.

### systemd

On Linux, `sudo bin/mellomting install --systemd` also prepares the
unprivileged `mellomting` service account, `/etc/mellomting`
(`root:mellomting`, `0750`), the log, state and runtime directories, the
unit, and the logrotate policy. When none exist it writes an incomplete
configuration, a random pepper and an empty users file, each `0640`
`root:mellomting`. Existing configuration and auth files are never
rewritten, and custom auth paths remain operator-managed.

The service is not started. Configure at least one inference server or enable connectors, check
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

On Linux or macOS, `install` places the binary in `~/.local/bin` when run
as your own user. `init` creates two directories with mode 0700:

- `$XDG_CONFIG_HOME/mellomting` (default `~/.config/mellomting`) holds
  the configuration, users file, and pepper.
- `$XDG_STATE_HOME/mellomting` (default `~/.local/state/mellomting`) holds
  the admin socket while the daemon is running.

```sh
bin/mellomting install
mellomting init --backend http://127.0.0.1:11434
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

The daemon, proxy or connector, runs as the logged-in user. Download
`mellomting-darwin-arm64` and `SHA256SUMS` from the release, then:

```sh
shasum -a 256 -c --ignore-missing SHA256SUMS
chmod +x mellomting-darwin-arm64
./mellomting-darwin-arm64 install
mellomting init --backend http://127.0.0.1:11434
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
sudo mellomting init --backend http://127.0.0.1:8000 --config-dir /etc/mellomting
sudo mellomting key create production
sudo systemctl enable --now mellomting
```

An upgrade restarts a running service. Removing the package keeps
`/etc/mellomting`; purging deletes the configuration, auth files, state,
and accounting log, but keeps the service account.

## Connectors

An edge accepts connectors when `connectors.enabled` is true. To create an
edge with a certificate for `edge.example.org` and listen on port 443:

```sh
sudo mellomting init --connectors --host edge.example.org --acme
```

On the edge, create one connector key per deployment, and client keys for the
namespace:

```sh
sudo systemctl enable --now mellomting
sudo mellomting key create gpu_lab --connector lab
sudo mellomting key create alice --models 'lab/*'
```

A connector key does nothing but attach: every other route rejects it. Its
namespace is the first segment of every model its connectors register, so a
server advertising `qwen3` appears as `lab/qwen3`.

On the inference host, install Mellomting and paste the key printed for
`gpu_lab` when prompted:

```sh
sudo mellomting init --edge https://edge.example.org \
  --backend http://127.0.0.1:8000
sudo systemctl enable --now mellomting
```

For scripts, use `--key-stdin < connector.key`.
`init --edge` checks the key with the edge
before writing anything, then writes `/etc/mellomting/connector.key` and a
`config.yaml` with an `attach` section (see
[Configuration](CONFIGURATION.md#attach)). The edge must be `https://`
unless it is a loopback IP address. The connector dials out over the edge's
normal listener, so the server needs no inbound access. Its models appear
in the edge's `/v1/models` and leave when it disconnects.

The connector waits for its server, detaches while the server is down, and
reconnects by itself after a network or edge failure. `mellomting connector
check` tests the key and the servers without the daemon. To rotate the key,
replace the file `attach.key_file` names and restart the service. Revoking, disabling or
expiring the key on the edge detaches its connectors at once.

Stopping the service drains: the edge stops routing to it at once, and
in-flight streams get up to `shutdown.grace_period` (default 30s) to
finish. Above 90 seconds, also raise the unit's `TimeoutStopSec`, or
systemd kills the drain. While the only connector serving a model drains, new
requests for that model get 404; run two connectors per model for restarts
without a gap.

### Connector options

- `init --edge` flags: `--backend` repeats for several local servers and
  defaults to `http://127.0.0.1:8000`; `--backend-key-file` sends a bearer
  token to the local servers, which the edge never sees; `--ca-file`
  verifies the edge against your own CA; `--insecure-edge` sends the key
  over plain http to an edge off loopback.
- `--connector '*'` registers the advertised names unprefixed.
- `--register ID[=ALIAS],...` narrows a connector key to the listed advertised
  ids, each optionally served under an alias: `mellomting key create
  ollama_a --connector '*' --register qwen3-coder:30b=coder` serves that model
  as `coder`. Use it for servers that list everything they hold, such as
  Ollama. Unlisted models are ignored and do not count against
  `connectors.max_models`. An alias contains no `/`, and under `*` neither does
  the served name.
- The edge ends a stream that goes `connectors.stream_idle_timeout` without an
  event (`backend_stream_error` in the access log). Raise it for a server
  that pauses running requests while healthy, as SGLang does when its KV
  cache runs short.
- A configured model on the edge wins over a connector's model of the same
  name. When the edge registers none of a connector's models, the connector logs
  the edge's reason for each.
- A TLS terminator or reverse proxy in front of the edge must pass HTTP/1.1
  `Upgrade` requests through. CDNs and WAFs may not: see
  [connector attach behind proxies and WAFs](CONNECTOR_INTERMEDIARIES.md).

On the edge, `connector attached` and `connector detached` log lines give each
connector's models, the detach reason and the requests served, and `mellomting
top` has a connectors table. Request log lines and accounting records name the
connector as the backend (`connector-<key name>-<n>`). On the connector,
`logging.level: debug` logs each relayed request's path, status, size and
duration (never bodies).

### Connector on macOS, without root

Follow [macOS with launchd](#macos-with-launchd), with `init --edge` in
place of `init --backend` and `key create`:

```sh
mellomting init --edge https://edge.example.org \
  --backend http://127.0.0.1:11434
```

`init` writes the configuration and `connector.key` to `~/.config/mellomting`.
`--backend` defaults to vLLM's port; on a Mac, Ollama listens on 11434, LM
Studio on 1234, `llama-server` and `mlx_lm.server` on 8080. Any server that
lists its models at `/v1/models` attaches. While the Mac sleeps the connector
is gone from the edge, which returns 404 for models only it serves; it
reattaches on wake.

### Scaling to hundreds of sessions

A connector multiplexes requests over one connection. For 256 concurrent
sessions, check the limits at each layer:

| Layer | Setting | Default | For about 256 sessions |
| --- | --- | --- | --- |
| Connector | `connectors.max_concurrency` (per attachment; match the engine, e.g. vLLM `--max-num-seqs`) | 8 | 256 |
| Connector queue | `connectors.queue_size`, `connectors.queue_timeout` | 32, 120s | as needed for bursts above the cap |
| Proxy | `server.max_inflight_requests` | 64 | 512 |
| Client key | `key create --concurrent-requests` | 8 | 256 or more |
| Burst of new requests | `limits.global_burst`, `limits.global_requests_per_second` | 200, 100/s | 1000, 500/s |
| Burst per source address | `limits.preauth_burst`, `limits.preauth_requests_per_second` | 200, 100/s | 1000, 500/s |

Above `connectors.max_concurrency`, requests wait in the connector's queue; beyond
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
| `type` | explicit model mappings only: `generation`, `embedding`, or `decision` |

The edge polls configured backends. Connectors report metadata over their
attachments. vLLM and SGLang report the window; for
Ollama it is the model's `num_ctx`, else the window it is loaded with,
never the larger trained maximum; for llama.cpp it is what one slot can
use. A llama.cpp router lists only trained maximums, so its models have
no window. Capabilities come from SGLang and Ollama, and input modalities
from llama.cpp; vLLM reports none, and nothing is guessed. For a server with explicit model mappings, `metrics: false` also disables
metadata polling. A server using live discovery still receives model probes.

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
[Configuration](CONFIGURATION.md#backends-and-models)), an Info line
`relayed backend error detail` records the relay and its size, not its
text.

With accounting enabled, `mellomting usage report` reports per-key token and
request totals. Rotate the JSONL file with the supplied logrotate policy
(`deploy/mellomting.logrotate`), which uses `copytruncate`: the daemon
keeps the file open, so renaming it does not redirect the writer. A line
can be duplicated or lost between copying and truncating. Rotations must
be numbered (`nodateext`): the daemon and `top` read `usage.jsonl.1` and on,
and logrotate does not prune files an earlier `dateext` policy named by
date.

## Watching the daemon

`mellomting top` shows what the daemon is doing and what is holding it back,
through the admin socket: `/run/mellomting/admin.sock` under the systemd
unit, or the one `init` named in a per-user configuration. `mellomting top
--simulate` shows the view without a daemon, and `?` lists the keys and
explains the terms.

The interactive view streams request changes over the admin socket. A small
dot by the clock pulses on request activity; the same light marks the model in Serving
and the row in Requests. The dot grows brighter and denser as more requests
advance or more bytes move per second. History and rates update once a second.
`--interval` selects fixed refreshes, also used with older daemons.

| View | Shows |
|------|-------|
| Overview | throughput, what is holding traffic back, recent log errors, and Serving: each model with its backends |
| Keys | in flight against `concurrent_requests`, rate, token quota |
| Models | request and token rates per model |
| Backends | edge admission beside the backend's own load report |
| Requests | those in flight, or the last 64 to finish |
| Usage | token use per key, model or backend, from the accounting log |
| Logs | the last 2000 log records the daemon holds |

- Backend load reports come from `/metrics` (vLLM; SGLang started with
  `--enable-metrics`; `llama-server` started with `--metrics`) or
  `/api/ps` (Ollama); a backend that publishes
  neither shows "no metrics". `metrics: false` on a backend stops the
  reads, and a connector's operator can refuse with `attach.metrics: false`.
  A connector's backend detail adds its host's GPUs (`attach.gpus`), one row
  each, with any GPU whose clocks are held down named below. A host runs
  one or more backends, each serving one or more models. Backends' `GPU`
  column sums a host's GPUs on its backend's row; a host running several
  backends gets a row of its own above them, its GPUs in that row's
  detail. Only connectors say which machine they are on. When any backend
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
  a cooldown, a connector state, failures, preempting, requests queued at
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
- `r` (or `--redact`) masks IP addresses, key names and connector names for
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
| Linux | seccomp | `security.seccomp.mode` |
| macOS | Seatbelt | `security.seatbelt.mode` |

Each layer defaults to `best-effort` and warns independently on failure.
Set `required` to refuse startup without it, or
`disabled` to skip it. `mellomting sandbox check` reports support and the
configured startup behavior.

On Linux, `init --sandbox` sets both layers. Check for `seccomp enforced`
in the startup log. Its [feature list](SECCOMP.md) follows the configured
workload. Seccomp requires a cgo-free Linux amd64 or arm64 build.

On Linux, `mellomting sandbox check` reports the kernel ABI, library
maximum and usable ABI. The daemon selects the highest usable ABI on
each start. `security.landlock.minimum_abi` sets the floor (default 4).
Check `applied_abi` and `udp_restricted` in the `sandbox enforced` log
entry. UDP restrictions require ABI 10 or later.

On macOS, a process already inside another sandbox may be unable to
apply Seatbelt.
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
