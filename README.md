# loki-gateway

## Structure

```text
.
├── cmd/loki-gateway/main.go
├── config/service.yaml
├── .env.example
└── go.mod
```

## Quick Start

1. Export env vars from `.env.example`.
2. Start local dependencies (for example, Redis on `127.0.0.1:6379`).
3. Run:

```bash
make run
```

## Make Targets

```bash
make run    # run service
make test   # run unit tests
make build  # build binary to ./bin/loki-gateway
```

## Loki Endpoints

- `POST /loki/api/v1/push`
- `GET /loki/api/v1/query`
- `GET /loki/api/v1/query_range`
- `GET /loki/api/v1/labels`
- `GET /loki/api/v1/label/{name}/values`

## Webhook fan-out (V2Fly access logs to MU Server)

Nodes keep writing V2Fly access logs to stdout and the existing Loki routing is
unchanged. With `webhook.enabled: true` the gateway additionally selects
streams by exact label match (each label may allow several values, see below) and delivers them to the MU Server, which owns
parsing, node/user attribution and ClickHouse writes.

```yaml
webhook:
  enabled: true
  url: "https://mu-api.example.com/internal/v1/loki/v2fly"
  bearer_token_env: "MU_ACCESS_WEBHOOK_TOKEN"   # token comes from the environment
  match:                                         # all keys must match (AND)
    service: "v2ray"                             # example; use the real push labels
  node_label: "node_id"                          # example; label that maps to a MU node
  timeout_ms: 5000
  workers: 1                                     # concurrent deliveries, 1..64 (default 1)
  queue:
    path: "/var/lib/loki-gateway/webhook.db"     # persistent volume, single instance
    max_pending_bytes: 268435456
```

`workers` sets how many batches are delivered concurrently. Delivery is one
request per batch over a cross-network HTTPS round trip, so a single worker caps
throughput at roughly `1 / latency` batches per second; raise it (for example
`8`-`16`) when the queue backlog grows or `event_time` lags `received_at`. Each
batch is lent to exactly one worker at a time and keeps its own
`Idempotency-Key`, backoff and `Retry-After`, so a failing batch never holds up
the others. Because the receiver dedupes by `Idempotency-Key`, batches are no
longer delivered in strict queue order when `workers > 1`. The default `1`
behaves exactly as before; the value must be between 1 and 64, anything else
fails startup with a clear error. The queue file format is unchanged, so an
existing backlog is drained by the new workers after a plain restart. The HTTP
keep-alive pool is sized to `workers`.

Omitting `webhook` or setting `enabled: false` keeps today's behaviour exactly;
no token or queue file is needed. The example labels are not production
defaults: confirm them against a real (redacted) node push before enabling.

### Matching several values per label

Each `match` entry is either a single string (exact match, the original form)
or a list of strings; the label matches when its value equals **any** list
entry. Different keys are still combined with AND. This lets one webhook cover
several log sources, e.g. MU node V2Ray and Trojan containers (the Trojan
container's `compose_service` label is spelled both `trojan` and `trajon` in
the field):

```yaml
webhook:
  match:
    type: mu
    source: stdout
    compose_service: [v2ray, trojan, trajon]   # any of these values
  node_label: "nodes"
```

A single string and a one-element list are equivalent. An empty list
(`compose_service: []`) or a value that is neither a string nor a list of
strings (e.g. a mapping) is a configuration error. Matched streams are
forwarded with their original Loki labels unchanged (`compose_service`,
`nodes`, ...), so the receiver can tell the source and protocol apart.

### Request contract

`POST <webhook.url>` with `Content-Type: application/json`,
`Authorization: Bearer <token>` and `Idempotency-Key: <delivery id>`. The body
is Loki JSON push shape, one batch per inbound push containing every matched
stream that can be mapped to a node (possibly several nodes). A matching stream
whose `node_label` is missing or empty is **left out** of the batch so it cannot
get the whole batch rejected; it is counted in
`webhook_streams_missing_node_label_total` and still reaches Loki through the
normal routing of the original push:

```json
{"streams":[{"stream":{"service":"v2ray","node_id":"n1"},"values":[["1700000000123456789","<log line>"]]}]}
```

Labels, nanosecond timestamps and lines are passed through unchanged (a third
structured-metadata element is kept when present). The receiver must persist
the whole batch before answering `2xx`, and must answer `2xx` for a delivery ID
it has already applied. The gateway assigns the ID when the batch is first
queued and reuses it for every retry, including after a restart. Idempotency
covers webhook redelivery only: if the log collector re-sends the same data as a
new push, the gateway cannot recognise it.

