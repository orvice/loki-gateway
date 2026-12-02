package config

import (
	"strings"
	"testing"
)

func validWebhook(t *testing.T) WebhookConfig {
	t.Helper()
	t.Setenv("MU_ACCESS_WEBHOOK_TOKEN", "secret")
	return WebhookConfig{
		Enabled:        true,
		URL:            "https://mu.example.com/internal/v1/loki/v2fly",
		BearerTokenEnv: "MU_ACCESS_WEBHOOK_TOKEN",
		Match:          map[string]string{"service": "v2ray"},
		NodeLabel:      "node_id",
		Queue:          WebhookQueue{Path: "/tmp/webhook.db"},
	}
}

func TestWebhookDisabledNeedsNothing(t *testing.T) {
	for _, c := range []WebhookConfig{{}, {Enabled: false, URL: "::bad"}} {
		if err := c.Validate(); err != nil {
			t.Fatalf("disabled webhook must not validate fields: %v", err)
		}
	}
}

func TestWebhookValidDefaults(t *testing.T) {
	c := validWebhook(t)
	if err := c.Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.BearerToken != "secret" {
		t.Fatalf("token not resolved from env")
	}
	if c.TimeoutMS != 5000 || c.Queue.MaxPendingBytes != 256<<20 || c.Queue.MaxFailedBytes != 256<<20 {
		t.Fatalf("defaults not applied: %+v", c)
	}
	if c.Retry.InitialBackoffMS <= 0 || c.Retry.MaxBackoffMS < c.Retry.InitialBackoffMS {
		t.Fatalf("retry defaults not applied: %+v", c.Retry)
	}
}

func TestWebhookValidationErrors(t *testing.T) {
	cases := map[string]func(c *WebhookConfig){
		"webhook.url":               func(c *WebhookConfig) { c.URL = "" },
		"absolute http(s)":          func(c *WebhookConfig) { c.URL = "ftp://x/y" },
		"webhook.match":             func(c *WebhookConfig) { c.Match = nil },
		"empty label name":          func(c *WebhookConfig) { c.Match = map[string]string{"": "x"} },
		"webhook.node_label":        func(c *WebhookConfig) { c.NodeLabel = " " },
		"bearer_token_env is req":   func(c *WebhookConfig) { c.BearerTokenEnv = "" },
		"empty or unset":            func(c *WebhookConfig) { c.BearerTokenEnv = "MU_UNSET_TOKEN_VAR" },
		"timeout_ms":                func(c *WebhookConfig) { c.TimeoutMS = -1 },
		"webhook.queue.path":        func(c *WebhookConfig) { c.Queue.Path = "" },
		"max_pending_bytes":         func(c *WebhookConfig) { c.Queue.MaxPendingBytes = -5 },
		"max_backoff_ms must be >=": func(c *WebhookConfig) { c.Retry = WebhookRetry{InitialBackoffMS: 100, MaxBackoffMS: 10} },
	}
	for want, mutate := range cases {
		c := validWebhook(t)
		mutate(&c)
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want error containing %q, got %v", want, err)
		}
	}
}
