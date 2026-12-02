package metrics

import (
	"strconv"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	webhookOnce sync.Once

	webhookEnqueued       prometheus.Counter
	webhookEnqueuedBytes  prometheus.Counter
	webhookSuccess        prometheus.Counter
	webhookRetry          *prometheus.CounterVec
	webhookRejected       *prometheus.CounterVec
	webhookQueueFull      prometheus.Counter
	webhookPersistErrors  prometheus.Counter
	webhookDecodeErrors   *prometheus.CounterVec
	webhookMissingNode    prometheus.Counter
	webhookTooLarge       prometheus.Counter
	webhookFailedFull     prometheus.Counter
	webhookPendingBatches prometheus.Gauge
	webhookPendingBytes   prometheus.Gauge
	webhookFailedBatches  prometheus.Gauge
	webhookFailedBytes    prometheus.Gauge
	webhookLatency        prometheus.Histogram
)

func initWebhookMetrics() {
	webhookEnqueued = registerCounter(prometheus.CounterOpts{
		Name: "webhook_enqueued_batches_total",
		Help: "Batches durably queued for webhook delivery.",
	})
	webhookEnqueuedBytes = registerCounter(prometheus.CounterOpts{
		Name: "webhook_enqueued_bytes_total",
		Help: "Payload bytes durably queued for webhook delivery.",
	})
	webhookSuccess = registerCounter(prometheus.CounterOpts{
		Name: "webhook_delivery_success_total",
		Help: "Batches acknowledged with 2xx by the webhook receiver.",
	})
	webhookRetry = getOrRegisterCounterVec(prometheus.CounterOpts{
		Name: "webhook_delivery_retry_total",
		Help: "Webhook delivery attempts that will be retried, by reason.",
	}, []string{"reason"})
	webhookRejected = getOrRegisterCounterVec(prometheus.CounterOpts{
		Name: "webhook_delivery_rejected_total",
		Help: "Batches permanently rejected by the receiver (non-retryable 4xx) and parked in the failed bucket.",
	}, []string{"status"})
	webhookQueueFull = registerCounter(prometheus.CounterOpts{
		Name: "webhook_queue_full_total",
		Help: "Pushes refused with 503 because the webhook queue was full.",
	})
	webhookPersistErrors = registerCounter(prometheus.CounterOpts{
		Name: "webhook_persist_errors_total",
		Help: "Pushes refused with 503 because the webhook queue could not be written to disk.",
	})
	webhookDecodeErrors = getOrRegisterCounterVec(prometheus.CounterOpts{
		Name: "webhook_decode_errors_total",
		Help: "Pushes whose body the webhook path could not decode (and so could not be evaluated for webhook delivery).",
	}, []string{"reason"})
	webhookMissingNode = registerCounter(prometheus.CounterOpts{
		Name: "webhook_streams_missing_node_label_total",
		Help: "Matched streams left out of the webhook batch because they lack a non-empty node label (the original push still goes to Loki).",
	})
	webhookFailedFull = registerCounter(prometheus.CounterOpts{
		Name: "webhook_failed_full_total",
		Help: "Pushes refused with 503 because retained permanently rejected batches filled their byte budget.",
	})
	webhookTooLarge = registerCounter(prometheus.CounterOpts{
		Name: "webhook_payload_too_large_total",
		Help: "Pushes refused with 413 because their decompressed body exceeds the webhook decode limit.",
	})
	webhookPendingBatches = registerGauge(prometheus.GaugeOpts{
		Name: "webhook_pending_batches",
		Help: "Batches waiting for webhook delivery.",
	})
	webhookPendingBytes = registerGauge(prometheus.GaugeOpts{
		Name: "webhook_pending_bytes",
		Help: "Payload bytes waiting for webhook delivery.",
	})
	webhookFailedBatches = registerGauge(prometheus.GaugeOpts{
		Name: "webhook_failed_batches",
		Help: "Permanently rejected batches retained for inspection.",
	})
	webhookFailedBytes = registerGauge(prometheus.GaugeOpts{
		Name: "webhook_failed_bytes",
		Help: "Payload bytes of permanently rejected batches retained for inspection.",
	})
	webhookLatency = registerHistogram(prometheus.HistogramOpts{
		Name:    "webhook_delivery_latency_seconds",
		Help:    "Latency of webhook delivery attempts.",
		Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10},
	})
}

func registerCounter(opts prometheus.CounterOpts) prometheus.Counter {
	c := prometheus.NewCounter(opts)
	if err := prometheus.Register(c); err != nil {
		if are, ok := err.(prometheus.AlreadyRegisteredError); ok {
			if existing, ok := are.ExistingCollector.(prometheus.Counter); ok {
				return existing
			}
		}
	}
	return c
}

func registerGauge(opts prometheus.GaugeOpts) prometheus.Gauge {
	g := prometheus.NewGauge(opts)
	if err := prometheus.Register(g); err != nil {
		if are, ok := err.(prometheus.AlreadyRegisteredError); ok {
			if existing, ok := are.ExistingCollector.(prometheus.Gauge); ok {
				return existing
			}
		}
	}
	return g
}

func registerHistogram(opts prometheus.HistogramOpts) prometheus.Histogram {
	h := prometheus.NewHistogram(opts)
	if err := prometheus.Register(h); err != nil {
		if are, ok := err.(prometheus.AlreadyRegisteredError); ok {
			if existing, ok := are.ExistingCollector.(prometheus.Histogram); ok {
				return existing
			}
		}
	}
	return h
}

func WebhookEnqueued(bytes int) {
	webhookOnce.Do(initWebhookMetrics)
	webhookEnqueued.Inc()
	webhookEnqueuedBytes.Add(float64(bytes))
}

func WebhookSuccess() {
	webhookOnce.Do(initWebhookMetrics)
	webhookSuccess.Inc()
}

func WebhookRetry(reason string) {
	webhookOnce.Do(initWebhookMetrics)
	webhookRetry.WithLabelValues(reason).Inc()
}

func WebhookRejected(status int) {
	webhookOnce.Do(initWebhookMetrics)
	webhookRejected.WithLabelValues(strconv.Itoa(status)).Inc()
}

func WebhookQueueFull() {
	webhookOnce.Do(initWebhookMetrics)
	webhookQueueFull.Inc()
}

func WebhookPersistError() {
	webhookOnce.Do(initWebhookMetrics)
	webhookPersistErrors.Inc()
}

func WebhookDecodeError(reason string) {
	webhookOnce.Do(initWebhookMetrics)
	webhookDecodeErrors.WithLabelValues(reason).Inc()
}

func WebhookMissingNodeLabel() {
	webhookOnce.Do(initWebhookMetrics)
	webhookMissingNode.Inc()
}

func WebhookFailedFull() {
	webhookOnce.Do(initWebhookMetrics)
	webhookFailedFull.Inc()
}

func WebhookPayloadTooLarge() {
	webhookOnce.Do(initWebhookMetrics)
	webhookTooLarge.Inc()
}

func WebhookQueueGauges(pendingBatches int, pendingBytes int64, failedBatches int, failedBytes int64) {
	webhookOnce.Do(initWebhookMetrics)
	webhookPendingBatches.Set(float64(pendingBatches))
	webhookPendingBytes.Set(float64(pendingBytes))
	webhookFailedBatches.Set(float64(failedBatches))
	webhookFailedBytes.Set(float64(failedBytes))
}

func WebhookLatency(seconds float64) {
	webhookOnce.Do(initWebhookMetrics)
	webhookLatency.Observe(seconds)
}
