package webhook

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/orvice/loki-gateway/internal/config"
)

type received struct {
	id, auth, contentType string
	body                  string
}

// muMock is a stand-in for the MU Server endpoint. It applies each delivery ID
// once, like the real receiver is required to.
type muMock struct {
	srv *httptest.Server

	mu       sync.Mutex
	requests []received
	applied  map[string]string // id -> body
	handler  func(m *muMock, w http.ResponseWriter, r *http.Request, rec received)
}

func newMUMock(t *testing.T, h func(m *muMock, w http.ResponseWriter, r *http.Request, rec received)) *muMock {
	m := &muMock{applied: map[string]string{}, handler: h}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rec := received{
			id:          r.Header.Get("Idempotency-Key"),
			auth:        r.Header.Get("Authorization"),
			contentType: r.Header.Get("Content-Type"),
			body:        string(b),
		}
		m.mu.Lock()
		m.requests = append(m.requests, rec)
		m.mu.Unlock()
		m.handler(m, w, r, rec)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

// apply records the batch the first time an ID is seen.
func (m *muMock) apply(rec received) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.applied[rec.id]; !ok {
		m.applied[rec.id] = rec.body
	}
}

func (m *muMock) snapshot() ([]received, map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	reqs := append([]received(nil), m.requests...)
	applied := map[string]string{}
	for k, v := range m.applied {
		applied[k] = v
	}
	return reqs, applied
}

func acceptAll(m *muMock, w http.ResponseWriter, _ *http.Request, rec received) {
	m.apply(rec)
	w.WriteHeader(http.StatusOK)
}

func testWebhookCfg(url string) config.WebhookConfig {
	return config.WebhookConfig{
		Enabled:     true,
		URL:         url,
		BearerToken: "tok",
		TimeoutMS:   200,
		Retry:       config.WebhookRetry{InitialBackoffMS: 1, MaxBackoffMS: 20},
	}
}

func startDeliverer(t *testing.T, q *Queue, cfg config.WebhookConfig) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		NewDeliverer(q, cfg, nil).Run(ctx)
		close(done)
	}()
	var once sync.Once
	stop = func() { once.Do(func() { cancel(); <-done }) }
	t.Cleanup(stop)
	return stop
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func pendingCount(q *Queue) int { n, _, _, _ := q.Stats(); return n }

