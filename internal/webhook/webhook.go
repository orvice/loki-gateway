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
	"github.com/orvice/loki-gateway/internal/lokipush"
	"github.com/orvice/loki-gateway/internal/metrics"
)

// Stream and PushRequest are the shared Loki push types; see package lokipush.
type (
	Stream      = lokipush.Stream
	PushRequest = lokipush.PushRequest
)

// ErrUnavailable means matched streams could not be made durable (queue full
// or disk failure). The caller must refuse the push so the sender retries.
var ErrUnavailable = errors.New("webhook unavailable")

// ErrPayloadTooLarge means a supported compressed body expands beyond the
// decode limit, so the gateway cannot tell whether it holds webhook streams.
// The caller must refuse the push (HTTP 413) rather than let it reach Loki
// unobserved by the webhook.
var ErrPayloadTooLarge = errors.New("push body too large to decode")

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
		deliverer.RunWorkers(ctx)
	}()

	pending, bytes, failed, failedBytes := q.Stats()
	logger.Info("webhook enabled",
		"url", cfg.URL, "queue", cfg.Queue.Path, "workers", max(cfg.Workers, 1),
		"pending_batches", pending, "pending_bytes", bytes,
		"failed_batches", failed, "failed_bytes", failedBytes)
	return d, nil
}

// Stats reports queue occupancy (see Queue.Stats).
func (d *Dispatcher) Stats() (pendingBatches int, pendingBytes int64, failedBatches int, failedBytes int64) {
	return d.queue.Stats()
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
// be persisted, and one wrapping ErrPayloadTooLarge when a compressed body
// expands past the decode limit.
func (d *Dispatcher) Capture(body []byte, headers http.Header) error {
	req, err := lokipush.Decode(body, headers)
	return d.CaptureDecoded(req, err, headers)
}

// CaptureDecoded is Capture for a push the caller has already decoded: req and
// decodeErr are the results of lokipush.Decode. It lets a request be decoded
// once and shared between webhook capture and Loki routing. Error semantics
// are identical to Capture.
func (d *Dispatcher) CaptureDecoded(req lokipush.PushRequest, decodeErr error, headers http.Header) error {
	if decodeErr != nil {
		reason := lokipush.ReasonJSON
		var de *lokipush.DecodeError
		if errors.As(decodeErr, &de) {
			reason = de.Reason
		}
		if reason == lokipush.ReasonTooLarge {
			metrics.WebhookPayloadTooLarge()
			d.logger.Error("webhook: decompressed push body exceeds limit, refusing push",
				"limit_bytes", lokipush.MaxDecodedBytes,
				"content_encoding", headers.Get("Content-Encoding"),
				"content_type", headers.Get("Content-Type"))
			return fmt.Errorf("%w: limit %d bytes", ErrPayloadTooLarge, lokipush.MaxDecodedBytes)
		}
		metrics.WebhookDecodeError(reason)
		d.logger.Warn("webhook: cannot decode push body, not evaluated for webhook delivery",
			"reason", reason,
			"content_type", headers.Get("Content-Type"),
			"content_encoding", headers.Get("Content-Encoding"),
			"error", decodeErr)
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
	case errors.Is(err, ErrFailedFull):
		metrics.WebhookFailedFull()
		d.logger.Error("webhook failed bucket full, refusing matching push; replay or clear rejected batches (loki-gateway webhook-queue)",
			"max_failed_bytes", d.cfg.Queue.MaxFailedBytes)
	default:
		metrics.WebhookPersistError()
		d.logger.Error("webhook queue write failed, refusing matching push", "error", err)
	}
	return fmt.Errorf("%w: %v", ErrUnavailable, err)
}

// Select returns the streams that match the webhook filter and can be mapped
// to a node. A matching stream without a non-empty node label is left out of
// the batch: the receiver validates batches as a whole, so one unmappable
// stream would otherwise get the entire batch (and its valid streams)
// permanently rejected. Such streams still reach Loki through the normal
// routing of the original push; they are counted and logged here.
func (d *Dispatcher) Select(streams []Stream) []Stream {
	var out []Stream
	for _, s := range streams {
		if !labelsMatch(s.Stream, d.cfg.Match) {
			continue
		}
		if s.Stream[d.cfg.NodeLabel] == "" {
			metrics.WebhookMissingNodeLabel()
			d.logger.Warn("webhook: matched stream has no node label, left out of webhook batch (still routed to Loki)",
				"node_label", d.cfg.NodeLabel)
			continue
		}
		out = append(out, s)
	}
	return out
}

func labelsMatch(labels map[string]string, match map[string]config.LabelValues) bool {
	for k, allowed := range match {
		got, ok := labels[k]
		if !ok || !allowed.Matches(got) {
			return false
		}
	}
	return true
}
