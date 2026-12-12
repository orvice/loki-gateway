# AGENTS.md

This file provides guidance to agents when working with code in this repository.

## Build/Test Commands
```bash
make run              # Run service locally (requires Redis on 127.0.0.1:6379)
make test             # Run all tests
make build            # Build binary to ./bin/loki-gateway
go test -run TestName ./internal/forwarder/...  # Run single test
```

## Architecture
Loki gateway that routes push/query requests to multiple Loki backends based on label matching.

```
Request → HTTP Handler → Service (routing) → Forwarder → Loki targets
```

- [`internal/config/loki.go`](internal/config/loki.go) - Target definitions and routing rules
- [`internal/routing/matcher.go`](internal/routing/matcher.go) - Label-based routing logic
- [`internal/service/push.go`](internal/service/push.go) - Push request handling with async forwarding
- [`internal/forwarder/client.go`](internal/forwarder/client.go) - HTTP client for downstream requests

- [`internal/webhook/`](internal/webhook) - Optional webhook fan-out: `decode.go` (Loki JSON/gzip and Snappy protobuf), `queue.go` (bbolt durable queue), `deliverer.go` (retry/backoff, `webhook.workers` concurrent loops via `RunWorkers`), `webhook.go` (`Capture` called from `PushService.HandlePush`)

## Critical Patterns

- **Webhook commits before Loki forwarding**: `PushService.HandlePush` calls `webhook.Capture` first; if matched streams cannot be queued it returns `ErrWebhookUnavailable` (HTTP 503) before any Loki forward. The Loki path itself is unchanged and the webhook path never alters it.
- **Failed (rejected) batches are never evicted**: they were already acked upstream. Capacity is enforced by refusing new batches in `Queue.Enqueue` (`ErrFailedFull` / `ErrQueueFull` -> 503), and `Requeue` honours the pending budget.
- **Node label isolation**: matched streams without a non-empty `node_label` are left out of the webhook batch (the receiver rejects whole batches) but still go to Loki.
- **Decode limit**: a compressed push that expands past 128 MiB makes `Capture` return `ErrPayloadTooLarge` (HTTP 413) before any Loki forward.
- **Concurrent workers**: loops take batches with `Queue.Claim`, which lends a `Seq` out via an in-memory in-flight set (not persisted; file format unchanged). A claim is released by `Ack`/`Fail`/`Defer` (on success) or `Release`; a holder whose `Ack`/`Fail` errors must `Defer`.
- **Delivery ID** (`Idempotency-Key`) is generated once at enqueue and stored with the payload; never regenerate it on retry.

- **Async push forwarding**: Uses `context.WithoutCancel(ctx)` in [`internal/service/push.go:62`](internal/service/push.go:62) to allow goroutines to complete even if request context is cancelled
- **Response body lifecycle**: `cancelOnCloseReadCloser` wrapper in [`internal/forwarder/client.go:25-34`](internal/forwarder/client.go:25) ensures context is cancelled when response body is closed
- **Header override**: Target `ExtraHeaders` override (not merge) incoming request headers
- **Framework**: Uses `butterfly.orx.me/core` framework with YAML config, Gin router, and Redis store

## Config Requirements
- `webhook` is optional; validated only when `enabled: true` (url, non-empty `match` (each label is a string or a non-empty list of allowed strings; keys are AND-ed), `node_label`, `bearer_token_env` set in environment, `queue.path`)
- `loki.default_target` must reference an existing target name
- `loki.targets` requires at least one target with `name` and `url`
- `timeout_ms` defaults to 3000ms if not specified
