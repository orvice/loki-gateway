package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/orvice/loki-gateway/internal/config"
	"github.com/orvice/loki-gateway/internal/forwarder"
	"github.com/orvice/loki-gateway/internal/lokipush"
	"github.com/orvice/loki-gateway/internal/metrics"
	"github.com/orvice/loki-gateway/internal/routing"
	"github.com/orvice/loki-gateway/internal/webhook"
)

var ErrInvalidPushPayload = errors.New("invalid loki push payload")

// ErrWebhookUnavailable is returned, before anything is forwarded to Loki,
// when streams selected for the webhook could not be durably queued.
var ErrWebhookUnavailable = webhook.ErrUnavailable

// ErrWebhookPayloadTooLarge is returned, before anything is forwarded to
// Loki, when a compressed push expands past the webhook decode limit.
var ErrWebhookPayloadTooLarge = webhook.ErrPayloadTooLarge

// WebhookCapturer durably queues the webhook-selected streams of a push.
type WebhookCapturer interface {
	Capture(body []byte, headers http.Header) error
}

// DecodedWebhookCapturer is implemented by capturers that can reuse an
// already-decoded push, so one request is decoded exactly once for both
// webhook capture and routing. decodeErr is the error returned by
// lokipush.Decode (req is then meaningless); the capturer applies its own
// policy to it, including refusing the push with ErrPayloadTooLarge.
type DecodedWebhookCapturer interface {
	WebhookCapturer
	CaptureDecoded(req lokipush.PushRequest, decodeErr error, headers http.Header) error
}

type PushService struct {
	cfg       config.LokiConfig
	forwarder forwarder.Client
	logger    *slog.Logger
	webhook   WebhookCapturer
}

func NewPushService(cfg config.LokiConfig, f forwarder.Client, logger *slog.Logger) *PushService {
	if logger == nil {
		logger = slog.Default()
	}
	return &PushService{cfg: cfg, forwarder: f, logger: logger}
}

// WithWebhook enables webhook fan-out. Without it the service behaves exactly
// as a plain Loki router.
func (s *PushService) WithWebhook(w WebhookCapturer) *PushService {
	s.webhook = w
	return s
}

// HandlePush decodes the push once (Loki JSON, gzip JSON or Snappy protobuf),
// durably captures webhook streams, then routes the streams to Loki targets.
//
// When every stream resolves to the same target the original body and headers
// are forwarded untouched. Only a push that must be split across targets is
// re-encoded as Loki JSON, one payload per target.
func (s *PushService) HandlePush(ctx context.Context, body []byte, headers http.Header) error {
	req, decodeErr := lokipush.Decode(body, headers)

	// The webhook batch is committed before any Loki forwarding starts, so a
	// refusal (queue full, disk error, oversized body) leaves nothing
	// half-delivered and the upstream retry of the whole push is safe.
	if s.webhook != nil {
		var err error
		if dc, ok := s.webhook.(DecodedWebhookCapturer); ok {
			err = dc.CaptureDecoded(req, decodeErr, headers)
		} else {
			err = s.webhook.Capture(body, headers)
		}
		if err != nil {
			return err
		}
	}

	if decodeErr != nil {
		s.logger.Error("decode push failed, fallback to default target",
			"content_type", headers.Get("Content-Type"),
			"content_encoding", headers.Get("Content-Encoding"),
			"error", decodeErr)
		return s.forwardRawToDefault(ctx, body, headers)
	}

	// Resolve targets per stream, remembering first-seen target order.
	var order []string
	buckets := make(map[string][]lokipush.Stream)
	for _, stream := range req.Streams {
		targets := routing.MatchTargets(stream.Stream, s.cfg.Rules)
		if len(targets) == 0 {
			targets = []string{s.cfg.DefaultTarget}
		}
		for _, target := range targets {
			if _, seen := buckets[target]; !seen {
				order = append(order, target)
			}
			buckets[target] = append(buckets[target], stream)
		}
	}

	bg := context.WithoutCancel(ctx)

	// Single destination (including a push with no streams, which goes to the
	// default target): pass the original bytes and headers through, keeping the
	// sender's compression and structured metadata.
	if len(order) <= 1 {
		targetName := s.cfg.DefaultTarget
		if len(order) == 1 {
			targetName = order[0]
		}
		target, ok := s.cfg.TargetByName(targetName)
		if !ok {
			s.logger.Error("skip unknown target at runtime", "target", targetName)
			return nil
		}
		go s.forwardPush(bg, target, body, headers)
		return nil
	}

	// Multiple destinations: split by target and re-encode as Loki JSON.
	forwardHeaders := cloneHeaders(headers)
	forwardHeaders.Del("Content-Encoding")
	forwardHeaders.Del("Content-Length")
	forwardHeaders.Set("Content-Type", "application/json")

	for _, targetName := range order {
		target, ok := s.cfg.TargetByName(targetName)
		if !ok {
			s.logger.Error("skip unknown target at runtime", "target", targetName)
			continue
		}

		payload, err := json.Marshal(lokipush.PushRequest{Streams: buckets[targetName]})
		if err != nil {
			s.logger.Error("marshal push payload failed", "target", targetName, "error", err)
			continue
		}

		go s.forwardPush(bg, target, payload, forwardHeaders)
	}

	return nil
}

func (s *PushService) forwardRawToDefault(ctx context.Context, body []byte, headers http.Header) error {
	target, ok := s.cfg.TargetByName(s.cfg.DefaultTarget)
	if !ok {
		return fmt.Errorf("default_target=%q not found for fallback", s.cfg.DefaultTarget)
	}

	go s.forwardPush(context.WithoutCancel(ctx), target, body, headers)
	return nil
}

func (s *PushService) forwardPush(ctx context.Context, target config.LokiTarget, payload []byte, headers http.Header) {
	start := time.Now()
	defer func() { metrics.RecordLatency(target.Name, "push", time.Since(start).Seconds()) }()

	metrics.RecordAttempt(target.Name, "push")
	if err := s.forwarder.PostPush(ctx, target, payload, headers); err != nil {
		s.logger.Error("forward push failed", "target", target.Name, "endpoint", "push", "error", err)
		metrics.RecordFail(target.Name, "push", reasonFromError(err))
		return
	}
	metrics.RecordSuccess(target.Name, "push")
}

func reasonFromError(err error) string {
	if err == nil {
		return ""
	}
	return fmt.Sprintf("%T", err)
}

func cloneHeaders(src http.Header) http.Header {
	dst := make(http.Header, len(src))
	for k, vv := range src {
		copied := make([]string, len(vv))
		copy(copied, vv)
		dst[k] = copied
	}
	return dst
}
