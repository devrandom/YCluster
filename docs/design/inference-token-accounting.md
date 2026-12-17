# Token accounting in the inference gateway

## Status

**Implemented.** `local-ai-proxy` captures backend-reported token usage
for authoritative accounting, the storage-host collectors persist it
idempotently, and `/admin/model-usage` plus Prometheus expose totals and
coverage. This design keeps vLLM and SGLang generation requests
authoritative; llama.cpp, exo, and other backends get best-effort
extraction only.

## Problem

The gateway is the only component that knows both the authenticated
caller and the backend that served a request, so it is the natural
accounting boundary. Before this change it recorded no token counts. The existing model
usage pipeline (`collect-model-stats.py` → `usage_stats.model_usage` →
`/admin/model-usage`) records request count, duration, and response bytes
only.

Those proxies are not usage:

- response bytes depend on JSON escaping, SSE framing, and reasoning
  output, not on generated tokens;
- duration depends on queueing, concurrency, and prompt length, not on
  tokens;
- neither distinguishes prefill from decode, cached from uncached prompt
  tokens, or reasoning from visible output;
- a failed or aborted backend attempt and the committed request are not
  distinguishable.

Backend Prometheus metrics (`vllm:*`, `sglang_*`) already measure engine
work, but they are aggregate per backend: they cannot be attributed to a
gateway user or model alias, and they include direct/loopback traffic.
They are useful for cross-checking, not for per-user accounting.

## Baseline before this change

- `local-ai-proxy` buffers JSON/multipart request bodies in
  `ModelRouter.Route` to read `model`, `stream`, and the affinity key
  (`local-ai-proxy/router.go`). Multipart uploads (document parsing/OCR,
  audio) are buffered raw and only the small `model` form field is
  scanned; the original multipart bytes are replayed verbatim. The proxy
  forwards request and response bodies verbatim.
- `Handler.tryOnce` commits one upstream attempt to the client and
  streams the body raw through `streamBody`
  (`local-ai-proxy/handler.go`, `local-ai-proxy/handler_response.go`).
  Earlier attempts may be retried on transport errors and 404/429/5xx.
- `LoggingMiddleware` writes one `msg=request` JSON line per request
  with method, path, status, duration, bytes, user, groups, and routed
  model (`local-ai-proxy/middleware.go`). It does not assign a unique
  event ID or inspect the response body.
- `collect-model-stats.py` reads that request log from journald on the
  storage leader and adds counts/durations/bytes into five-minute rows in
  `usage_stats.model_usage` keyed by `(period_start, period_end,
  user_id, model)`.
- The gateway runs behind nginx `auth_request`, which injects the trusted
  `X-User-Id` and `X-User-Groups` headers. It does not currently receive
  the API-key ID.

## Goals

- Record authoritative prompt/input and completion/output token counts
  for vLLM and SGLang generation requests, for streaming and
  non-streaming clients.
- Preserve the client contract: no new streaming chunks when the client
  did not ask for usage, no reserialization of content/choices, no change
  to status, headers, errors, or cancellation.
- Attribute tokens to the caller, gateway model name, serving backend,
  and time bucket, with a stable per-request event ID for idempotent
  ingestion.
- Make gaps explicit. Missing or incomplete backend usage is recorded as
  missing with a reason; it is never silently merged with authoritative
  totals.
- Expose token counts in the admin usage view and bounded-cardinality
  Prometheus counters, without putting user IDs in metric labels.

## Non-goals

- Gateway-side tokenization or token estimation as an authoritative
  source. Token counts are model/tokenizer/template-specific, multimodal
  placeholders and tool calls make naive counting wrong, and the gateway
  does not own the tokenizer.
- Quota enforcement or billing. This design produces the data those
  features need, but does not decide pricing, free tiers, or how aborted
  requests are charged.
- Storing prompt text, completion text, token IDs, logprobs, or other
  user content in accounting records.
- Exact accounting for client-aborted generations. The gateway keeps its
  existing priority: cancel upstream on client disconnect rather than
  hold GPU work open waiting for a final usage chunk.
- Full guarantees for llama.cpp, exo, embeddings, or other backends.
  Generic usage extraction applies when they return it; only vLLM and
  SGLang get stream-option injection and full expectations.

## Accounting model

### Token categories

Use normalized names in accounting records and database rows, mapping
from the OpenAI-compatible response shapes:

