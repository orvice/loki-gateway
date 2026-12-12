package config

import (
	"fmt"
	"net/url"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	defaultWebhookTimeoutMS       = 5000
	DefaultWebhookMaxPendingBytes = 256 << 20 // 256 MiB
	defaultWebhookRetryInitialMS  = 1000
	defaultWebhookRetryMaxMS      = 5 * 60 * 1000
	defaultWebhookWorkers         = 1
	// MaxWebhookWorkers is the upper bound of webhook.workers.
	MaxWebhookWorkers = 64
)

// WebhookConfig describes the optional fan-out of selected Loki streams to an
// HTTP webhook (the MU Server). When Enabled is false nothing else is read or
// validated and the gateway behaves exactly as without the feature.
type WebhookConfig struct {
	Enabled        bool                   `yaml:"enabled"`
	URL            string                 `yaml:"url"`
	BearerTokenEnv string                 `yaml:"bearer_token_env"`
	Match          map[string]LabelValues `yaml:"match"`
	NodeLabel      string                 `yaml:"node_label"`
	TimeoutMS      int                    `yaml:"timeout_ms"`
	// Workers is the number of concurrent delivery goroutines (1..64,
	// default 1). The receiver dedupes by Idempotency-Key, so batches need not
	// be delivered strictly one after another.
	Workers int          `yaml:"workers"`
	Queue   WebhookQueue `yaml:"queue"`
	Retry   WebhookRetry `yaml:"retry"`

	// BearerToken is resolved from BearerTokenEnv by Validate. It is never read
	// from YAML so that the secret stays in the environment.
	BearerToken string `yaml:"-"`
}

// LabelValues is the set of allowed values for one webhook.match label. In
// YAML it is either a single string (the original form, `compose_service:
// v2ray`) or a list of strings (`compose_service: [v2ray, trojan]`). A label
// matches when its value equals any entry.
type LabelValues []string

// UnmarshalYAML accepts a scalar or a sequence of scalars and rejects every
// other node kind with an explicit error.
func (v *LabelValues) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		var s string
		if err := node.Decode(&s); err != nil {
			return fmt.Errorf("line %d: label value must be a string or a list of strings: %w", node.Line, err)
		}
		*v = LabelValues{s}
		return nil
	case yaml.SequenceNode:
		out := make(LabelValues, 0, len(node.Content))
		for _, item := range node.Content {
			if item.Kind != yaml.ScalarNode {
				return fmt.Errorf("line %d: label value list must contain only strings", item.Line)
			}
			var s string
			if err := item.Decode(&s); err != nil {
				return fmt.Errorf("line %d: label value list must contain only strings: %w", item.Line, err)
			}
			out = append(out, s)
		}
		*v = out
		return nil
	default:
		return fmt.Errorf("line %d: label value must be a string or a list of strings", node.Line)
	}
}

// Matches reports whether got equals any allowed value.
func (v LabelValues) Matches(got string) bool {
	for _, want := range v {
		if got == want {
			return true
		}
	}
	return false
}

type WebhookQueue struct {
	Path            string `yaml:"path"`
	MaxPendingBytes int64  `yaml:"max_pending_bytes"`
	// MaxFailedBytes is the byte budget for batches the receiver permanently
	// rejected. Defaults to MaxPendingBytes. Failed batches are never evicted:
	// once the budget is used up, matching pushes are refused with 503 until an
	// operator replays or clears them.
	MaxFailedBytes int64 `yaml:"max_failed_bytes"`
}

type WebhookRetry struct {
	InitialBackoffMS int `yaml:"initial_backoff_ms"`
	MaxBackoffMS     int `yaml:"max_backoff_ms"`
}

// Validate checks the webhook section and fills defaults. It is a no-op when
// the webhook is disabled.
func (c *WebhookConfig) Validate() error {
	if c == nil || !c.Enabled {
		return nil
	}

	if strings.TrimSpace(c.URL) == "" {
		return fmt.Errorf("webhook.url is required")
	}
	u, err := url.Parse(c.URL)
	if err != nil {
		return fmt.Errorf("webhook.url is invalid: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("webhook.url must be an absolute http(s) URL")
	}

	if len(c.Match) == 0 {
		return fmt.Errorf("webhook.match must contain at least one label")
	}
	for k, vals := range c.Match {
		if k == "" {
			return fmt.Errorf("webhook.match contains empty label name")
		}
		if len(vals) == 0 {
			return fmt.Errorf("webhook.match.%s must have at least one value", k)
		}
	}

	if strings.TrimSpace(c.NodeLabel) == "" {
		return fmt.Errorf("webhook.node_label is required")
	}

	if c.BearerTokenEnv == "" {
		return fmt.Errorf("webhook.bearer_token_env is required")
	}
	c.BearerToken = os.Getenv(c.BearerTokenEnv)
	if c.BearerToken == "" {
		return fmt.Errorf("webhook.bearer_token_env: environment variable %s is empty or unset", c.BearerTokenEnv)
	}

	if c.TimeoutMS < 0 {
		return fmt.Errorf("webhook.timeout_ms must not be negative")
	}
	if c.TimeoutMS == 0 {
		c.TimeoutMS = defaultWebhookTimeoutMS
	}

	if c.Workers < 0 || c.Workers > MaxWebhookWorkers {
		return fmt.Errorf("webhook.workers must be between 1 and %d (got %d)", MaxWebhookWorkers, c.Workers)
	}
	if c.Workers == 0 {
		c.Workers = defaultWebhookWorkers
	}

	if strings.TrimSpace(c.Queue.Path) == "" {
		return fmt.Errorf("webhook.queue.path is required")
	}
	if c.Queue.MaxPendingBytes < 0 {
		return fmt.Errorf("webhook.queue.max_pending_bytes must not be negative")
	}
	if c.Queue.MaxPendingBytes == 0 {
		c.Queue.MaxPendingBytes = DefaultWebhookMaxPendingBytes
	}
	if c.Queue.MaxFailedBytes < 0 {
		return fmt.Errorf("webhook.queue.max_failed_bytes must not be negative")
	}
	if c.Queue.MaxFailedBytes == 0 {
		c.Queue.MaxFailedBytes = c.Queue.MaxPendingBytes
	}

	if c.Retry.InitialBackoffMS < 0 || c.Retry.MaxBackoffMS < 0 {
		return fmt.Errorf("webhook.retry backoff values must not be negative")
	}
	if c.Retry.InitialBackoffMS == 0 {
		c.Retry.InitialBackoffMS = defaultWebhookRetryInitialMS
	}
	if c.Retry.MaxBackoffMS == 0 {
		c.Retry.MaxBackoffMS = defaultWebhookRetryMaxMS
	}
	if c.Retry.MaxBackoffMS < c.Retry.InitialBackoffMS {
		return fmt.Errorf("webhook.retry.max_backoff_ms must be >= initial_backoff_ms")
	}

	return nil
}
