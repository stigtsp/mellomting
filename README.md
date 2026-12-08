# Mellomting

Mellomting is an OpenAI-compatible proxy for inference servers such as vLLM.
It checks API keys, applies per-key limits, and routes inference requests
by model.

```mermaid
flowchart LR
    accTitle: How requests reach inference servers through Mellomting
    accDescr: Clients such as OpenCode, pi and Maki send requests with an API key to Mellomting, which forwards them to one or more inference servers on its local network, or to one or more hosts behind NAT, each running a connector next to its inference server. A connector dials out to Mellomting over HTTPS and requests come back over that connection.

    c["Clients<br/><small>OpenCode, pi, Maki</small>"]
    subgraph d["Local network"]
        m["Mellomting"]
        s@{ shape: procs, label: "servers<br/><small>vLLM, SGLang, Ollama</small>" }
    end
    subgraph n["Behind NAT"]
        h@{ shape: procs, label: "connector + server<br/><small>vLLM, SGLang, Ollama</small>" }
    end
    c -->|API key| m
    m --> s
    m --> h
    h -.->|HTTPS, dials out| m
    style n fill:none,stroke-dasharray: 4 4
```

Solid arrows are requests. The connector is the same binary, run on a
server the proxy cannot dial; requests travel back down the connection it
opens. Mellomting needs no database and sends no telemetry.

> **Early version.** Breaking changes are possible.

## Quick start

From a checkout on Linux or macOS, run these commands as your regular user.
This example uses Make, Go, and an inference server at `127.0.0.1:8000`.

```sh
make build
bin/mellomting init --server http://127.0.0.1:8000
bin/mellomting key create local    # prints the key once; save it
bin/mellomting serve
```

`init` writes the configuration and key
files to `$XDG_CONFIG_HOME/mellomting` (default `~/.config/mellomting`).
The inference server can be offline during setup. During service, Mellomting refreshes the model list automatically.
In another terminal, replace `YOUR_API_KEY` with the key printed above.

```sh
curl http://127.0.0.1:8080/v1/models \
  -H 'Authorization: Bearer YOUR_API_KEY'
```

Use `http://127.0.0.1:8080/v1` as the base URL in your OpenAI-compatible
client, with that key and a model returned by `/v1/models`.

## Quick start with connectors

An edge with a public name and a Let's Encrypt certificate, which
inference servers elsewhere attach to as [connectors](docs/OPERATIONS.md#connectors),
from the [Debian package](docs/OPERATIONS.md#debian-package). As root on
the edge, with ports 80 and 443 reachable from the internet:

```sh
apt-get install ./mellomting_<version>_<arch>.deb
mellomting init --connectors --host edge.example.org --acme
systemctl enable --now mellomting
mellomting key create gpu_lab --connector lab      # prints the connector key
mellomting key create alice --models 'lab/*'   # a client key for its models
```

As root next to the inference server, here vLLM on port 8000:

```sh
apt-get install ./mellomting_<version>_<arch>.deb
echo "$CONNECTOR_KEY" | mellomting init --edge https://edge.example.org \
  --server http://127.0.0.1:8000
systemctl enable --now mellomting
```

`init --edge` checks the key with the edge before it writes
`/etc/mellomting/connector.key`. A model the server calls `qwen3` appears on
the edge as `lab/qwen3`; `mellomting top` on the edge shows the
attachment. To change the key, replace the file `attach.key_file` names and
restart the service.

## Next steps

- Run it as a service: [systemd](docs/OPERATIONS.md#systemd),
  [launchd on macOS](docs/OPERATIONS.md#macos-with-launchd), or the
  [Debian package](docs/OPERATIONS.md#debian-package).
- Serve HTTPS with [your own certificate](docs/CONFIGURATION.md#listener-and-tls)
  or [Let's Encrypt](docs/OPERATIONS.md#acme-certificates).
- Attach inference servers the proxy cannot dial, such as a GPU instance
  behind NAT: [Connectors](docs/OPERATIONS.md#connectors).
- Use it from opencode, pi, maki or Codex:
  [Coding agent integrations](contrib/README.md).

## Documentation

- [Configuration](docs/CONFIGURATION.md): servers, models, TLS, accounting, and limits.
- [Operations](docs/OPERATIONS.md): installation, keys, logs, and troubleshooting.
- [API compatibility](docs/COMPATIBILITY.md): endpoints, streaming, and usage accounting.
- [Hardening](HARDENING.md) and [threat model](THREAT_MODEL.md): security controls and boundaries.
- [Security reporting](SECURITY.md): how to report a vulnerability.

## Development

`make check` runs the quality gates. See [the design](docs/PLAN.md),
[contributor guidance](AGENTS.md), and
[Releases](docs/OPERATIONS.md#releases).

## License

Licensed under the [Apache License, Version 2.0](LICENSE).
