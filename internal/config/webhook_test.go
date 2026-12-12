package config

import (
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func validWebhook(t *testing.T) WebhookConfig {
	t.Helper()
	t.Setenv("MU_ACCESS_WEBHOOK_TOKEN", "secret")
	return WebhookConfig{
		Enabled:        true,
		URL:            "https://mu.example.com/internal/v1/loki/v2fly",
		BearerTokenEnv: "MU_ACCESS_WEBHOOK_TOKEN",
		Match:          map[string]LabelValues{"service": {"v2ray"}},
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
		"webhook.url":                  func(c *WebhookConfig) { c.URL = "" },
		"absolute http(s)":             func(c *WebhookConfig) { c.URL = "ftp://x/y" },
		"webhook.match":                func(c *WebhookConfig) { c.Match = nil },
		"must have at least one value": func(c *WebhookConfig) { c.Match = map[string]LabelValues{"service": {}} },
		"empty label name":             func(c *WebhookConfig) { c.Match = map[string]LabelValues{"": {"x"}} },
		"webhook.node_label":           func(c *WebhookConfig) { c.NodeLabel = " " },
		"bearer_token_env is req":      func(c *WebhookConfig) { c.BearerTokenEnv = "" },
		"empty or unset":               func(c *WebhookConfig) { c.BearerTokenEnv = "MU_UNSET_TOKEN_VAR" },
		"timeout_ms":                   func(c *WebhookConfig) { c.TimeoutMS = -1 },
		"webhook.queue.path":           func(c *WebhookConfig) { c.Queue.Path = "" },
		"max_pending_bytes":            func(c *WebhookConfig) { c.Queue.MaxPendingBytes = -5 },
		"max_backoff_ms must be >=":    func(c *WebhookConfig) { c.Retry = WebhookRetry{InitialBackoffMS: 100, MaxBackoffMS: 10} },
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

func TestWebhookMatchUnmarshal(t *testing.T) {
	const doc = `
match:
  type: mu
  source: stdout
  compose_service: [v2ray, trojan, trajon]
`
	var got struct {
		Match map[string]LabelValues `yaml:"match"`
	}
	if err := yaml.Unmarshal([]byte(doc), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	want := map[string]LabelValues{
		"type":            {"mu"},
		"source":          {"stdout"},
		"compose_service": {"v2ray", "trojan", "trajon"},
	}
	if !reflect.DeepEqual(got.Match, want) {
		t.Fatalf("got %#v, want %#v", got.Match, want)
	}
}

func TestWebhookMatchUnmarshalLegacySingleString(t *testing.T) {
	var got WebhookConfig
	if err := yaml.Unmarshal([]byte("match:\n  compose_service: v2ray\n"), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(got.Match, map[string]LabelValues{"compose_service": {"v2ray"}}) {
		t.Fatalf("got %#v", got.Match)
	}
}

func TestWebhookMatchUnmarshalEmptyListFailsValidation(t *testing.T) {
	c := validWebhook(t)
	if err := yaml.Unmarshal([]byte("match:\n  compose_service: []\n"), &c); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "webhook.match.compose_service must have at least one value") {
		t.Fatalf("want empty-list error, got %v", err)
	}
}

func TestWebhookMatchUnmarshalInvalidTypes(t *testing.T) {
	for name, doc := range map[string]string{
		"mapping value":   "match:\n  compose_service: {a: b}\n",
		"nested list":     "match:\n  compose_service: [[a]]\n",
		"mapping in list": "match:\n  compose_service: [{a: b}]\n",
	} {
		var got WebhookConfig
		err := yaml.Unmarshal([]byte(doc), &got)
		if err == nil || !strings.Contains(err.Error(), "label value") {
			t.Errorf("%s: want label value error, got %v", name, err)
		}
	}
}

func TestLabelValuesMatches(t *testing.T) {
	v := LabelValues{"v2ray", "trojan"}
	if !v.Matches("trojan") || v.Matches("trajon") || (LabelValues{}).Matches("") {
		t.Fatalf("unexpected Matches results")
	}
}

func TestWebhookWorkersDefaultAndRange(t *testing.T) {
	c := validWebhook(t)
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.Workers != 1 {
		t.Fatalf("default workers = %d, want 1", c.Workers)
	}

	for _, n := range []int{1, 2, 16, 64} {
		c := validWebhook(t)
		c.Workers = n
		if err := c.Validate(); err != nil {
			t.Fatalf("workers=%d must be valid: %v", n, err)
		}
		if c.Workers != n {
			t.Fatalf("workers=%d changed to %d", n, c.Workers)
		}
	}

	for _, n := range []int{-1, -100, 65, 1000} {
		c := validWebhook(t)
		c.Workers = n
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), "webhook.workers") {
			t.Fatalf("workers=%d: want webhook.workers error, got %v", n, err)
		}
	}
}

func TestWebhookWorkersYAML(t *testing.T) {
	c := validWebhook(t)
	if err := yaml.Unmarshal([]byte("workers: 8\n"), &c); err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.Workers != 8 {
		t.Fatalf("workers = %d, want 8", c.Workers)
	}
}
