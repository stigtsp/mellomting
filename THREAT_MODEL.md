# Threat model

## Assumptions

1. Clients are untrusted. Threats include:

   - bearer-token brute force and API-key enumeration;
   - malformed HTTP, malformed JSON, oversized bodies and huge headers;
   - slowloris and connection/request floods;
   - long-running stream and backend queue exhaustion;
   - excessive output requests, retry amplification, malformed SSE;
   - log injection and cross-key response-ID access;
   - reaching backend administrative endpoints and smuggling backend
     authentication headers;
   - bypassing model access rules, including through backend model names.

2. The proxy may be compromised. Sandboxing and host hardening limit the
   resources a compromised process can access.

3. Backends are separate processes. vLLM servers run outside Mellomting
   and are not sandboxed by it. Local backends should expose only the
   inference functionality they need, run as different unprivileged users,
   and keep admin/dev endpoints disabled (PLAN §67).

4. Attached connectors (PLAN §104) are backends that dial in, run by someone
   other than the proxy's operator. A connector key authorizes serving models
   under its namespace and nothing else. The connector sees every prompt
   routed to it and chooses the responses. Its usage claims and response
   headers are bounded, its model names cannot shadow configured models or
   another key's, and attaching never makes the proxy dial out. Per
   deployment, short-lived connector keys are advised (PLAN §104.7).
   A client's session ID steers which replica of a model it reaches, among
   those its key may use and only when one has room; the placement is
   keyed by the pepper, so it cannot be computed from outside to aim
   sessions at one replica.

5. Local users are untrusted unless they are root or the service account.
   The admin socket that `mellomting top` reads is on by default; it is
   `0600` and off the ingress, because it shows every caller's address,
   user agent and token use (PLAN §43). Its one write, `POST /acme/retry`,
   only clears an ACME backoff schedule. Without `--config-dir`, root reads only
   `/etc/mellomting`, and a per-user configuration that someone else owns
   or can write is refused (PLAN §77a.1).

6. With `tls.acme` (PLAN §68) the proxy faces the internet on ports 80 and
   443. The unauthenticated surface is the health endpoints, `/robots.txt`
   and an optional `/` on the ingress, and on port 80 challenge answers,
   `robots.txt`, a 403 for `/v1/` and redirects to HTTPS. None of them reads
   a backend or key, and no redirect target comes from the request. The CA
   is trusted to issue for the configured names; the proxy trusts nothing
   else in its answers and caps its own request rate and order count so a
   fault cannot turn into a flood.

## What the sandbox does not solve

If Mellomting is compromised, an attacker may still misuse what Mellomting
is intentionally allowed to touch (PLAN §5.2): already-open files, the
accounting file descriptor, configured backend ports, backend credentials
already in memory, anything the configured destination policy allows, and,
when a backend or connector edge URL uses a hostname, the resolver.
On Linux this grants read access to the resolver configuration directories,
usually all of `/etc`. From Landlock ABI 10, DNS also permits ephemeral UDP
binds and sends to port 53 on any host. Earlier ABIs lack UDP port checks.
The [seccomp allowlist](docs/SECCOMP.md) denies new UDP sockets without
runtime DNS. It cannot restrict a permitted socket to a destination.
With `tls.acme`, add the certificate and account keys in `storage_dir`
(read, write, create and remove), TCP connect to the CA's port on any host
(the TCP rule names a port; only the CA client's host check narrows it),
and the resolver access above. The capability used to bind ports 80 and 443
is dropped before the sandbox, so it is not among them. Keep backend
credentials in protected files referenced by configuration, rather than in
the YAML itself.

## Out of scope

Not protectable by Mellomting alone (PLAN §5.3): kernel/host compromise,
malicious administrators, malicious model-server code, physical attacks,
volumetric upstream DDoS, compromise of a front-end TLS terminator, and a
hostile ACME CA (the configured `directory_url` is trusted).