| Normalized field | Chat Completions / Completions | Responses | Meaning |
|---|---|---|---|
| `input_tokens` | `usage.prompt_tokens` | `usage.input_tokens` | Total prompt/input tokens accepted by the backend, including cached prefix tokens and multimodal placeholders. |
| `cached_input_tokens` | `usage.prompt_tokens_details.cached_tokens` | `usage.input_tokens_details.cached_tokens` | Subset of input tokens served from the engine's prefix cache. `NULL` if not reported, `0` only if reported as zero. |
| `output_tokens` | `usage.completion_tokens` | `usage.output_tokens` | Total generated tokens across all choices, including reasoning and tool-call tokens. |
| `reasoning_output_tokens` | `usage.completion_tokens_details.reasoning_tokens` (fall back to top-level `reasoning_tokens` if a backend uses it) | `usage.output_tokens_details.reasoning_tokens` | Optional subset of `output_tokens` spent on reasoning. `NULL` if not reported. |
| `total_tokens` | `usage.total_tokens` | `usage.total_tokens` | Preferred backend-reported total; verify against input + output when all are present. |

`uncached_input_tokens` is `input_tokens - cached_input_tokens` when
both are known. Do not store or report `0` cached tokens for a backend
that omitted the details object: a missing `prompt_tokens_details` is
unknown, not a 0% cache hit rate.

For `n > 1`, trust the backend's final usage object. In the standard
OpenAI-compatible shape the prompt is counted once and completion tokens
are summed across choices; summing per-chunk or per-choice deltas would
double-count.

### Authoritative, missing, and estimated

Every token-eligible request has exactly one of these sources:

- `backend` — a valid `usage` object parsed from a committed 2xx
  response. This is the only source that contributes to token totals.
- `missing` — the request was dispatched to a backend but no valid usage
  was obtained. A `missing_reason` explains why (for example
  `client_disconnected`, `upstream_error`, `no_usage_chunk`,
  `parse_error`, or `unsupported_endpoint`).

The schema reserves room for a future `estimated` source with an
explicit method, but v1 does not emit estimates. `bytes_out`, duration,
and (optionally) the number of observed SSE content events remain
available as diagnostics; they are not token counts.

### What counts as an accounted request

Only requests dispatched to a generation backend are in the token
accounting denominator. Route failures, ACL denials, full concurrency
queues, and requests rejected before any upstream attempt keep their
existing request-count behavior but are not counted as missing usage.
Requests for `/v1/models`, `/healthz`, `/v1/tokenize`, and
`/v1/detokenize` are not generation usage.

Multipart/form endpoints (document parsing/OCR at `/v1/file_parse`,
audio transcription at `/v1/audio/...`) are not token-eligible under
this design. They keep being counted for requests, duration, and bytes
like any other routed request, but they are stored as
`usage_source=not_applicable` rather than as missing token usage. OCR
containers may do VLM work internally but do not expose an OpenAI token
usage contract; if a backend later does, it gets an explicit extractor.

An eligible request that is rejected by the upstream (4xx/5xx with no
usage) is still recorded as an attempt; completion/input tokens are
missing. If an attempt is retried on another backend, the client request
has one accounting event, an `attempts` count, and token usage for the
committed attempt. Failed attempts generally return no usage; if a
future backend does return usage on an uncommitted response, record it
as a separate attempt-level event rather than mixing it into the
committed request's totals.

## Gateway capture design

### Backend identification

The health checker already parses `/v1/models` and inspects
`owned_by` (to detect exo). Extend the backend health record with a
`kind` value (`vllm`, `sglang`, `exo`, `llamacpp`, `unknown`) from the
same payload, with an optional `backend_kinds` override map (keyed by
backend URL) in the proxy YAML config for forks that report an
unexpected owner. Only `vllm` and `sglang` get the stream-option
injection described below; every backend gets generic usage extraction
when a response includes it.

Capabilities are also observed per response, not assumed. If a backend
omits `cached_input_tokens` or `reasoning_output_tokens`, those fields
are `NULL`. This keeps older images and forks from being misreported.

### Request-body instrumentation

For JSON POSTs to `/v1/chat/completions` and `/v1/completions` where
`stream` is true and the target backend is vLLM or SGLang:

1. Parse the already-buffered `RouteResult.Body` as a top-level JSON
   object using `json.RawMessage` for unknown fields so values are not
   reflowed or lost.
