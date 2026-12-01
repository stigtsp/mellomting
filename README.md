# Mellomting

Mellomting is a small OpenAI-compatible proxy for inference servers such as
vLLM. It manages API keys, routes requests, and applies limits. Inference
servers it cannot reach, such as cloud GPU instances without inbound access,
can attach themselves: the same daemon, configured as an agent. It runs as
one binary, without a database or telemetry.

> **Early version.** Under active development; expect some breaking changes.

## Quick start

You need Linux or macOS, Go, and a running inference server, here at
`127.0.0.1:8000`.

```sh
make build
bin/mellomting init --server http://127.0.0.1:8000
bin/mellomting key create local    # prints the key once; save it
bin/mellomting serve
```

`init` discovers the server's models and writes the configuration and key
files to `~/.config/mellomting`, or to `/etc/mellomting` when run as root.
Later commands find that directory by themselves. In another terminal:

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
  behind NAT: [Agents](docs/OPERATIONS.md#agents).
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
