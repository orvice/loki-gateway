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
	"github.com/orvice/loki-gateway/internal/lokipush"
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
	return newDispatcherWith(t, url, maxPending, nil)
}

func newDispatcherWith(t *testing.T, url string, maxPending int64, mutate func(*config.WebhookConfig)) *webhook.Dispatcher {
	t.Helper()
	cfg := config.WebhookConfig{
		Enabled:     true,
		URL:         url,
		BearerToken: "tok",
		Match:       map[string]config.LabelValues{"service": {"v2ray"}},
		NodeLabel:   "node_id",
		TimeoutMS:   500,
		Queue: config.WebhookQueue{
			Path:            filepath.Join(t.TempDir(), "q.db"),
			MaxPendingBytes: maxPending,
			MaxFailedBytes:  1 << 20,
		},
		Retry: config.WebhookRetry{InitialBackoffMS: 1, MaxBackoffMS: 10},
	}
	if mutate != nil {
		mutate(&cfg)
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
	byTarget := map[string]lokipush.PushRequest{}
	for _, c := range fwd.snapshot() {
		var req lokipush.PushRequest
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

// strictReceiver mimics the KON-179 contract: the whole batch is validated and
// a single stream that cannot be mapped to a node gets the batch a 400.
func newStrictReceiver(t *testing.T) (*muReceiver, func() []int) {
	r := &muReceiver{}
	var statuses []int
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		var body webhook.PushRequest
		status := http.StatusOK
		if err := json.Unmarshal(b, &body); err != nil {
			status = http.StatusBadRequest
		}
		for _, s := range body.Streams {
			if s.Stream["node_id"] == "" {
				status = http.StatusBadRequest
			}
		}
		r.mu.Lock()
		r.got = append(r.got, webhookPost{id: req.Header.Get("Idempotency-Key"), body: b})
		statuses = append(statuses, status)
		r.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(r.srv.Close)
	return r, func() []int {
		r.mu.Lock()
		defer r.mu.Unlock()
		return append([]int(nil), statuses...)
	}
}

func TestWebhookIsolatesStreamsWithoutNodeLabel(t *testing.T) {
	mu, statuses := newStrictReceiver(t)
	d := newDispatcher(t, mu.srv.URL, 1<<20)
	fwd := &pushForwarderMock{ch: make(chan struct{}, 4)}
	svc := NewPushService(webhookTestLokiCfg(), fwd, nil).WithWebhook(d)

	// Both streams match the webhook filter and the staging rule; only the
	// first can be mapped to a node.
	body := `{"streams":[` +
		`{"stream":{"service":"v2ray","node_id":"n1","env":"staging"},"values":[["1","valid"]]},` +
		`{"stream":{"service":"v2ray","env":"staging"},"values":[["2","no node"]]},` +
		`{"stream":{"service":"v2ray","node_id":"","env":"staging"},"values":[["3","empty node"]]}]}`
	if err := svc.HandlePush(context.Background(), []byte(body), http.Header{}); err != nil {
		t.Fatal(err)
	}

	// The original push is routed to Loki exactly as before: all three streams.
	waitCalls(t, fwd.ch, 1)
	calls := fwd.snapshot()
	if len(calls) != 1 || calls[0].target != "loki-b" {
		t.Fatalf("loki routing changed: %+v", calls)
	}
	var lokiReq lokipush.PushRequest
	if err := json.Unmarshal(calls[0].body, &lokiReq); err != nil || len(lokiReq.Streams) != 3 {
		t.Fatalf("Loki must still receive all 3 streams: %s (%v)", calls[0].body, err)
	}

	// The webhook batch carries only the mappable stream and is accepted.
	deadline := time.Now().Add(2 * time.Second)
	for len(statuses()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if got := statuses(); len(got) != 1 || got[0] != http.StatusOK {
		t.Fatalf("receiver statuses: %v (valid stream must not be rejected with the invalid ones)", got)
	}
	var sent webhook.PushRequest
	if err := json.Unmarshal(mu.posts()[0].body, &sent); err != nil {
		t.Fatal(err)
	}
	if len(sent.Streams) != 1 || sent.Streams[0].Stream["node_id"] != "n1" {
		t.Fatalf("webhook batch: %s", mu.posts()[0].body)
	}
	if _, _, failed, _ := d.Stats(); failed != 0 {
		t.Fatalf("valid streams ended up in the failed bucket")
	}
}

func TestWebhookPushWithOnlyUnmappableStreamsSendsNothing(t *testing.T) {
	mu, statuses := newStrictReceiver(t)
	fwd := &pushForwarderMock{ch: make(chan struct{}, 1)}
	svc := NewPushService(webhookTestLokiCfg(), fwd, nil).WithWebhook(newDispatcher(t, mu.srv.URL, 1<<20))

	body := `{"streams":[{"stream":{"service":"v2ray"},"values":[["1","no node"]]}]}`
	if err := svc.HandlePush(context.Background(), []byte(body), http.Header{}); err != nil {
		t.Fatalf("unmappable streams must not fail the push: %v", err)
	}
	waitCalls(t, fwd.ch, 1)
	time.Sleep(50 * time.Millisecond)
	if n := len(statuses()); n != 0 {
		t.Fatalf("nothing should be sent to the webhook, got %d requests", n)
	}
}

func TestWebhookFailedBucketFullRefusesNewPushAndKeepsRejected(t *testing.T) {
	// Receiver with a wrong-token style permanent rejection.
	var mu sync.Mutex
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	d := newDispatcherWith(t, srv.URL, 1<<20, func(c *config.WebhookConfig) { c.Queue.MaxFailedBytes = 1 })
	fwd := &pushForwarderMock{ch: make(chan struct{}, 4)}
	svc := NewPushService(webhookTestLokiCfg(), fwd, nil).WithWebhook(d)

	// First push is accepted (204) and later permanently rejected by the receiver.
	if err := svc.HandlePush(context.Background(), []byte(mixedPush), http.Header{}); err != nil {
		t.Fatal(err)
	}
	waitCalls(t, fwd.ch, 2)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, failed, _ := d.Stats(); failed == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, _, failed, _ := d.Stats(); failed != 1 {
		t.Fatalf("rejected batch not parked")
	}

	// The failed budget is now exhausted: the next matching push is refused
	// before Loki sees it, and the already accepted batch is untouched.
	err := svc.HandlePush(context.Background(), []byte(mixedPush), http.Header{})
	if !isWebhookUnavailable(err) {
		t.Fatalf("want ErrWebhookUnavailable, got %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(fwd.snapshot()); n != 2 {
		t.Fatalf("refused push reached Loki: %d forwards total", n)
	}
	if _, _, failed, _ := d.Stats(); failed != 1 {
		t.Fatalf("accepted-but-rejected batch must be retained, failed=%d", failed)
	}
	// Non-matching pushes still flow.
	other := []byte(`{"streams":[{"stream":{"service":"nginx"},"values":[["1","x"]]}]}`)
	if err := svc.HandlePush(context.Background(), other, http.Header{}); err != nil {
		t.Fatalf("non-matching push affected: %v", err)
	}
}

type tooLargeCapturer struct{}

func (tooLargeCapturer) Capture([]byte, http.Header) error { return webhook.ErrPayloadTooLarge }

func TestWebhookPayloadTooLargeRefusesBeforeLoki(t *testing.T) {
	fwd := &pushForwarderMock{ch: make(chan struct{}, 1)}
	svc := NewPushService(webhookTestLokiCfg(), fwd, nil).WithWebhook(tooLargeCapturer{})

	err := svc.HandlePush(context.Background(), []byte(mixedPush), http.Header{})
	if !errors.Is(err, ErrWebhookPayloadTooLarge) {
		t.Fatalf("want ErrWebhookPayloadTooLarge, got %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(fwd.snapshot()); n != 0 {
		t.Fatalf("oversized push was forwarded to Loki %d times", n)
	}
}

// Protobuf push through the real dispatcher plus routing: the webhook gets the
// matching stream, Loki routing splits by rule into valid JSON payloads.
func TestWebhookAndRoutingShareOneProtobufDecode(t *testing.T) {
	mu := newMUReceiver(t)
	fwd := &pushForwarderMock{ch: make(chan struct{}, 2)}
	svc := NewPushService(webhookTestLokiCfg(), fwd, nil).WithWebhook(newDispatcher(t, mu.srv.URL, 1<<20))

	body := snappyProtoPush(
		protoStreamSpec{`{service="v2ray", node_id="n1", env="staging"}`, [][]byte{lokiProtoEntry(1700000000, 42, "hit", [2]string{"k", "v"})}},
		protoStreamSpec{`{service="nginx", env="prod"}`, [][]byte{lokiProtoEntry(1700000001, 0, "miss")}},
	)
	if err := svc.HandlePush(context.Background(), body, http.Header{"Content-Type": {"application/x-protobuf"}}); err != nil {
		t.Fatal(err)
	}
	waitCalls(t, fwd.ch, 2)

	byTarget := map[string]lokipush.PushRequest{}
	for _, c := range fwd.snapshot() {
		var req lokipush.PushRequest
		if err := json.Unmarshal(c.body, &req); err != nil {
			t.Fatalf("%s payload is not Loki JSON: %v", c.target, err)
		}
		byTarget[c.target] = req
	}
	if s := byTarget["loki-b"].Streams; len(s) != 1 || s[0].Stream["service"] != "v2ray" ||
		string(s[0].Values[0]) != `["1700000000000000042","hit",{"k":"v"}]` {
		t.Fatalf("loki-b: %+v", byTarget["loki-b"])
	}
	if s := byTarget["loki-a"].Streams; len(s) != 1 || s[0].Stream["service"] != "nginx" {
		t.Fatalf("loki-a: %+v", byTarget["loki-a"])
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
	if err := json.Unmarshal(posts[0].body, &got); err != nil || len(got.Streams) != 1 || got.Streams[0].Stream["node_id"] != "n1" {
		t.Fatalf("webhook payload: %s (%v)", posts[0].body, err)
	}
}
