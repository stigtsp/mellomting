# Mellomting

Mellomting is an OpenAI-compatible proxy for inference servers such as vLLM.
It checks API keys, applies per-key limits, and routes inference requests
by model.

```mermaid
flowchart TD
    accTitle: How Mellomting routes requests
    accDescr: Apps and coding agents call Mellomting using the OpenAI-compatible API. Mellomting routes each inference request directly to a server or through an agent to a private server.

    client("Apps and coding agents") -->|OpenAI-compatible API| proxy("Mellomting")
    proxy -->|Direct| server("Inference server")
    proxy -->|Via agent| private("Private inference server")

    classDef endpoint fill:transparent,stroke:#748697,stroke-width:1.5px
    classDef router fill:#174F63,stroke:#5093A6,stroke-width:2px,color:#FFFFFF,font-weight:700
    class client,server,private endpoint
    class proxy router
```

For a server behind NAT, the same binary runs as an agent and opens an
outbound connection to the proxy. Mellomting needs no database and sends
no telemetry.

> **Early version.** Breaking changes are possible.

## Quick start

From a checkout on Linux or macOS, run these commands as your regular user.
You need Make, Go, and an inference server listening at `127.0.0.1:8000`.

```sh
make build
bin/mellomting init --server http://127.0.0.1:8000
bin/mellomting key create local    # prints the key once; save it
bin/mellomting serve
```

`init` discovers the server's models and writes the configuration and key
files to `$XDG_CONFIG_HOME/mellomting` (default `~/.config/mellomting`).
In another terminal, replace `YOUR_API_KEY` with the key printed above.

```sh
curl http://127.0.0.1:8080/v1/models \
  -H 'Authorization: Bearer YOUR_API_KEY'
```

Use `http://127.0.0.1:8080/v1` as the base URL in your OpenAI-compatible
client, with that key and a model returned by `/v1/models`.

## Next steps

- Run it as a service: [systemd](docs/OPERATIONS.md#systemd),
  [launchd on macOS](docs/OPERATIONS.md#macos-with-launchd), or the
  [Debian package](docs/OPERATIONS.md#debian-package).
- Serve HTTPS with [your own certificate](docs/CONFIGURATION.md#listener-and-tls)
  or [Let's Encrypt](docs/OPERATIONS.md#acme-certificates).
- Attach inference servers the proxy cannot dial, such as a GPU instance
  behind NAT: [Agents](docs/OPERATIONS.md#agents), or step by step from
  the Debian package: [An edge for agents](docs/OPERATIONS.md#an-edge-for-agents-from-the-debian-package).
- Use it from opencode, pi or maki:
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