func TestDeliverSendsAuthIDAndLokiJSON(t *testing.T) {
	mu := newMUMock(t, acceptAll)
	q, _ := openTestQueue(t, 1<<20, 1<<20)
	payload := `{"streams":[{"stream":{"service":"v2ray","node_id":"n1"},"values":[["1700000000123456789","line"]]}]}`
	id, err := q.Enqueue([]byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	startDeliverer(t, q, testWebhookCfg(mu.srv.URL))

	eventually(t, "ack", func() bool { return pendingCount(q) == 0 })
	reqs, applied := mu.snapshot()
	if len(reqs) != 1 {
		t.Fatalf("want 1 request, got %d", len(reqs))
	}
	r := reqs[0]
	if r.auth != "Bearer tok" || r.contentType != "application/json" || r.id != id {
		t.Fatalf("headers: %+v (want id %s)", r, id)
	}
	if applied[id] != payload {
		t.Fatalf("body not delivered verbatim: %s", applied[id])
	}
}

func TestRetriesTransientFailuresWithSameID(t *testing.T) {
	var calls int
	mu := newMUMock(t, func(m *muMock, w http.ResponseWriter, _ *http.Request, rec received) {
		m.mu.Lock()
		calls++
		n := calls
		m.mu.Unlock()
		switch n {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			m.apply(rec)
			w.WriteHeader(http.StatusNoContent)
		}
	})
	q, _ := openTestQueue(t, 1<<20, 1<<20)
	id, _ := q.Enqueue([]byte(`{"streams":[]}`))
	startDeliverer(t, q, testWebhookCfg(mu.srv.URL))

	eventually(t, "ack after retries", func() bool { return pendingCount(q) == 0 })
	reqs, applied := mu.snapshot()
	if len(reqs) != 3 {
		t.Fatalf("want 3 attempts, got %d", len(reqs))
	}
	for _, r := range reqs {
		if r.id != id {
			t.Fatalf("delivery ID changed between retries: %s vs %s", r.id, id)
		}
	}
	if len(applied) != 1 {
		t.Fatalf("batch applied %d times", len(applied))
	}
}

func TestLostResponseIsRedeliveredAndAppliedOnce(t *testing.T) {
	first := true
	mu := newMUMock(t, func(m *muMock, w http.ResponseWriter, r *http.Request, rec received) {
		m.mu.Lock()
		lose := first
		first = false
		m.mu.Unlock()
		m.apply(rec) // the receiver durably stored it...
		if lose {
			// ...but the response never arrives before the client timeout.
			select {
			case <-time.After(time.Second):
			case <-r.Context().Done():
			}
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	q, _ := openTestQueue(t, 1<<20, 1<<20)
	id, _ := q.Enqueue([]byte(`{"streams":[]}`))
	cfg := testWebhookCfg(mu.srv.URL)
	cfg.TimeoutMS = 50
	startDeliverer(t, q, cfg)

	eventually(t, "ack after lost response", func() bool { return pendingCount(q) == 0 })
	reqs, applied := mu.snapshot()
	if len(reqs) != 2 || reqs[0].id != id || reqs[1].id != id {
		t.Fatalf("want 2 deliveries with the same ID, got %+v", reqs)
	}
	if len(applied) != 1 {
		t.Fatalf("receiver applied the batch %d times", len(applied))
	}
}

func TestGatewayRestartResumesWithSameID(t *testing.T) {
	var up bool
	mu := newMUMock(t, func(m *muMock, w http.ResponseWriter, _ *http.Request, rec received) {
		m.mu.Lock()
		ok := up
		m.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		m.apply(rec)
		w.WriteHeader(http.StatusOK)
	})
	q, path := openTestQueue(t, 1<<20, 1<<20)
	id, _ := q.Enqueue([]byte(`{"streams":[{"stream":{"a":"b"},"values":[["1","x"]]}]}`))
	stop := startDeliverer(t, q, testWebhookCfg(mu.srv.URL))
	eventually(t, "first failed attempt", func() bool { r, _ := mu.snapshot(); return len(r) >= 1 })

	// "Crash": stop delivering and reopen the same file with a fresh queue.
	stop()
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	mu.mu.Lock()
	up = true
	mu.mu.Unlock()

	q2, err := OpenQueue(path, 1<<20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer q2.Close()
	startDeliverer(t, q2, testWebhookCfg(mu.srv.URL))
	eventually(t, "delivery after restart", func() bool { return pendingCount(q2) == 0 })

	_, applied := mu.snapshot()
	if _, ok := applied[id]; !ok || len(applied) != 1 {
		t.Fatalf("expected batch applied once under original ID %s, got %v", id, applied)
	}
}

func TestPermanentRejectionParksBatchAndContinues(t *testing.T) {
	mu := newMUMock(t, func(m *muMock, w http.ResponseWriter, _ *http.Request, rec received) {
		if strings.Contains(rec.body, "poison") {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		m.apply(rec)
		w.WriteHeader(http.StatusOK)
	})
	q, _ := openTestQueue(t, 1<<20, 1<<20)
	badID, _ := q.Enqueue([]byte(`{"poison":true}`))
	goodID, _ := q.Enqueue([]byte(`{"good":true}`))
	startDeliverer(t, q, testWebhookCfg(mu.srv.URL))

	eventually(t, "queue drained", func() bool { return pendingCount(q) == 0 })
	reqs, applied := mu.snapshot()
	badAttempts := 0
	for _, r := range reqs {
		if r.id == badID {
			badAttempts++
		}
	}
	if badAttempts != 1 {
		t.Fatalf("permanently rejected batch must not be retried, attempts=%d", badAttempts)
	}
	if _, ok := applied[goodID]; !ok {
		t.Fatalf("later batch was not delivered")
	}
	failed, _ := q.Failed()
	if len(failed) != 1 || failed[0].ID != badID || failed[0].Status != 422 {
		t.Fatalf("failed bucket: %+v", failed)
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	mu := newMUMock(t, func(m *muMock, w http.ResponseWriter, r *http.Request, rec received) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	})
	q, _ := openTestQueue(t, 1<<20, 1<<20)
	q.Enqueue([]byte(`{"streams":[]}`))
	startDeliverer(t, q, testWebhookCfg(mu.srv.URL))
	eventually(t, "parked", func() bool { _, _, f, _ := q.Stats(); return f == 1 })
	if reqs, _ := mu.snapshot(); len(reqs) != 1 {
		t.Fatalf("redirect was followed: %d requests", len(reqs))
	}
}

func TestBackedOffBatchDoesNotBlockLaterBatches(t *testing.T) {
	mu := newMUMock(t, func(m *muMock, w http.ResponseWriter, _ *http.Request, rec received) {
		if strings.Contains(rec.body, "flaky") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		m.apply(rec)
		w.WriteHeader(http.StatusOK)
	})
	q, _ := openTestQueue(t, 1<<20, 1<<20)
	q.Enqueue([]byte(`{"flaky":true}`))
	goodID, _ := q.Enqueue([]byte(`{"good":true}`))
	cfg := testWebhookCfg(mu.srv.URL)
	cfg.Retry = config.WebhookRetry{InitialBackoffMS: 10_000, MaxBackoffMS: 10_000}
	startDeliverer(t, q, cfg)

	eventually(t, "good batch delivered", func() bool { _, a := mu.snapshot(); _, ok := a[goodID]; return ok })
	if pendingCount(q) != 1 {
		t.Fatalf("flaky batch should remain queued, pending=%d", pendingCount(q))
	}
}

func TestBackoffSchedule(t *testing.T) {
	d := NewDeliverer(nil, config.WebhookConfig{
		TimeoutMS: 1000,
		Retry:     config.WebhookRetry{InitialBackoffMS: 100, MaxBackoffMS: 1000},
	}, nil)
	want := []time.Duration{100, 200, 400, 800, 1000, 1000}
	for i, w := range want {
		if got := d.backoff(i + 1); got != w*time.Millisecond {
			t.Errorf("attempt %d: got %v want %v", i+1, got, w*time.Millisecond)
		}
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"", 0},
		{"30", 30 * time.Second},
		{" 5 ", 5 * time.Second},
		{"0", 0},
		{"-4", 0},
		{"soon", 0},
		{now.Add(90 * time.Second).Format(http.TimeFormat), 90 * time.Second},
		{now.Add(-time.Minute).Format(http.TimeFormat), 0},
		{"99999999999999999", maxRetryAfter},  // no overflow
		{"Sunday, 06-Nov-94 08:49:37 GMT", 0}, // obsolete RFC 850 format, in the past
	}
	for _, tc := range cases {
		if got := parseRetryAfter(tc.in, now); got != tc.want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestRetryAfterIsAFloorNotCappedByMaxBackoff(t *testing.T) {
	now := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	d := NewDeliverer(nil, config.WebhookConfig{
		TimeoutMS: 1000,
		Retry:     config.WebhookRetry{InitialBackoffMS: 10, MaxBackoffMS: 20},
	}, nil)
	d.now = func() time.Time { return now }

	// Far above max_backoff_ms.
	if got := d.retryAt(1, 5*time.Minute); got.Before(now.Add(5 * time.Minute)) {
		t.Fatalf("retry scheduled at +%v, earlier than the receiver's 5m", got.Sub(now))
	}
	// Retry-After shorter than the backoff does not shorten the backoff.
	if got := d.retryAt(1, time.Millisecond); got != now.Add(10*time.Millisecond) {
		t.Fatalf("backoff shortened: +%v", got.Sub(now))
	}
}

func retryAfterRoundTrip(t *testing.T, header func(first time.Time) string, notBefore func(first time.Time) time.Time) {
	t.Helper()
	var times []time.Time
	mu := newMUMock(t, func(m *muMock, w http.ResponseWriter, _ *http.Request, rec received) {
		m.mu.Lock()
		times = append(times, time.Now())
		n := len(times)
		first := times[0]
		m.mu.Unlock()
		if n == 1 {
			w.Header().Set("Retry-After", header(first))
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		m.apply(rec)
		w.WriteHeader(http.StatusOK)
	})
	q, _ := openTestQueue(t, 1<<20, 1<<20)
	q.Enqueue([]byte(`{"streams":[]}`))
	cfg := testWebhookCfg(mu.srv.URL) // max backoff 20ms: far below the requested wait
	startDeliverer(t, q, cfg)

	eventually(t, "delivered after Retry-After", func() bool { return pendingCount(q) == 0 })
	mu.mu.Lock()
	defer mu.mu.Unlock()
	if len(times) != 2 {
		t.Fatalf("want 2 attempts, got %d", len(times))
	}
	if limit := notBefore(times[0]); times[1].Before(limit) {
		t.Fatalf("retried %v before the receiver allowed", limit.Sub(times[1]))
	}
}

func TestRetryAfterSecondsDelaysRetry(t *testing.T) {
	retryAfterRoundTrip(t,
		func(time.Time) string { return "1" },
		func(first time.Time) time.Time { return first.Add(time.Second) })
}

func TestRetryAfterHTTPDateDelaysRetry(t *testing.T) {
	var target time.Time
	retryAfterRoundTrip(t,
		func(first time.Time) string {
			target = first.Add(1500 * time.Millisecond).UTC().Truncate(time.Second) // dates have 1s resolution
			return target.Format(http.TimeFormat)
		},
		func(time.Time) time.Time { return target })
}

// runDeliverer runs a deliverer on a fixed fake clock until stop is called.
func runDeliverer(t *testing.T, q *Queue, cfg config.WebhookConfig, now time.Time) (stop func()) {
	t.Helper()
	d := NewDeliverer(q, cfg, nil)
	d.now = func() time.Time { return now }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	var once sync.Once
	stop = func() { once.Do(func() { cancel(); <-done }) }
	t.Cleanup(stop)
	return stop
}

func TestRetryAfterSurvivesGatewayRestart(t *testing.T) {
	var (
		mu0       sync.Mutex
		throttle  = true
		throttled int
	)
	mu := newMUMock(t, func(m *muMock, w http.ResponseWriter, _ *http.Request, rec received) {
		mu0.Lock()
		limited := throttle
		if limited {
			throttled++
		}
		mu0.Unlock()
		if limited {
			w.Header().Set("Retry-After", "600")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		m.apply(rec)
		w.WriteHeader(http.StatusOK)
	})
	cfg := testWebhookCfg(mu.srv.URL)
	t0 := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)

	q, path := openTestQueue(t, 1<<20, 1<<20)
	id, _ := q.Enqueue([]byte(`{"streams":[{"stream":{"node_id":"n1"},"values":[["1","x"]]}]}`))

	// Run 1: the receiver answers 429 + Retry-After: 600.
	stop := runDeliverer(t, q, cfg, t0)
	eventually(t, "429", func() bool { r, _ := mu.snapshot(); return len(r) == 1 })
	eventually(t, "retry schedule persisted", func() bool {
		_, found, wakeAt, _ := q.Next(t0)
		return !found && wakeAt.Equal(t0.Add(600*time.Second))
	})
	stop()
	_ = q.Close()

	// The receiver recovers, and the gateway restarts on the same queue file.
	mu0.Lock()
	throttle = false
	mu0.Unlock()
	q2, err := OpenQueue(path, 1<<20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer q2.Close()

	// Run 2: 599s after the 429 the batch is not yet due, so nothing is sent.
	stop = runDeliverer(t, q2, cfg, t0.Add(599*time.Second))
	time.Sleep(200 * time.Millisecond)
	stop()
	if reqs, _ := mu.snapshot(); len(reqs) != 1 {
		t.Fatalf("sent %d requests; the restarted gateway ignored Retry-After", len(reqs))
	}
	if pendingCount(q2) != 1 {
		t.Fatalf("batch must stay queued, pending=%d", pendingCount(q2))
	}

	// Run 3: once the 600s have passed it is delivered under the original ID.
	runDeliverer(t, q2, cfg, t0.Add(601*time.Second))
	eventually(t, "delivery after Retry-After", func() bool { return pendingCount(q2) == 0 })
	reqs, applied := mu.snapshot()
	if len(reqs) != 2 || reqs[1].id != id {
		t.Fatalf("want 2nd request with original ID %s, got %+v", id, reqs)
	}
	if _, ok := applied[id]; !ok || len(applied) != 1 {
		t.Fatalf("batch not applied exactly once: %v", applied)
	}
}
