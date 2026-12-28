# API compatibility

## Endpoints

```text
POST /v1/chat/completions
POST /v1/messages
POST /v1/messages/count_tokens
POST /v1/completions
POST /v1/embeddings
POST /v1/responses
GET  /v1/responses/{id}
POST /v1/responses/{id}/cancel
POST /v1/systemone
GET  /v1/models
```

Other routes, including backend admin endpoints, are not forwarded.
`/v1/models` lists the public models available to the authenticated key.

## Claude Code

Choose a public model from `GET /v1/models` whose backend serves the
Anthropic Messages API and supports tool use. Mellomting forwards native
Messages requests. A backend serving only OpenAI Chat Completions cannot
handle them. For attached models, upgrade both the edge and connector.

[Configure Claude Code](../contrib/README.md#claude-code) with the proxy root URL.
Claude Code appends `/v1/messages` itself.
Mellomting accepts either bearer or `x-api-key` authentication and strips
both credentials before applying the backend's configured bearer token.

Both Messages routes forward `anthropic-version`, `anthropic-beta` and
the literal `?beta=true` query. Tool definitions, tool results and SSE
content blocks pass through. Proxy errors retain the OpenAI error
envelope. See the [Claude Code gateway protocol](https://code.claude.com/docs/en/llm-gateway-protocol).

`POST /v1/messages/count_tokens` requires backend support. It checks model
access and request limits, rejects streaming and charges no tokens.
For generation, Mellomting includes cache reads and writes in input tokens
and counts reads as cache hits. It combines the stream's initial input
counts with the latest cumulative output count from `message_delta`.
A stream ending before that count arrives has unknown usage.

## Codex

[Codex profiles and `codex --oss`](../contrib/README.md#codex) use the same
authenticated provider. The installer reads `GET /v1/models`. Inference
requires a backend that streams `POST /v1/responses` and supports tools.
A model appearing in the list does not guarantee Responses support.

The built-in Ollama and LM Studio providers probe `/v1/models` without a
key. Mellomting returns 401. Use the installed `mellomting-<id>` provider
to send the client key with requests.

## Request fields

Mellomting checks the top-level routing and policy fields: `model`, `stream`,
`stream_options`, `previous_response_id`, and output token limits. Other
fields pass through, including tools, structured output, reasoning parameters,
and server extensions. JSON formatting may change when the body is re-encoded.

The proxy sends the upstream model ID reported by the server or selected
by an explicit `upstream_model` mapping.
Response bodies are relayed without rewriting model names; a backend may
return its own model name.

## Output limits

`policy.max_output_tokens` caps a model's output:

| Endpoint | Request field |
| --- | --- |
| Chat Completions | `max_completion_tokens` or `max_tokens` |
| Completions and Anthropic Messages | `max_tokens` |
| Responses | `max_output_tokens` |

Requests above the cap receive HTTP 400 with code `output_limit_exceeded`.
When no limit is supplied, Mellomting inserts the cap. Lower client limits
are preserved.

`n` (Chat Completions, Completions) and `best_of` (Completions) share the
cap. Completions counts the larger of these per prompt in a batch. A flat
array of token IDs counts as one prompt. An inserted limit is the cap
divided by the total number of candidates. `n` or `best_of` that is not a positive
integer receives HTTP 400 with code `invalid_choice_count`.

## Streaming usage

When accounting or a key's token quota needs usage, Mellomting sets
`stream_options.include_usage: true` on Chat and Completions streams,
overriding an explicit `false`. Other stream options are preserved.

If the client requested usage, its usage chunk is forwarded. Otherwise,
Mellomting reads the final usage-only chunk for accounting and omits it from
the client's stream. These omitted chunks share a separate allowance of one
maximum-size SSE event. Exceeding it ends the stream with
`backend_stream_error` in the request log. Responses streams report usage
directly and need no injected option.

`accounting.ensure_stream_usage: false` disables injection. Missing usage is
recorded as `unknown`, and quota accounting then charges
`accounting.unknown_usage_reservation`. A missing usage report does not
interrupt the response.

## Responses and quotas

Response IDs are tied to the key and backend that created them. Retrieval,
cancellation, and continuations require a matching entry in the proxy's
bounded affinity table. Entries expire and are cleared on restart.

Retrieval and cancellation do not count the response's original usage toward
quota again. They still produce request records.

Token quotas apply even when accounting is disabled, but usage is then held
in memory and quota windows reset on restart.

## Response size

`server.max_response_bytes` (64 MiB by default) limits both buffered
responses and bytes emitted by SSE streams. A stream exceeding it is
terminated; headers already sent to the client cannot be changed, so an error
event ends the stream. The request log records `backend_stream_error`. A stream
the backend breaks off ends the same way.

## Connections before authentication

Every answer given before a key authenticates (`/healthz`, `/readyz`,
`/robots.txt`, `server.root` and authentication refusals) carries
`Connection: close`. A health checker that keeps the connection alive
opens a new one per probe.

## Routing strategies

`weighted-round-robin` and `weighted-least-inflight` are refused: servers
carry no weight. Use `round-robin` and `least-inflight`.

## Session IDs

Session affinity reads `prompt_cache_key` from the body, then the headers
`X-Session-Affinity`, `X-Session-Id`, `Session-Id` and `Agent-Session-Id`
(surveyed 2026-12: opencode, Codex, pi, Goose, Zed;
[SESSION_AFFINITY.md](SESSION_AFFINITY.md)). Claude Code's
`X-Claude-Code-Session-Id` is sent only to Anthropic's API and is not read.

## SystemOne decision endpoint

`POST /v1/systemone` serves a decision model (`type: decision` in the
configuration). The contract below was probed against the Clef-Flash
wrapper on 2026-10-06 with `clef-probe.sh`; no finer wrapper revision is
recorded.

The request is exactly `model`, `state`, and `questions`. Any other
top-level key, including `stream` and `max_tokens`, is rejected with a 400,
so Mellomting forwards the client's body unchanged apart from the `model`
rewrite and refuses `"stream": true` itself. A valid call answers with
`model`, `answers` keyed by question id, and
`usage: {"input_tokens": N, "output_tokens": 0}`; the response is buffered,
never streamed. Every error is a 400 with `{"error": "<string>"}`; the
reason is relayed to the client by default (see `relay_upstream_errors`).

Limits observed on the wrapper: request bodies of 65536 bytes (rejected
with a 400, not a 413) and 4096 input tokens including the question
schema.

Other SystemOne servers accept more than Clef-Flash (the Brev pilot,
2026-11-24): optional `images` and `assets` keys, `state` as a string or
an object, bodies up to 32 MiB, `multipart/form-data` bodies with a
`request` JSON part, and `Content-Encoding: gzip`, `x-gzip` or `zstd`.
Through Mellomting:

- The body must be one uncompressed JSON object, because `model` is read
  from it and checked against the key before anything is forwarded. A
  multipart body is refused with 400 `invalid_json`, and a compressed one
  with 415 `unsupported_media_type`; neither reaches the server. Send
  assets inline in the JSON.
- `server.max_body_bytes` (16 MiB by default) bounds the body, for every
  endpoint; raise it for large images. The server's own limit still
  applies after it.
- Every top-level key other than `model` is forwarded unchanged, so
  `images`, `assets` and any later key pass through. `model` is rewritten
  to the model's `upstream_model`, which defaults to the public name; a
  server that accepts only its own aliases needs it set to one. `model`
  cannot be omitted from the forwarded body.
- `latency_ms`, `id` and other response keys are relayed unchanged. Usage
  is read from `usage.input_tokens`; a response without it is charged
  `accounting.unknown_usage_reservation`.

## Server load reports

`mellomting top` reads these, and nothing else, from each server (PLAN §43.2);
unknown names are ignored, so a renamed series shows as "no metrics" rather
than breaking anything. The allow-list is in `internal/backendmetrics/parse.go`.

- vLLM `/metrics`: `vllm:num_requests_running`, `vllm:num_requests_waiting`,
  `vllm:kv_cache_usage_perc` (older releases: `vllm:gpu_cache_usage_perc`),
  token and preemption counters.
- SGLang `/metrics`, only when started with `--enable-metrics`:
  `sglang:num_running_reqs`, `sglang:num_queue_reqs`, `sglang:token_usage`,
  token counters.
- llama.cpp `/metrics`, only when `llama-server` is started with
  `--metrics` (otherwise a 501): `llamacpp:requests_processing`,
  `llamacpp:requests_deferred`, token counters (cached prompt tokens
  included, as the others count them); `/props` gives the build and
  `total_slots`. It reports no cache use. Its throughput gauges average
  over the time between two reads of the page, so Mellomting's reads every
  5 seconds also shorten them for any other scraper. A router-mode server
  answers `/metrics` only per model and shows "no metrics".
- Ollama has no `/metrics`; `/api/ps` gives loaded models, their VRAM and
  when each unloads. It reports no queue.

## Test coverage

Automated compatibility tests use a simulated OpenAI-compatible backend.
No real-vLLM version is recorded as tested here yet.
