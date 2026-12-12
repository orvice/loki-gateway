package webhook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/orvice/loki-gateway/internal/config"
	"github.com/orvice/loki-gateway/internal/metrics"
)

// Deliverer drains the queue to the webhook receiver. RunWorkers runs several
// delivery loops concurrently; each lends one batch at a time from the queue
// (Queue.Claim), so no batch is ever in flight twice. The receiver dedupes by
// Idempotency-Key, so cross-batch ordering is not preserved.
//
// Retry state (attempt count, next due time) is persisted with the batch in
// the queue, so a receiver's Retry-After and the backoff schedule hold across
// a gateway restart as well as within one run.
type Deliverer struct {
	q      *Queue
	cfg    config.WebhookConfig
	client *http.Client
	logger *slog.Logger
	now    func() time.Time
}

func NewDeliverer(q *Queue, cfg config.WebhookConfig, logger *slog.Logger) *Deliverer {
	if logger == nil {
		logger = slog.Default()
	}
	// Size the keep-alive pool for the worker count so concurrent deliveries
	// reuse HTTPS connections instead of reconnecting across the ocean.
	workers := max(cfg.Workers, 1)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = max(transport.MaxIdleConns, workers)
	transport.MaxIdleConnsPerHost = workers
	return &Deliverer{
		q:   q,
		cfg: cfg,
		client: &http.Client{
			Transport: transport,
			Timeout:   time.Duration(cfg.TimeoutMS) * time.Millisecond,
			// A redirected POST may be replayed as a GET, which a receiver
			// could answer 2xx without having stored the batch. Surface 3xx
			// as a rejection instead.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		logger: logger,
		now:    time.Now,
	}
}

// RunWorkers runs cfg.Workers (at least 1) delivery loops and returns once
// ctx is cancelled and all of them have exited.
func (d *Deliverer) RunWorkers(ctx context.Context) {
	n := max(d.cfg.Workers, 1)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.Run(ctx)
		}()
	}
	wg.Wait()
}

// Run is one delivery loop; it delivers until ctx is cancelled. Several may
// run concurrently on the same Deliverer.
func (d *Deliverer) Run(ctx context.Context) {
	for ctx.Err() == nil {
		rec, found, wakeAt, err := d.q.Claim(d.now())
		if err != nil {
			d.logger.Error("read webhook queue failed", "error", err)
			d.sleep(ctx, time.Second)
			continue
		}
		if !found {
			d.idle(ctx, wakeAt)
			continue
		}
		// Enqueue wakes a single idle worker; pass the wake-up on so a burst of
		// batches fans out across all idle workers. A worker that finds
		// nothing does not signal, which ends the chain.
		d.q.signal()
		d.deliver(ctx, rec)
	}
}

// idle waits for new work or for the earliest backed-off batch (wakeAt, zero
// if none) to come due.
func (d *Deliverer) idle(ctx context.Context, wakeAt time.Time) {
	var timer <-chan time.Time
	if !wakeAt.IsZero() {
		t := time.NewTimer(max(wakeAt.Sub(d.now()), time.Millisecond))
		defer t.Stop()
		timer = t.C
	}
	select {
	case <-ctx.Done():
	case <-d.q.Notify():
	case <-timer:
	}
}

func (d *Deliverer) sleep(ctx context.Context, dur time.Duration) {
	t := time.NewTimer(dur)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func (d *Deliverer) deliver(ctx context.Context, rec Record) {
	start := time.Now()
	status, retryAfter, err := d.post(ctx, rec)
	metrics.WebhookLatency(time.Since(start).Seconds())
	if ctx.Err() != nil {
		// Shutting down with the outcome unknown: hand the batch back
		// unchanged; it stays queued and is redelivered with the same ID.
		d.q.Release(rec.Seq)
		return
	}

	switch {
	case err == nil && status >= 200 && status < 300:
		if err := d.q.Ack(rec.Seq); err != nil {
			// The receiver has the batch. Leaving it queued means a later
			// redelivery with the same ID, which the receiver dedupes.
			d.logger.Error("ack webhook batch failed", "id", rec.ID, "error", err)
			d.scheduleRetry(rec, "ack_error", 0)
			return
		}
		metrics.WebhookSuccess()

	case err != nil:
		reason := "network"
		var ne net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
			reason = "timeout"
		}
		d.logger.Warn("webhook delivery failed, will retry", "id", rec.ID, "reason", reason, "error", err)
		d.scheduleRetry(rec, reason, 0)

	case isRetryableStatus(status):
		d.logger.Warn("webhook receiver unavailable, will retry", "id", rec.ID, "status", status)
		d.scheduleRetry(rec, strconv.Itoa(status), retryAfter)

	default:
		d.logger.Error("webhook receiver permanently rejected batch, parked in failed bucket", "id", rec.ID, "status", status)
		metrics.WebhookRejected(status)
		if err := d.q.Fail(rec.Seq, status, fmt.Sprintf("receiver returned %d", status)); err != nil {
			d.logger.Error("park rejected webhook batch failed", "id", rec.ID, "error", err)
			d.scheduleRetry(rec, "persist_error", 0)
			return
		}
	}
}

func isRetryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusRequestTimeout || status >= 500
}

// scheduleRetry backs rec off and persists the schedule. Retry-After is a
// floor: the wait is max(backoff, retryAfter), never shortened to
// max_backoff_ms.
func (d *Deliverer) scheduleRetry(rec Record, reason string, retryAfter time.Duration) {
	attempts := rec.Attempts + 1
	next := d.retryAt(attempts, retryAfter)
	if err := d.q.Defer(rec.Seq, attempts, next); err != nil {
		// The in-memory schedule still holds for this process; only a restart
		// would lose the delay.
		d.logger.Error("persist webhook retry schedule failed", "id", rec.ID, "error", err)
	}
	metrics.WebhookRetry(reason)
}

// retryAt is the time of the next attempt after the attempts-th failure.
func (d *Deliverer) retryAt(attempts int, retryAfter time.Duration) time.Time {
	return d.now().Add(max(d.backoff(attempts), retryAfter))
}

// backoff doubles from the initial delay up to the cap.
func (d *Deliverer) backoff(attempts int) time.Duration {
	initial := time.Duration(d.cfg.Retry.InitialBackoffMS) * time.Millisecond
	limit := time.Duration(d.cfg.Retry.MaxBackoffMS) * time.Millisecond
	wait := initial
	for i := 1; i < attempts && wait < limit; i++ {
		wait *= 2
	}
	return min(wait, limit)
}

// post sends one batch. It returns the HTTP status (0 on transport error).
func (d *Deliverer) post(ctx context.Context, rec Record) (int, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.URL, bytes.NewReader(rec.Payload))
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+d.cfg.BearerToken)
	req.Header.Set("Idempotency-Key", rec.ID)

	resp, err := d.client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	return resp.StatusCode, parseRetryAfter(resp.Header.Get("Retry-After"), d.now()), nil
}

// maxRetryAfter bounds a receiver-supplied delay only to avoid duration
// overflow; it is far beyond any realistic request.
const maxRetryAfter = 365 * 24 * time.Hour

// parseRetryAfter reads a Retry-After header, which is either a number of
// seconds or an HTTP date. It returns how long from now the receiver asked us
// to wait, or 0 when the header is absent, malformed or already in the past.
func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		if secs > int64(maxRetryAfter/time.Second) {
			return maxRetryAfter
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if wait := t.Sub(now); wait > 0 {
			return min(wait, maxRetryAfter)
		}
	}
	return 0
}
