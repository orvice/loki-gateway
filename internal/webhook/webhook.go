// Package webhook mirrors selected Loki streams to an HTTP receiver through a
// durable queue. The queue is the commit point: once Capture returns nil, the
// matched streams survive restarts and are retried until acknowledged.
package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"

	"github.com/orvice/loki-gateway/internal/config"
	"github.com/orvice/loki-gateway/internal/metrics"
)

// ErrUnavailable means matched streams could not be made durable (queue full
// or disk failure). The caller must refuse the push so the sender retries.
var ErrUnavailable = errors.New("webhook unavailable")

type Dispatcher struct {
	cfg    config.WebhookConfig
	queue  *Queue
	logger *slog.Logger

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// New opens the queue and starts background delivery. cfg must already be
// validated.
func New(cfg config.WebhookConfig, logger *slog.Logger) (*Dispatcher, error) {
	if logger == nil {
		logger = slog.Default()
	}
	q, err := OpenQueue(cfg.Queue.Path, cfg.Queue.MaxPendingBytes, cfg.Queue.MaxFailedBytes)
	if err != nil {
		return nil, err
	}
	d := &Dispatcher{cfg: cfg, queue: q, logger: logger}

	ctx, cancel := context.WithCancel(context.Background())
	d.cancel = cancel
	deliverer := NewDeliverer(q, cfg, logger)
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		deliverer.Run(ctx)
	}()

	pending, bytes, failed, failedBytes := q.Stats()
	logger.Info("webhook enabled",
		"url", cfg.URL, "queue", cfg.Queue.Path,
		"pending_batches", pending, "pending_bytes", bytes,
		"failed_batches", failed, "failed_bytes", failedBytes)
	return d, nil
}

// Close stops delivery and releases the queue file.
func (d *Dispatcher) Close() error {
	d.cancel()
	d.wg.Wait()
	return d.queue.Close()
}

// Capture inspects a push request and durably queues the streams that match
// the webhook filter, as one batch. It returns nil when nothing matched or the
// body cannot be decoded (counted and logged; Loki forwarding is unaffected).
// It returns an error wrapping ErrUnavailable when matched streams could not
// be persisted.
func (d *Dispatcher) Capture(body []byte, headers http.Header) error {
	req, err := Decode(body, headers)
	if err != nil {
		reason := ReasonJSON
		var de *DecodeError
		if errors.As(err, &de) {
			reason = de.Reason
		}
		metrics.WebhookDecodeError(reason)
		d.logger.Warn("webhook: cannot decode push body, not evaluated for webhook delivery",
			"reason", reason,
			"content_type", headers.Get("Content-Type"),
			"content_encoding", headers.Get("Content-Encoding"),
			"error", err)
		return nil
	}

	matched := d.Select(req.Streams)
	if len(matched) == 0 {
		return nil
	}

	payload, err := json.Marshal(PushRequest{Streams: matched})
	if err != nil {
		return fmt.Errorf("%w: marshal batch: %v", ErrUnavailable, err)
	}

	id, err := d.queue.Enqueue(payload)
	switch {
	case err == nil:
		metrics.WebhookEnqueued(len(payload))
		d.logger.Debug("webhook batch queued", "id", id, "streams", len(matched), "bytes", len(payload))
		return nil
	case errors.Is(err, ErrQueueFull):
		metrics.WebhookQueueFull()
		d.logger.Error("webhook queue full, refusing matching push", "max_pending_bytes", d.cfg.Queue.MaxPendingBytes)
	default:
		metrics.WebhookPersistError()
		d.logger.Error("webhook queue write failed, refusing matching push", "error", err)
	}
	return fmt.Errorf("%w: %v", ErrUnavailable, err)
}

// Select returns the streams whose labels satisfy every webhook match entry.
func (d *Dispatcher) Select(streams []Stream) []Stream {
	var out []Stream
	for _, s := range streams {
		if !labelsMatch(s.Stream, d.cfg.Match) {
			continue
		}
		if _, ok := s.Stream[d.cfg.NodeLabel]; !ok {
			// Still forwarded: dropping data here would be unrecoverable,
			// while the receiver can decide what to do with an unmapped stream.
			metrics.WebhookMissingNodeLabel()
			d.logger.Warn("webhook: matched stream lacks node label", "node_label", d.cfg.NodeLabel)
		}
		out = append(out, s)
	}
	return out
}

func labelsMatch(labels, match map[string]string) bool {
	for k, v := range match {
		got, ok := labels[k]
		if !ok || got != v {
			return false
		}
	}
	return true
}
