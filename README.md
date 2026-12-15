# Mellomting

Mellomting gives clients one OpenAI-compatible endpoint for inference servers
such as vLLM, SGLang, llama.cpp, and Ollama. It checks API keys, applies
per-key limits, and routes requests by model. It needs no database and sends
no telemetry.

> **Early version.** Breaking changes are possible.

## Install Mellomting

**Debian or Ubuntu, system service.** Download the `.deb` for your host
(`amd64` or `arm64`) from [Releases](https://github.com/stigtsp/mellomting/releases).
From the download directory:

```sh
sudo apt install ./mellomting_*.deb
```

The package installs the binary, service account, systemd unit, and log
rotation. The service stays stopped until you configure it. To build the
packages yourself, run `make deb` in a checkout. The files are in `dist/`.

**Arch, other Linux distributions, or a per-user install on Linux or macOS.**
From a checkout with Go and Make installed, run:

```sh
make build
bin/mellomting install
```

This installs `mellomting` in `~/.local/bin`. Put that directory on your
`PATH`. For a system service on Arch or another Linux distribution with
systemd, use `sudo bin/mellomting install --systemd` instead and configure
the scaffold it creates. See [systemd installation](docs/OPERATIONS.md#systemd).

## Serve one backend on your LAN

Run Mellomting on the inference host. The backend listens on loopback at
`127.0.0.1:8000`. Mellomting listens on port 8080 on all interfaces for
clients on your trusted LAN. This example uses plain HTTP.

### Run as a system service

With the Debian package, choose one of these commands.

**HTTP on a trusted LAN**

```sh
sudo mellomting init --backend http://127.0.0.1:8000 --listen :8080
```

**HTTPS with Let’s Encrypt**

```sh
sudo mellomting init --backend http://127.0.0.1:8000 --host mellomting.example.org --acme
```

With ACME enabled, Mellomting binds to TCP port 443 for HTTPS and port 80
for certificate validation.

If you used `install --systemd`, set the backend URL and listener in
`/etc/mellomting/config.yaml`, then run `sudo mellomting config check`.
See [Listener and TLS](docs/CONFIGURATION.md#listener-and-tls) for ACME
requirements and the equivalent YAML.

With either installation, create a client key and start the service:

```sh
sudo mellomting key create local
sudo systemctl enable --now mellomting
```

### Run as your user

```sh
mellomting init --backend http://127.0.0.1:8000 --listen :8080
mellomting key create local
mellomting serve
```

### Connect a client

For the plain HTTP setup, use the inference host's LAN hostname or IP address
(`192.168.1.20` here). Set `API_KEY` to the key printed by `key create`.

```sh
curl http://192.168.1.20:8080/v1/models -H "Authorization: Bearer $API_KEY"
```

In an OpenAI-compatible client, use
`http://192.168.1.20:8080/v1` as the base URL and choose a model from the
list. Mellomting discovers models during service, so the backend can be
offline when you run `init`.

For coding agents, choose a model with tool support. [Claude Code](contrib/README.md#claude-code)
requires Anthropic Messages. [Codex](contrib/README.md#codex), including
`codex --oss`, requires the OpenAI Responses API.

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
public DNS name at this host. The following commands assume a fresh Debian
package installation. Run them as root, replacing `edge.example.org` with your hostname:

```sh
mellomting init --connectors --host edge.example.org --acme
systemctl enable --now mellomting
mellomting key create gpu_lab --connector lab
mellomting key create alice --models 'lab/*'
```

The first key is for the connector. The second is for a client and grants
access to models under `lab/`. Each command prints its key once.

**On the inference host**, the example also uses the Debian package. Run
these commands as root and paste the connector key when prompted:

```sh
mellomting init --edge https://edge.example.org \
  --backend http://127.0.0.1:8000
systemctl enable --now mellomting
```

Clients use `https://edge.example.org/v1` with the client key. A model
called `qwen3` on the inference host appears as `lab/qwen3`. Run
`mellomting top` on the public host to see which hosts are attached.

The public host can also serve a backend it reaches directly. For example, if it
runs its own inference server, add `--backend http://127.0.0.1:8000` to
the public host's `init --connectors` command. Direct and attached models appear
in the same client model list, subject to the key's grants.

## Next steps

- Run it as a service: [systemd](docs/OPERATIONS.md#systemd),
  [launchd on macOS](docs/OPERATIONS.md#macos-with-launchd), or the
  [Debian package](docs/OPERATIONS.md#debian-package).
- Configure [static TLS or Let’s Encrypt](docs/CONFIGURATION.md#listener-and-tls).
- Use it from Claude Code, Codex, opencode, pi or maki:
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
