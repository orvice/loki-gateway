package webhook

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/orvice/loki-gateway/internal/config"
)

func TestClaimNeverHandsOutSameRecordTwice(t *testing.T) {
	q, _ := openTestQueue(t, 1<<20, 1<<20)
	const total = 50
	for i := range total {
		if _, err := q.Enqueue([]byte(fmt.Sprintf("p%d", i))); err != nil {
			t.Fatal(err)
		}
	}

	var mu sync.Mutex
	seen := map[uint64]int{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				rec, found, _, err := q.Claim(time.Now())
				if err != nil {
					t.Error(err)
					return
				}
				if !found {
					return
				}
				mu.Lock()
				seen[rec.Seq]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if len(seen) != total {
		t.Fatalf("claimed %d distinct records, want %d", len(seen), total)
	}
	for seq, n := range seen {
		if n != 1 {
			t.Fatalf("record %d claimed %d times", seq, n)
		}
	}
	if _, found, _, _ := q.Claim(time.Now()); found {
		t.Fatal("everything is in flight; nothing more may be claimed")
	}
}

func TestClaimReleasedByAckFailDeferRelease(t *testing.T) {
	q, _ := openTestQueue(t, 1<<20, 1<<20)
	for _, p := range []string{"ack", "fail", "defer", "release"} {
		if _, err := q.Enqueue([]byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	recs := map[string]Record{}
	for range 4 {
		rec, found, _, err := q.Claim(time.Now())
		if err != nil || !found {
			t.Fatalf("claim: found=%v err=%v", found, err)
		}
		recs[string(rec.Payload)] = rec
	}
	if _, found, _, _ := q.Claim(time.Now()); found {
		t.Fatal("all four are in flight")
	}

	if err := q.Ack(recs["ack"].Seq); err != nil {
		t.Fatal(err)
	}
	if err := q.Fail(recs["fail"].Seq, 400, "bad"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := q.Defer(recs["defer"].Seq, 1, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Deferred in the future: not claimable now, claimable once due.
	if _, found, wakeAt, _ := q.Claim(now); found || wakeAt.IsZero() {
		t.Fatalf("deferred record must be backed off, found=%v wakeAt=%v", found, wakeAt)
	}
	got, found, _, _ := q.Claim(now.Add(2 * time.Hour))
	if !found || string(got.Payload) != "defer" || got.Attempts != 1 {
		t.Fatalf("deferred record not claimable when due: %+v found=%v", got, found)
	}
	q.Release(got.Seq)

	q.Release(recs["release"].Seq)
	// "release" is immediately claimable again, unchanged.
	again, found, _, _ := q.Claim(now)
	if !found || string(again.Payload) != "release" || again.ID != recs["release"].ID {
		t.Fatalf("released record not claimable again: %+v found=%v", again, found)
	}
}

func TestNextIgnoresClaimButSkipsInflight(t *testing.T) {
	q, _ := openTestQueue(t, 1<<20, 1<<20)
	_, _ = q.Enqueue([]byte("a"))
	_, _ = q.Enqueue([]byte("b"))
	a, _, _, _ := q.Claim(time.Now())
	if string(a.Payload) != "a" {
		t.Fatalf("got %q", a.Payload)
	}
	// Peeking does not claim and skips what is lent out.
	for range 2 {
		b, found, _, _ := q.Next(time.Now())
		if !found || string(b.Payload) != "b" {
			t.Fatalf("peek = %q found=%v", b.Payload, found)
		}
	}
}

func TestMultiWorkerDeliversConcurrently(t *testing.T) {
	const workers, total = 8, 24
	var inflight, maxInflight atomic.Int32
	mu := newMUMock(t, func(m *muMock, w http.ResponseWriter, _ *http.Request, rec received) {
		n := inflight.Add(1)
		for {
			cur := maxInflight.Load()
			if n <= cur || maxInflight.CompareAndSwap(cur, n) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		inflight.Add(-1)
		m.apply(rec)
		w.WriteHeader(http.StatusOK)
	})
	q, _ := openTestQueue(t, 1<<20, 1<<20)
	for i := range total {
		if _, err := q.Enqueue([]byte(fmt.Sprintf(`{"n":%d}`, i))); err != nil {
			t.Fatal(err)
		}
	}
	cfg := testWebhookCfg(mu.srv.URL)
	cfg.Workers = workers
	cfg.TimeoutMS = 2000
	startWorkers(t, q, cfg)

	eventually(t, "queue drained", func() bool { return pendingCount(q) == 0 })

	reqs, applied := mu.snapshot()
	if len(reqs) != total || len(applied) != total {
		t.Fatalf("requests=%d applied=%d, want %d each (no duplicate delivery)", len(reqs), len(applied), total)
	}
	if got := maxInflight.Load(); got < 2 {
		t.Fatalf("max concurrent requests = %d, want real concurrency", got)
	}
}

func TestMultiWorkerFailuresDoNotBlockOthers(t *testing.T) {
	var flakyHits, slowHits atomic.Int32
	mu := newMUMock(t, func(m *muMock, w http.ResponseWriter, _ *http.Request, rec received) {
		switch rec.body {
		case "reject":
			w.WriteHeader(http.StatusBadRequest)
		case "flaky":
			if flakyHits.Add(1) < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			m.apply(rec)
			w.WriteHeader(http.StatusOK)
		case "slow":
			// First attempt is slower than the client timeout: retried as a timeout.
			if slowHits.Add(1) == 1 {
				time.Sleep(300 * time.Millisecond)
			}
			m.apply(rec)
			w.WriteHeader(http.StatusOK)
		default:
			m.apply(rec)
			w.WriteHeader(http.StatusOK)
		}
	})
	q, _ := openTestQueue(t, 1<<20, 1<<20)
	if _, err := q.Enqueue([]byte("reject")); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Enqueue([]byte("flaky")); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Enqueue([]byte("slow")); err != nil {
		t.Fatal(err)
	}
	const good = 20
	for i := range good {
		if _, err := q.Enqueue([]byte(fmt.Sprintf("ok%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	cfg := testWebhookCfg(mu.srv.URL)
	cfg.Workers = 4
	cfg.TimeoutMS = 100
	startWorkers(t, q, cfg)

	eventually(t, "queue drained", func() bool { return pendingCount(q) == 0 })

	_, applied := mu.snapshot()
	bodies := map[string]bool{}
	for _, b := range applied {
		bodies[b] = true
	}
	for i := range good {
		if !bodies[fmt.Sprintf("ok%d", i)] {
			t.Fatalf("ok%d was not delivered", i)
		}
	}
	if !bodies["flaky"] {
		t.Fatal("5xx batch must be retried until accepted")
	}
	if !bodies["slow"] {
		t.Fatal("timed-out batch must be retried until accepted")
	}
	if bodies["reject"] {
		t.Fatal("4xx batch must not be applied")
	}

	failed, err := q.Failed()
	if err != nil {
		t.Fatal(err)
	}
	if len(failed) != 1 || string(failed[0].Payload) != "reject" || failed[0].Status != 400 {
		t.Fatalf("failed bucket = %+v, want exactly the 400 batch", failed)
	}
}

func TestMultiWorkerCloseWhileDelivering(t *testing.T) {
	started := make(chan struct{}, 16)
	release := make(chan struct{})
	mu := newMUMock(t, func(m *muMock, w http.ResponseWriter, r *http.Request, rec received) {
		started <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		m.apply(rec)
		w.WriteHeader(http.StatusOK)
	})
	q, _ := openTestQueue(t, 1<<20, 1<<20)
	const total = 10
	for i := range total {
		if _, err := q.Enqueue([]byte(fmt.Sprintf("p%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	cfg := testWebhookCfg(mu.srv.URL)
	cfg.Workers = 4
	cfg.TimeoutMS = 5000

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		NewDeliverer(q, cfg, nil).RunWorkers(ctx)
		close(done)
	}()
	for range 4 {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("workers did not all start delivering")
		}
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("RunWorkers did not return after cancel")
	}
	close(release)

	// Interrupted batches stay queued, unchanged, and are claimable again.
	if got := pendingCount(q); got != total {
		t.Fatalf("pending = %d, want %d (nothing acked, nothing lost)", got, total)
	}
	n := 0
	for {
		_, found, _, err := q.Claim(time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if !found {
			break
		}
		n++
	}
	if n != total {
		t.Fatalf("claimable after shutdown = %d, want %d", n, total)
	}
}

func TestDispatcherCloseWaitsForAllWorkers(t *testing.T) {
	mu := newMUMock(t, acceptAll)
	cfg := testWebhookCfg(mu.srv.URL)
	cfg.Workers = 6
	cfg.Queue.Path = t.TempDir() + "/q.db"
	cfg.Queue.MaxPendingBytes = 1 << 20
	cfg.Queue.MaxFailedBytes = 1 << 20
	d, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 30 {
		if _, err := d.queue.Enqueue([]byte(fmt.Sprintf("p%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func startWorkers(t *testing.T, q *Queue, cfg config.WebhookConfig) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		NewDeliverer(q, cfg, nil).RunWorkers(ctx)
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })
}
