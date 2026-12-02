package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/snappy"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/orvice/loki-gateway/internal/config"
	"github.com/orvice/loki-gateway/internal/webhook"
)

type muReceiver struct {
	srv *httptest.Server
	mu  sync.Mutex
	got []webhookPost
}

type webhookPost struct {
	id, auth string
	body     []byte
}

func newMUReceiver(t *testing.T) *muReceiver {
	r := &muReceiver{}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.got = append(r.got, webhookPost{id: req.Header.Get("Idempotency-Key"), auth: req.Header.Get("Authorization"), body: b})
		r.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *muReceiver) posts() []webhookPost {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]webhookPost(nil), r.got...)
}

func newDispatcher(t *testing.T, url string, maxPending int64) *webhook.Dispatcher {
	t.Helper()
	cfg := config.WebhookConfig{
		Enabled:     true,
		URL:         url,
		BearerToken: "tok",
		Match:       map[string]string{"service": "v2ray"},
		NodeLabel:   "node_id",
		TimeoutMS:   500,
		Queue: config.WebhookQueue{
			Path:            filepath.Join(t.TempDir(), "q.db"),
			MaxPendingBytes: maxPending,
			MaxFailedBytes:  1 << 20,
		},
		Retry: config.WebhookRetry{InitialBackoffMS: 1, MaxBackoffMS: 10},
	}
	d, err := webhook.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func webhookTestLokiCfg() config.LokiConfig {
	return config.LokiConfig{
		DefaultTarget: "loki-a",
		Targets: []config.LokiTarget{
			{Name: "loki-a", URL: "http://a", TimeoutMS: 1000},
			{Name: "loki-b", URL: "http://b", TimeoutMS: 1000},
		},
		Rules: []config.RouteRule{{Name: "staging", Match: map[string]string{"env": "staging"}, Target: "loki-b"}},
	}
}

const mixedPush = `{"streams":[` +
	`{"stream":{"service":"v2ray","node_id":"n1","env":"staging"},"values":[["1700000000123456789","hit"]]},` +
	`{"stream":{"service":"nginx","env":"prod"},"values":[["2","miss"]]}]}`

func TestWebhookMixedPushSplitsAcrossLokiAndWebhook(t *testing.T) {
	mu := newMUReceiver(t)
	fwd := &pushForwarderMock{ch: make(chan struct{}, 2)}
	svc := NewPushService(webhookTestLokiCfg(), fwd, nil).WithWebhook(newDispatcher(t, mu.srv.URL, 1<<20))

	if err := svc.HandlePush(context.Background(), []byte(mixedPush), http.Header{"Content-Type": {"application/json"}}); err != nil {
		t.Fatal(err)
	}
	waitCalls(t, fwd.ch, 2)

	// Loki routing is unchanged: matched stream follows its rule, the other goes to default.
	byTarget := map[string]pushRequest{}
	for _, c := range fwd.snapshot() {
		var req pushRequest
		if err := json.Unmarshal(c.body, &req); err != nil {
			t.Fatal(err)
		}
		byTarget[c.target] = req
	}
	if len(byTarget["loki-b"].Streams) != 1 || byTarget["loki-b"].Streams[0].Stream["service"] != "v2ray" {
		t.Fatalf("loki-b: %+v", byTarget["loki-b"])
	}
	if len(byTarget["loki-a"].Streams) != 1 || byTarget["loki-a"].Streams[0].Stream["service"] != "nginx" {
		t.Fatalf("loki-a: %+v", byTarget["loki-a"])
	}

	// The webhook sees only the matching stream, with original timestamp.
	deadline := time.Now().Add(2 * time.Second)
	for len(mu.posts()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	posts := mu.posts()
	if len(posts) != 1 || posts[0].auth != "Bearer tok" || posts[0].id == "" {
		t.Fatalf("webhook posts: %+v", posts)
	}
	var got webhook.PushRequest
	if err := json.Unmarshal(posts[0].body, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Streams) != 1 || got.Streams[0].Stream["node_id"] != "n1" ||
		string(got.Streams[0].Values[0]) != `["1700000000123456789","hit"]` {
		t.Fatalf("webhook payload: %s", posts[0].body)
	}
}

func TestWebhookNonMatchingPushOnlyGoesToLoki(t *testing.T) {
	mu := newMUReceiver(t)
	fwd := &pushForwarderMock{ch: make(chan struct{}, 1)}
	svc := NewPushService(webhookTestLokiCfg(), fwd, nil).WithWebhook(newDispatcher(t, mu.srv.URL, 1<<20))

	body := []byte(`{"streams":[{"stream":{"service":"nginx"},"values":[["1","x"]]}]}`)
	if err := svc.HandlePush(context.Background(), body, http.Header{}); err != nil {
		t.Fatal(err)
	}
	waitCalls(t, fwd.ch, 1)
	time.Sleep(50 * time.Millisecond)
	if n := len(mu.posts()); n != 0 {
		t.Fatalf("non-matching push reached webhook: %d", n)
	}
}

func TestWebhookQueueFullRefusesMatchingPushBeforeAnyForward(t *testing.T) {
	mu := newMUReceiver(t)
	fwd := &pushForwarderMock{ch: make(chan struct{}, 4)}
	// Budget too small for any matched batch.
	svc := NewPushService(webhookTestLokiCfg(), fwd, nil).WithWebhook(newDispatcher(t, mu.srv.URL, 8))

	err := svc.HandlePush(context.Background(), []byte(mixedPush), http.Header{})
	if err == nil || err != nil && !isWebhookUnavailable(err) {
		t.Fatalf("want ErrWebhookUnavailable, got %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(fwd.snapshot()); n != 0 {
		t.Fatalf("whole push must be refused, but %d Loki forwards happened", n)
	}

	// A push with no webhook-matching streams is not subject to backpressure.
	other := []byte(`{"streams":[{"stream":{"service":"nginx"},"values":[["1","x"]]}]}`)
	if err := svc.HandlePush(context.Background(), other, http.Header{}); err != nil {
		t.Fatalf("non-matching push affected by webhook backpressure: %v", err)
	}
	waitCalls(t, fwd.ch, 1)
}

func TestWebhookPersistFailureRefusesMatchingPush(t *testing.T) {
	mu := newMUReceiver(t)
	fwd := &pushForwarderMock{ch: make(chan struct{}, 4)}
	d := newDispatcher(t, mu.srv.URL, 1<<20)
	svc := NewPushService(webhookTestLokiCfg(), fwd, nil).WithWebhook(d)
	if err := d.Close(); err != nil { // queue file becomes unwritable
		t.Fatal(err)
	}

	err := svc.HandlePush(context.Background(), []byte(mixedPush), http.Header{})
	if !isWebhookUnavailable(err) {
		t.Fatalf("want ErrWebhookUnavailable, got %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(fwd.snapshot()); n != 0 {
		t.Fatalf("forwarded %d times despite persistence failure", n)
	}
}

func TestWebhookProtobufPushDeliveredAsLokiJSON(t *testing.T) {
	mu := newMUReceiver(t)
	fwd := &pushForwarderMock{ch: make(chan struct{}, 1)}
	svc := NewPushService(webhookTestLokiCfg(), fwd, nil).WithWebhook(newDispatcher(t, mu.srv.URL, 1<<20))

	var ts, entry, stream, req []byte
	ts = protowire.AppendTag(ts, 1, protowire.VarintType)
	ts = protowire.AppendVarint(ts, 1700000000)
	ts = protowire.AppendTag(ts, 2, protowire.VarintType)
	ts = protowire.AppendVarint(ts, 42)
	entry = protowire.AppendTag(entry, 1, protowire.BytesType)
	entry = protowire.AppendBytes(entry, ts)
	entry = protowire.AppendTag(entry, 2, protowire.BytesType)
	entry = protowire.AppendString(entry, "proto line")
	stream = protowire.AppendTag(stream, 1, protowire.BytesType)
	stream = protowire.AppendString(stream, `{node_id="n9", service="v2ray"}`)
	stream = protowire.AppendTag(stream, 2, protowire.BytesType)
	stream = protowire.AppendBytes(stream, entry)
	req = protowire.AppendTag(req, 1, protowire.BytesType)
	req = protowire.AppendBytes(req, stream)

	body := snappy.Encode(nil, req)
	h := http.Header{"Content-Type": {"application/x-protobuf"}}
	if err := svc.HandlePush(context.Background(), body, h); err != nil {
		t.Fatal(err)
	}

	// Loki forwarding is untouched: raw body to the default target as before.
	waitCalls(t, fwd.ch, 1)
	if c := fwd.snapshot()[0]; c.target != "loki-a" || string(c.body) != string(body) {
		t.Fatalf("loki forward changed: target=%s", c.target)
	}

	deadline := time.Now().Add(2 * time.Second)
	for len(mu.posts()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	posts := mu.posts()
	if len(posts) != 1 {
		t.Fatalf("want 1 webhook post, got %d", len(posts))
	}
	var got webhook.PushRequest
	if err := json.Unmarshal(posts[0].body, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Streams) != 1 || got.Streams[0].Stream["node_id"] != "n9" ||
		string(got.Streams[0].Values[0]) != `["1700000000000000042","proto line"]` {
		t.Fatalf("webhook payload: %s", posts[0].body)
	}
}

func TestWebhookUndecodableBodyStillFallsBackToLoki(t *testing.T) {
	mu := newMUReceiver(t)
	fwd := &pushForwarderMock{ch: make(chan struct{}, 1)}
	svc := NewPushService(webhookTestLokiCfg(), fwd, nil).WithWebhook(newDispatcher(t, mu.srv.URL, 1<<20))

	h := http.Header{"Content-Encoding": {"br"}}
	if err := svc.HandlePush(context.Background(), []byte("opaque"), h); err != nil {
		t.Fatalf("undecodable body must keep the default-forward behaviour: %v", err)
	}
	waitCalls(t, fwd.ch, 1)
	if n := len(mu.posts()); n != 0 {
		t.Fatalf("undecodable body reached webhook")
	}
}

func isWebhookUnavailable(err error) bool {
	return err != nil && errors.Is(err, ErrWebhookUnavailable)
}
