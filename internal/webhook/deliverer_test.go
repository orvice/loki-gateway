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