### Inbound encodings

Webhook selection understands Loki JSON (optionally gzip) and the
Snappy-compressed protobuf sent by Promtail / Grafana Alloy
(`Content-Type: application/x-protobuf`), which is converted to the JSON above.
Loki forwarding is not affected by this: bodies are routed exactly as before
(including the raw default-target fallback for non-JSON bodies). A body the
webhook path cannot decode (unsupported `Content-Encoding`, corrupt data) is
logged and counted in `webhook_decode_errors_total{reason}` and is not
evaluated for webhook delivery.

A gzip/Snappy body that expands beyond 128 MiB is different: the gateway cannot
tell whether it holds webhook streams, so it answers `413` **before** anything
is forwarded to Loki (`webhook_payload_too_large_total`). This is not retryable
by the sender; fix the collector batch size.

### Delivery and failure handling

| Situation | Behaviour |
| --- | --- |
| No stream matches / feature off | Normal Loki routing only. |
| Matched and queued durably | Loki forwarding proceeds, push returns `204`; delivery runs in the background. |
| Receiver `2xx` | Batch acknowledged and removed. |
| Timeout, network error, `408`, `429`, `5xx` | Retried with exponential backoff (default 1s doubling to 5m), same ID and payload. `Retry-After` (seconds or HTTP date) is a floor: the retry is never earlier than the receiver asked, even beyond `max_backoff_ms`. The attempt count and next-attempt time are stored with the batch, so the delay is still honoured after a gateway restart. A backed-off batch does not block later ones. |
| Other `4xx` (and `3xx`; redirects are not followed) | Batch parked in the failed bucket and **kept until an operator replays or clears it**; delivery continues with the next batch. |
| Queue full, failed bucket full, or disk write error | The whole matching push gets `503` + `Retry-After` **before** anything is forwarded to Loki, so the upstream retry is safe. Pushes without matching streams are unaffected. |
| Compressed body expands past 128 MiB | `413` before any Loki forwarding. |

Because backpressure on `503` depends on the sender retrying, make sure the log
collector retries `503` for the gateway endpoint.

### Operations

- Run a single gateway instance with the queue on a persistent volume
  (`/var/lib/loki-gateway`). The bbolt file is locked by the running process.
- Size `max_pending_bytes` for the longest receiver outage you want to absorb
  (payload bytes, not file size; the file does not shrink after a backlog).
- A wrong token yields `401` and parks every batch. Parked batches were already
  acknowledged upstream (`204`), so they are **never evicted**. Their budget is
  `queue.max_failed_bytes` (default = `max_pending_bytes`): once it is used up,
  new matching pushes get `503` (`webhook_failed_full_total`) until an operator
  replays the batches, so disk use is bounded by roughly
  `max_failed_bytes + max_pending_bytes`. Alert on `webhook_failed_batches > 0`.
- Inspect and redeliver rejected batches with the gateway **stopped**, after
  fixing the cause (for example the token):

  ```bash
  loki-gateway webhook-queue failed  --config config/service.yaml
  loki-gateway webhook-queue requeue --config config/service.yaml
  # or: ... requeue --max-pending-bytes 268435456 /var/lib/loki-gateway/webhook.db
  ```

  `requeue` only moves as many batches as fit in the remaining
  `max_pending_bytes` (from `--config`, default `$BUTTERFLY_CONFIG_FILE_PATH`,
  or `--max-pending-bytes`); it refuses to run without a budget. Batches that do
  not fit stay in the failed bucket untouched and are not read into memory, so
  memory use follows the batches actually moved. If the remaining batches fit
  the configured capacity but not the room left now, start the gateway, let it
  drain, stop it and run `requeue` again. If a batch is larger than the whole
  `max_pending_bytes`, the command fails and prints the capacity it needs;
  raise `max_pending_bytes` to at least that value. Requeued batches keep their
  original delivery ID and start with a fresh retry schedule.

Metrics (Prometheus): `webhook_pending_batches`, `webhook_pending_bytes`,
`webhook_enqueued_batches_total`, `webhook_delivery_success_total`,
`webhook_delivery_retry_total{reason}`, `webhook_delivery_rejected_total{status}`,
`webhook_failed_batches`, `webhook_failed_bytes`, `webhook_failed_full_total`,
`webhook_queue_full_total`, `webhook_persist_errors_total`,
`webhook_payload_too_large_total`,
`webhook_decode_errors_total{reason}`, `webhook_streams_missing_node_label_total`,
`webhook_delivery_latency_seconds`.