2. Record whether the client set `stream_options.include_usage: true`.
3. If it did not, set `stream_options.include_usage = true` in an
   instrumented copy of the body. Preserve any other
   `stream_options` fields; handle absent and `null` values. If the body
   is not an object or `stream_options` is not an object, do not inject
   and record the request as not instrumentable.
4. Each retry attempt chooses either the original body or the
   instrumented body according to that backend's kind/capability; a
   model fanned out to vLLM and llama.cpp can therefore use injection
   only on the vLLM attempt.

Do not inject for non-streaming requests, `/v1/responses` (which has no
`stream_options`), multipart requests, or unknown backends. Injection is
bounded by the existing JSON body cap (128 MiB by default); avoid
retaining extra copies beyond the in-flight attempt.

If an injected request returns a 4xx validation error before any
response bytes are committed, retry the same backend once with the
original body and remember that the backend rejects injected usage
(until the next health check or a TTL expires). This prevents an
unsupported backend version from turning a working request into a 400.

### Multipart, form, and non-JSON requests

Multipart uploads (OCR/document parsing, audio) are binary-bearing
requests and must not be parsed, re-encoded, or copied by the
accounting path. Gate request instrumentation on request metadata
before touching any body:

- Parse `Content-Type` with `mime.ParseMediaType` (handles parameters
  such as `multipart/form-data; boundary=...` and
  `application/json; charset=utf-8`). Never use substring matching.
- Request-body JSON parsing and `stream_options` injection happen only
  when the media type is JSON (`application/json` or a `+json` type),
  the method/path is an eligible generation endpoint, `route.Stream` is
  true, and the backend kind is vLLM/SGLang. `multipart/*`,
  `application/x-www-form-urlencoded`, and unknown/missing content types
  are never treated as JSON.
- Preserve `route.Body` exactly for multipart requests. Do not rebuild
  multipart bodies, change their `Content-Type` boundary or
  `Content-Length`, inspect file parts, or hold a second copy for
  accounting. Only the existing capped `model` form-field scan may read
  a part (4096-byte limit); uploaded files remain opaque bytes.
- If request metadata is malformed, skip instrumentation and forward the
  request the same way the non-accounting proxy would. Accounting never
  turns a request into a different error.

Response handling has the same content-type boundary:

- For multipart/non-generation requests, default to raw passthrough with
  no response parser. `/v1/file_parse` may return JSON or a binary ZIP
  (`application/zip`); ZIPs and other binary bodies must be forwarded
  byte-for-byte and never fed to a JSON/SSE decoder.
- Only install the JSON usage scanner when the response
  `Content-Type` is JSON (for a non-SSE response) or uses the SSE
  `text/event-stream` media type (for a stream). Otherwise forward raw
  bytes, skip parsing, and mark the request `usage_source=not_applicable`
  when it was not token-eligible.
