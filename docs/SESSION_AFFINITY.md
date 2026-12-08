# Session affinity

Inference engines keep their prefix cache per replica. An agentic client
re-sends the whole growing conversation on every turn, so a turn that
reaches a different replica from the last one recomputes the prefix. On
one vLLM replica in the Brev pilot (2026-11-16) 74% of prompt tokens were
cache hits; with N replicas and no affinity about (N−1)/N of follow-up
turns miss.

## What is placed

A generative request (chat completions, completions, Responses) to a
`least-inflight` model with two or more eligible replicas is placed by its
session ID, when it has one. Attached models are always `least-inflight`.
`round-robin` and `single` keep their order: the operator chose them.

A Responses request with `previous_response_id` is pinned to the replica
that holds the response (PLAN §21); the session plays no part.

## The session ID

The first of these that is present, read from the client's request:

1. the body's `prompt_cache_key`, if it is a non-empty string;
2. the headers `X-Session-Affinity`, `X-Session-Id`, `Session-Id`,
   `Agent-Session-Id`, in that order.

There is no common standard. `prompt_cache_key` is OpenAI's field and is
sent by Codex, pi (Responses) and Zed; opencode sends `X-Session-Affinity`
and `X-Session-Id`, Codex `session-id`, Goose `agent-session-id`. A value
longer than 256 bytes is no session. The value is never logged, and it is
scoped by API key: two keys sending the same ID are two sessions.

## Placement

The proxy derives a session digest, `HMAC(k, key ID ‖ 0 ‖ session ID)`,
where `k = HMAC(pepper, "session-affinity-v1")`: stable across restarts,
and not computable without the pepper. Replicas are ranked by rendezvous
hashing of the digest with each replica's identity. The request goes to
the first in that order with a free admission slot: `home` when that is
the first, `spill` otherwise. With every slot taken it falls back to
least-inflight.

Rendezvous hashing keeps the effect of a change small: a replica that
leaves moves only its own sessions, and one that joins takes a share
without moving sessions between the others. A replica in cooldown, or
already tried by a retry, is skipped like a full one.

A configured replica's identity is its server name. An attached connector's is
its instance ID, so its sessions survive a reattach: the connector keeps a
random seed in its state directory (`connector-instance`) and sends
`hex(sha256(seed ‖ 0 ‖ server URL)[:16])` as `Mellomting-Instance` when it
attaches. A connector without a seed, or with an invalid ID, is placed by its
attachment name and loses its sessions when it reconnects.

The request log's `affinity` field is `home`, `spill`, or empty when the
request was not placed by session.

## Connectors with several servers

A connector relays one local server per attachment, so the edge places each.
To let a future connector that spreads one attachment over several servers do
the same, the edge sends attached connectors `Mellomting-Affinity`: a token
equal for the requests of one session, derived from the digest, and
revealing neither the session ID nor the key. The connector strips it before
its server; a configured server never receives it.

## Limits

- Placement does not weigh capacity: replicas of unequal size receive about
  equal shares of sessions, and spill when the smaller fills.
- A replica that fails enters cooldown, its sessions move to their second
  choice, and they move back when it recovers: two cache misses per
  session.
- The raw `prompt_cache_key` stays in the body the backend receives, as
  other request fields do. The session headers are read only by the proxy:
  client headers are not forwarded.
- `routing.session_affinity: false` turns placement off.

## How to measure

vLLM exposes `vllm:prefix_cache_queries_total` and
`vllm:prefix_cache_hits_total` per replica, llama.cpp
`llamacpp:prompt_tokens_cached_total`. Compare the hit rate with one
replica against N replicas under the same client load.
