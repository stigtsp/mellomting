# Security policy

See [the threat model](THREAT_MODEL.md) for assumptions, [Hardening](HARDENING.md)
for deployment controls, and [the design](docs/PLAN.md) §4 for security invariants.

## Reporting a vulnerability

1. Open the **Security** tab of this repository and choose
   **Report a vulnerability** (private disclosure).
2. Include: affected version (run `mellomting version`), configuration used,
   and a minimal reproduction if you have one. Remove API keys, credentials,
   and private prompts before sharing configuration or logs.

Maintainers respond on a best-effort basis. Keep reports private until
the issue is addressed or a disclosure decision is made.

## Out of scope

Outside Mellomting's security scope (PLAN §5.3) and not accepted as
vulnerabilities:

- Kernel or host root compromise, malicious host administrators, physical
  attacks.
- Malicious model-server code (vLLM etc. runs as a separate process and is
  not sandboxed by Mellomting).
- Volumetric upstream DDoS and compromise of a TLS terminator in front of
  Mellomting.
- Landlock's stated limitations (PLAN §5.2): Landlock is defence in depth,
  not a post-compromise isolation guarantee.

## What Mellomting does not expose

- No web UI and no management HTTP API — configuration and API keys are
  managed by offline CLI commands over local files.
- No database and no plugin system.
- Mellomting sends no telemetry. It contacts inference servers for model
  discovery, inference, and operational metadata. Connectors dial their
  configured edge. Enabling ACME also permits certificate issuance and renewal.

## Verifying your deployment

- `mellomting config check --config-dir <dir>` — validates the configuration.
- `mellomting sandbox check --config-dir <dir>` — reports sandbox support
  and the configured startup behavior.
- `mellomting config show-effective --config-dir <dir>` — shows the effective
  configuration with defaults applied.
