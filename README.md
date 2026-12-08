# Mellomting

Mellomting gives clients one OpenAI-compatible endpoint for inference servers
such as vLLM, SGLang, llama.cpp, and Ollama. It checks API keys, applies
per-key limits, and routes requests by model. It needs no database and sends
no telemetry.

> **Early version.** Breaking changes are possible.

## Serve one backend on your LAN

Run Mellomting on the same machine as the inference server. The backend can
listen on loopback. Clients use the machine's LAN address to reach Mellomting.

From a checkout on Linux or macOS, run the following as your regular user.
On a trusted LAN, use `--listen :8080` to serve HTTP on all interfaces.

```sh
make build
bin/mellomting init --server http://127.0.0.1:8000 --listen :8080
bin/mellomting key create local
bin/mellomting serve
```

From a LAN client, use the inference host's hostname or IP address
(`192.168.1.20` here). Set `API_KEY` to the key printed by `key create`.

```sh
curl http://192.168.1.20:8080/v1/models -H "Authorization: Bearer $API_KEY"
```

In an OpenAI-compatible client, use
`http://192.168.1.20:8080/v1` as the base URL and choose a model from the
list. Mellomting discovers models during service, so the backend can be
offline when you run `init`.

## Connect inference hosts to a public host

Clients connect to Mellomting on a public host. Each inference host behind
NAT runs Mellomting as a connector. The connector opens an outbound HTTPS
connection to the public host, which sends inference requests back over
that connection.

```mermaid
flowchart LR
    accTitle: Public host with an attached inference host and an optional direct backend
    c["Client"] -->|HTTPS with client key| edge["Mellomting on public host"]
    subgraph host["Inference host behind NAT"]
        conn["Mellomting connector"] -->|loopback| backend["Inference server"]
    end
    conn -->|opens HTTPS connection| edge
    edge -.->|optional direct route| direct["Reachable inference server"]
```

**On the public host**, allow inbound TCP on ports 80 and 443. Point your
public DNS name at this host. Install the Debian package and run these
commands as root, replacing `edge.example.org` with your hostname:

```sh
mellomting init --connectors --host edge.example.org --acme
systemctl enable --now mellomting
mellomting key create gpu_lab --connector lab
mellomting key create alice --models 'lab/*'
```

The first key is for the connector. The second is for a client and grants
access to models under `lab/`. Each command prints its key once.

**On the inference host**, install the Debian package and set
`CONNECTOR_KEY` to the first key. Run as root:

```sh
printf '%s\n' "$CONNECTOR_KEY" | mellomting init --edge https://edge.example.org \
  --server http://127.0.0.1:8000
systemctl enable --now mellomting
```

Clients use `https://edge.example.org/v1` with the client key. A model
called `qwen3` on the inference host appears as `lab/qwen3`. Run
`mellomting top` on the public host to see which hosts are attached.

The public host can also serve a backend it reaches directly. For example, if it
runs its own inference server, add `--server http://127.0.0.1:8000` to
the public host's `init --connectors` command. Direct and attached models appear
in the same client model list, subject to the key's grants.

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
