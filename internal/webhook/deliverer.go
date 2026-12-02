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
	"time"

	"github.com/orvice/loki-gateway/internal/config"
	"github.com/orvice/loki-gateway/internal/metrics"
)

// Deliverer drains the queue to the webhook receiver, one batch at a time.
//
// Retry state (attempt count, next due time) lives in memory only. After a
// restart every pending batch is simply due again, which is the right outcome:
// the payload and its delivery ID are what must survive, and they do.
type Deliverer struct {
	q      *Queue
	cfg    config.WebhookConfig
	client *http.Client
	logger *slog.Logger
	now    func() time.Time

	retry map[uint64]*retryState
}

type retryState struct {
	attempts int
	next     time.Time
}

func NewDeliverer(q *Queue, cfg config.WebhookConfig, logger *slog.Logger) *Deliverer {
	if logger == nil {
		logger = slog.Default()
	}
	return &Deliverer{
		q:   q,
		cfg: cfg,
		client: &http.Client{
			Timeout: time.Duration(cfg.TimeoutMS) * time.Millisecond,
			// A redirected POST may be replayed as a GET, which a receiver
			// could answer 2xx without having stored the batch. Surface 3xx
			// as a rejection instead.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		logger: logger,
		now:    time.Now,
		retry:  make(map[uint64]*retryState),
	}
}

// Run delivers until ctx is cancelled.
func (d *Deliverer) Run(ctx context.Context) {
	for ctx.Err() == nil {
		rec, found, err := d.q.First(d.eligible)
		if err != nil {
			d.logger.Error("read webhook queue failed", "error", err)
			d.sleep(ctx, time.Second)
			continue
		}
		if !found {
			d.idle(ctx)
			continue
		}
		d.deliver(ctx, rec)
	}
}

func (d *Deliverer) eligible(seq uint64) bool {
	st, ok := d.retry[seq]
	return !ok || !d.now().Before(st.next)
}

// idle waits for new work or for the earliest backed-off batch to come due.
func (d *Deliverer) idle(ctx context.Context) {
	var timer <-chan time.Time
	if len(d.retry) > 0 {
		var earliest time.Time
		for _, st := range d.retry {
			if earliest.IsZero() || st.next.Before(earliest) {
				earliest = st.next
			}
		}
		t := time.NewTimer(max(earliest.Sub(d.now()), time.Millisecond))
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
		return
	}

	switch {
	case err == nil && status >= 200 && status < 300:
		if err := d.q.Ack(rec.Seq); err != nil {
			// The receiver has the batch. Leaving it queued means a later
			// redelivery with the same ID, which the receiver dedupes.
			d.logger.Error("ack webhook batch failed", "id", rec.ID, "error", err)
			d.scheduleRetry(rec.Seq, "ack_error", 0)
			return
		}
		delete(d.retry, rec.Seq)
		metrics.WebhookSuccess()

	case err != nil:
		reason := "network"
		var ne net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
			reason = "timeout"
		}
		d.logger.Warn("webhook delivery failed, will retry", "id", rec.ID, "reason", reason, "error", err)
		d.scheduleRetry(rec.Seq, reason, 0)

	case isRetryableStatus(status):
		d.logger.Warn("webhook receiver unavailable, will retry", "id", rec.ID, "status", status)
		d.scheduleRetry(rec.Seq, strconv.Itoa(status), retryAfter)

	default:
		d.logger.Error("webhook receiver permanently rejected batch, parked in failed bucket", "id", rec.ID, "status", status)
		metrics.WebhookRejected(status)
		if err := d.q.Fail(rec.Seq, status, fmt.Sprintf("receiver returned %d", status)); err != nil {
			d.logger.Error("park rejected webhook batch failed", "id", rec.ID, "error", err)
			d.scheduleRetry(rec.Seq, "persist_error", 0)
			return
		}
		delete(d.retry, rec.Seq)
	}
}

func isRetryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusRequestTimeout || status >= 500
}

func (d *Deliverer) scheduleRetry(seq uint64, reason string, retryAfter time.Duration) {
	st := d.retry[seq]
	if st == nil {
		st = &retryState{}
		d.retry[seq] = st
	}
	st.attempts++
	wait := d.backoff(st.attempts)
	// The receiver's Retry-After is a floor, never shortened to max_backoff_ms.
	wait = max(wait, retryAfter)
	st.next = d.now().Add(wait)
	metrics.WebhookRetry(reason)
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