- When parsing is enabled, read only the response's top-level `usage`
  object (or the SSE event's top-level/terminal `response.usage`).
  Never search nested result fields or document text for a literal
  `usage` key: OCR/Markdown content and model output can contain
  arbitrary JSON-like text.
- The SSE event tap and one-event buffer apply only to
  `text/event-stream`; binary and non-streaming responses go straight
  through `streamBody`/the existing copy path, preserving flushing and
  cancellation behavior.

### Non-streaming responses

Tap the upstream body while forwarding it to the client. A bounded JSON
scanner extracts only the top-level `usage` object; it must not buffer
the whole completion. Forward every byte, status, and header unchanged
(the response already has whatever usage the backend chose to return).

For `/v1/responses`, the non-streaming response likewise has a top-level
`usage` object. Other `/v1/*` JSON endpoints (embeddings, tokenizer, and
document parsing) keep request/duration/bytes accounting but are not
token-eligible in v1. The generic extraction above applies to llama.cpp,
exo, and other backends serving the same generation endpoints.

### Streaming responses

vLLM and SGLang follow the OpenAI Chat Completions streaming convention:
they only emit token usage when `stream_options.include_usage` is true,
as an extra terminal SSE chunk with `choices: []` (or absent/null) and a
`usage` object, followed by `data: [DONE]`. Do not rely on that shape
blindly: parse SSE framing correctly (multi-line `data:` fields, blank
line event terminators, CRLF, comments/keepalives, events split across
reads) and accept `choices: null` or absent.

The response tap must:

1. Forward normal SSE events as they arrive, without buffering the full
   response. Buffer at most one event (bounded, e.g. 1 MiB) so the event
   can be classified before writing it. If an event exceeds the cap,
   forward it unchanged and stop trying to parse or suppress events for
   that stream (usage is recorded as missing if no earlier/valid usage
   was seen).
2. Record `usage` from any SSE event that carries one. If a backend
   sends cumulative usage on several events, keep the latest valid
   object; never sum usage snapshots.
3. If the client did **not** ask for usage and the gateway injected
   `include_usage`, suppress only the synthetic usage-only chunk
   (non-null `usage` and empty/absent `choices`). Forward `[DONE]` and
   every content chunk unchanged. A chunk that also contains content or
   a choice is never suppressed.
4. If the client did ask for usage, forward the terminal usage chunk
   unchanged.
5. For `/v1/responses` streams, extract usage from the terminal
   `response.completed` event's `response.usage` without altering the
   event. Do not inject stream options for Responses.

For instrumented upstream requests, send `Accept-Encoding: identity` (or
otherwise guarantee the parser sees uncompressed SSE/JSON). If a
backend still returns a compressed or non-JSON response, do not fail
the request: forward it unchanged and mark usage missing with a parse
reason.

### Cancellation, truncation, retries, and parse failures

- **Client disconnect:** the existing context cancellation aborts the
  upstream request/stream. There is no final usage response/chunk; record
  `missing_reason: client_disconnected`. Keep cancellation immediate.
- **Upstream stream error / premature EOF:** forward what was received
  as today (or the existing error path), mark `upstream_error` or
  `no_usage_chunk`, and do not fabricate tokens.
- **Retryable upstream status / transport error before commit:** the
  normal retry loop continues. Count the attempt; the eventual committed
  response supplies usage for the request.
- **Malformed usage or SSE JSON:** never let accounting break a client
  request or panic the proxy. Ignore the bad field/event, record
  `parse_error` if no valid usage follows, and increment a metric.
- **Stream ends without a usage chunk:** if the stream otherwise
  completed, mark `no_usage_chunk`.

Validate parsed token counts as non-negative integers. If both
components and `total_tokens` are present and disagree, preserve the
reported component counts and store the reported total separately; do
not rewrite one component to force them to match. Treat the mismatch as
a diagnostic (metric/log) and have aggregate queries sum the component
counts.

A backend usage object is authoritative only when both core components
(`input_tokens` and `output_tokens`) are valid non-negative integers;
`cached_input_tokens`, `reasoning_output_tokens`, and `total_tokens` remain
`null` when not reported and are never synthesized. Usage seen before a
client disconnect or truncated stream is recorded as missing rather than
promoted to reported totals.

### Request log record

Add a gateway-generated random `request_id` (128-bit hex/UUID) to
`reqInfo` and the `msg=request` log line. The ID is the idempotency key
for ingestion and must not be taken from a client header. Add an
optional `token_accounting` object:

```json
{
  "msg": "request",
  "request_id": "5f1a...",
  "time": "<RFC3339>",
  "user": "<X-User-Id>",
  "model": "<gateway model name>",
  "backend": "http://<backend>",
  "backend_kind": "vllm",
  "endpoint": "/v1/chat/completions",
  "stream": true,
  "status": 200,
  "outcome": "completed",
  "attempts": 1,
  "duration_ms": 1234,
  "bytes_out": 5678,
  "token_accounting": {
    "version": 1,
    "eligible": true,
    "source": "backend",
    "missing_reason": null,
    "input_tokens": 1000,
    "cached_input_tokens": 800,
    "output_tokens": 120,
    "reasoning_output_tokens": 40,
    "total_tokens": 1120
  }
}
```

Use JSON `null` (not omitted or 0) for unknown token subsets. When an
eligible request has no valid usage, set `"source": "missing"` with a
`missing_reason` and null token counts. Older log lines without
`request_id` remain readable by the collector as legacy request/duration/
bytes events and are excluded from token-coverage denominators.

`outcome` is a small enum (`completed`, `client_disconnected`,
`upstream_error`, `rejected`) so ingestion never parses free text.
Requests that were never dispatched omit `token_accounting`; ingestion
derives `eligible=false` when `token_accounting` is absent or its
`eligible` field is false.

The logical client endpoint (for example `/v1/chat/completions`) is
recorded before path rewrites such as `/v1/tokenize` → `/tokenize`.

### Prometheus metrics

Add counters with bounded labels (`model`, `backend`, `backend_kind`,
and a bounded result/reason label). Do not add `user` or `user_groups`
labels: that would create unbounded series and conflict with the usage
retention policy.

- `local_ai_proxy_input_tokens_total{model,backend,backend_kind}`
- `local_ai_proxy_cached_input_tokens_total{model,backend,backend_kind}`
  (increment only when the backend reports cached tokens)
- `local_ai_proxy_output_tokens_total{model,backend,backend_kind}`
- `local_ai_proxy_reasoning_output_tokens_total{model,backend,backend_kind}`
  (increment only when reported)
- `local_ai_proxy_usage_requests_total{model,backend,backend_kind,result}`
  with `result="reported"` or `"missing"`
- `local_ai_proxy_usage_missing_total{model,backend,backend_kind,reason}`

Token counters increment once per authoritative completed request. They
are independent of the journal collector and give a live signal that
instrumentation is working. Alert on a sustained missing-usage ratio for
vLLM/SGLang backends, separately from normal client disconnects if that
reason becomes noisy.

## Storage and ingestion

### Raw request events

Add an `inference_usage_events` table in `usage_stats` as the raw,
per-request ledger. Store every new-format request line that has a
routed model (`request_id`), including requests that never reached a
generation backend, so request/duration/bytes aggregates are replay-safe
too. Minimum columns:

```sql
CREATE TABLE inference_usage_events (
    request_id TEXT PRIMARY KEY,
    ts TIMESTAMPTZ NOT NULL,
    user_id TEXT NOT NULL,
    model TEXT NOT NULL,
    backend TEXT,
    backend_kind TEXT,
    endpoint TEXT,
    stream BOOLEAN NOT NULL DEFAULT FALSE,
    status INT,
    outcome TEXT,
    eligible BOOLEAN NOT NULL DEFAULT FALSE,
    attempts INT NOT NULL DEFAULT 1,
    duration_ms BIGINT NOT NULL DEFAULT 0,
    bytes_out BIGINT NOT NULL DEFAULT 0,
    usage_source TEXT NOT NULL,              -- backend | missing | not_applicable
    missing_reason TEXT,
    input_tokens BIGINT,
    cached_input_tokens BIGINT,
    output_tokens BIGINT,
    reasoning_output_tokens BIGINT,
    total_tokens BIGINT,
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
```

Null token columns carry the reported-versus-unknown distinction.
`eligible` marks dispatched generation requests; rejected/acl/queue
failures are stored with `eligible=false`, `usage_source=not_applicable`,
and null token columns. Index by `ts` and `(user_id, ts)`. The table
contains no prompts or completions. Its retention can be shorter than
the aggregate table and should follow the user-data retention policy.

### Aggregate compatibility

Extend the existing `model_usage` table rather than replacing the admin
surface. Keep `request_count`, `total_duration_ms`, and
`total_bytes_out` with their current meanings, and add token aggregates
plus coverage counters:

- `accounting_requests` — eligible dispatched generation requests seen
  with the new record format
- `request_count`, `total_duration_ms`, `total_bytes_out` — updated for
  every new-format request line with a routed model (legacy rows keep
  their existing meaning)
- `usage_reported_requests` and `usage_missing_requests`
- `input_tokens`, `output_tokens`
- `cached_input_tokens` and `cached_input_reported_requests`
- `reasoning_output_tokens` and `reasoning_reported_requests`
- `retry_attempts` — sum of `attempts - 1`

Token sums include only reported values. Coverage is
`usage_reported_requests / accounting_requests`; cached percentage is
shown only when `cached_input_reported_requests > 0`. This avoids
presenting missing backend detail as a real zero.

### Collector: idempotent, per-host ingestion

Replace the collector's additive, timestamp-cursor-only aggregation for
new records with an idempotent transaction:

1. Read the local `local-ai-proxy` journal since this host's cursor.
2. Parse new-format request lines (`request_id`; `token_accounting` is
   present for eligible generation requests).
3. `INSERT ... INTO inference_usage_events ... ON CONFLICT (request_id)
   DO NOTHING RETURNING ...`.
4. For only the newly inserted rows, update the affected
   `model_usage` buckets in the same transaction (request/duration/bytes
   for every row; token and coverage columns for `eligible` rows).
5. Commit, then advance the per-host cursor in etcd.

Re-reading new-format journal lines after a crash or timer overlap is
safe: conflicting rows do not increment aggregates again. Legacy lines
without `request_id` continue through the old additive path for backward
compatibility, so they remain best-effort if a run replays; they do not
count toward token coverage.

Run the collector timer on every storage node that can serve
`local-ai-proxy`, with a cursor key scoped by hostname (for example
`/cluster/stats/model_usage/last_processed_log_time/<host>`) and write
to the shared `usage_stats` database through the storage VIP. Before this
change, the collector only did work on the storage leader and read its local
journal; a leader failover during the 30-second window would strand the
old leader's final records. Per-host collection drains those records
when the database is reachable again. If all traffic is normally on the
VIP leader, this is mostly a failover/rollout safety measure.

### Admin surface

Update `/admin/model-usage/data` and the model-usage page to include:

- input tokens, cached input tokens (with reported share),
- output tokens and reasoning tokens where reported,
- request coverage (reported vs missing), and
- existing request count, average duration, and bytes.

Keep the endpoint admin-only. Return the same fields in the existing
data response. Do not show tokens as zero when the only available rows
are legacy rows or missing usage; show coverage alongside totals.

## Backend-specific notes

### vLLM

- Non-streaming and streaming responses provide `usage.prompt_tokens`,
  `usage.completion_tokens`, and `usage.total_tokens` when successful.
- Streaming usage requires `stream_options.include_usage: true`.
- `prompt_tokens_details.cached_tokens` is populated only when prefix
  caching is active and the running version supports/reports prompt
  details (some versions require `--enable-prompt-tokens-details`).
- `completion_tokens_details.reasoning_tokens` is not populated in every
  version/mode. Record `NULL` when absent rather than assuming zero.
- Speculative decoding draft tokens and aborted prefill are engine
  compute not represented in API usage; do not infer them from token
  counts.

### SGLang

- Non-streaming and streaming responses provide the OpenAI usage shape.
  Streaming usage requires `stream_options.include_usage: true`.
- `cached_tokens` under `prompt_tokens_details` is reported when the
  server is started with `--enable-cache-report`; without it the details
  are absent and must be recorded as unknown.
- SGLang may report `reasoning_tokens` in both `completion_tokens_details`
  and a compatibility top-level field. Prefer `completion_tokens_details`
  and fall back to the top-level field.

### Other backends

llama.cpp, exo, and other OpenAI-compatible backends get generic
extraction of an existing usage object from JSON responses and terminal
SSE usage chunks, with the same event record and missing classification.
Do not inject stream options or make guarantees about cached/reasoning
details until a backend has been verified. A future backend-specific
adapter should slot into the same extraction interface.

## Validation and reconciliation

Unit tests in `local-ai-proxy` should cover:

- multipart OCR/file-parse requests with arbitrary binary file bytes
  (NUL bytes, invalid UTF-8, boundary-like bytes, content that looks
  like JSON) forwarded byte-for-byte: the upstream receives identical
  body bytes and headers, `model` routing still works, accounting is
  `not_applicable`, and the proxy neither crashes nor rewrites the body;
- binary (`application/zip`, `application/octet-stream`), missing, and
  malformed `Content-Type` responses pass through unchanged without
  JSON/SSE parsing;
- non-streaming JSON with full, partial, missing, malformed, and huge
  usage payloads; newline/encoding edge cases;
- SSE framing split at arbitrary byte boundaries, CRLF, multi-line data,
  comments, missing `[DONE]`, and synthetic usage chunks with
  `choices: []`/`null`;
- client requesting usage vs not: exactly one extra terminal chunk is
  suppressed when injected, content bytes are unchanged, and `[DONE]`
  remains;
- client disconnect during a stream (request completes without blocking
  cancellation, usage recorded missing with reason);
- retry across backends: one committed usage, accurate attempt count;
- injected request rejected with 400: fallback to the original body
  succeeds and capability is remembered;
- `n > 1` usage is not multiplied, and cached/reasoning absent values
  remain null through log parsing and SQL aggregation;
- collector replay/idempotency: re-processing the same journal range
  does not change any aggregate.

Live compatibility checks against the pinned vLLM and SGLang images:

- a non-streaming and a streaming request where the client requests
  usage, comparing the gateway record with the response's final usage;
- a streaming request without usage requested, confirming the client
  sees no extra chunk and the gateway still records usage;
- a repeated-prefix request confirming `cached_tokens` is reported when
  the server flags enable it, and marked missing otherwise;
- a reasoning-model request confirming the reasoning field behavior and
  that absent is not converted to zero;
- a client cancellation confirming upstream cancellation still happens
  and the event is counted as missing.

Cross-check gateway Prometheus token counters against engine counters
for a quiet backend/time window where all traffic goes through the
gateway:

- vLLM `prompt_tokens_total` (includes cached) against input tokens and
  `generation_tokens_total` against output tokens; where available,
  `request_prefill_kv_computed_tokens_sum` against uncached input;
- SGLang `generation_tokens_total` and, where exposed,
  `uncached_prompt_tokens_histogram_sum`.

Expected differences come from direct/loopback probes, aborted streams,
retried failed attempts, and speculative decode. A large persistent gap
on a backend with no direct traffic is a signal that usage capture or
parsing is broken; it is not used to adjust per-user totals.

## Rollout

1. **Instrument only.** Add backend kind, request IDs, response taps,
   stream-option injection/suppression, `token_accounting` log fields,
   and Prometheus counters. Existing collectors ignore the new fields.
   Validate against the pinned vLLM/SGLang backends and confirm no
   client-visible streaming change.
2. **Persist idempotently.** Add `inference_usage_events`, extend
   `model_usage`, switch new-format ingestion to the deduplicated
   insert/update transaction, and run collectors per host with scoped
   cursors. Existing rows keep working with zero token coverage.
3. **Surface usage.** Extend `/admin/model-usage` and its data response
   with token and coverage columns; add missing-usage and reconciliation
   dashboards/alerts.
4. **Tune backend detail flags.** Audit which vLLM/SGLang images need
   prompt-detail/cache-report flags and enable them only as separate,
   approved backend configuration changes. Cached and reasoning fields
   are optional throughout; the accounting path must work without them.

Quota/billing enforcement is a separate follow-up that consumes these
records after retention, abort-accounting, and pricing policy are
decided.

## Alternatives considered

- **Gateway tokenizer / heuristics.** Rejected as authoritative: model
  templates, multimodal placeholders, tool calls, and special tokens
  differ per model, and it adds CPU/latency for a number the engine
  already knows.
- **Count SSE chunks or response bytes.** Rejected: chunks can contain
  multiple tokens or no token, reasoning/tool calls change shape, and
  prompt tokens are not inferable.
- **Use backend Prometheus counters.** Rejected for attribution: they
  have no user identity and include direct traffic. Retained for
  reconciliation.
- **Buffer the whole response to read `usage`.** Rejected: breaks
  streaming latency and memory bounds; the tap only buffers one SSE
  event and parses the usage object.
- **Run JSON body/response middleware on every `/v1/*` request.**
  Rejected: OCR/document parsing and audio use multipart form uploads
  with binary files, and document extraction can return a ZIP. Parsing
  or re-encoding those bodies risks corruption, crashes, and extra
  memory; accounting must be gated on endpoint and media type.
- **Forward the injected usage chunk to all clients.** Rejected: clients
  that did not request `include_usage` often assume every chunk has
  `choices[0]`; adding a chunk changes their behavior.
- **Write to PostgreSQL directly from the proxy.** Rejected: couples
  inference availability to the usage database and adds database
  credentials/dependencies to the hot path. The journal event plus
  idempotent collector keeps the proxy decoupled.
- **Keep the existing additive timestamp-cursor collector for tokens.**
  Rejected: overlapping `journalctl -S` reads can double-count, and
  token totals must be replay-safe.

## Open questions

- Retention period for raw `inference_usage_events` versus aggregate
  `model_usage` rows; tie this to the user-data retention policy.
- Whether the gateway should later receive an API-key ID from the auth
  sidecar so usage can be attributed per key, not only per user. The
  current header only carries the user identity.
- Policy for billing or quota treatment of client-aborted streams and
  failed/retried attempts. The accounting data marks them explicitly;
  whether to charge them is not decided here.
- Whether the admin page needs a backend breakdown in addition to the
  raw-event/Prometheus views; the current aggregate key is user/model/
  day.

## Related

- `docs/operations/inference.md` — gateway routing, auth, models.
- `docs/local-ai-proxy.md` — proxy architecture and cancellation model.
- `docs/inference/prefill-decode-fairness.md` — why prompt tokens and
  prefill compute are not interchangeable.
- `todo/security/user-data-retention-lifecycle.md` — retention for
  per-user usage records and logs.
