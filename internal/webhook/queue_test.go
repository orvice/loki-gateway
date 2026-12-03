package webhook

import (
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func openTestQueue(t *testing.T, maxPending, maxFailed int64) (*Queue, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "webhook.db")
	q, err := OpenQueue(path, maxPending, maxFailed)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = q.Close() })
	return q, path
}

// first returns the oldest pending record whatever its retry schedule.
func first(q *Queue) (Record, bool, error) {
	rec, found, _, err := q.Next(time.Now().Add(100 * 365 * 24 * time.Hour))
	return rec, found, err
}

func TestQueueSurvivesReopenWithSameID(t *testing.T) {
	q, path := openTestQueue(t, 1<<20, 1<<20)
	id, err := q.Enqueue([]byte("payload-1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}

	q2, err := OpenQueue(path, 1<<20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer q2.Close()
	rec, found, err := first(q2)
	if err != nil || !found {
		t.Fatalf("record lost across restart: %v %v", found, err)
	}
	if rec.ID != id || string(rec.Payload) != "payload-1" {
		t.Fatalf("record changed across restart: %+v (want id %s)", rec, id)
	}
	if n, b, _, _ := q2.Stats(); n != 1 || b != int64(len("payload-1")) {
		t.Fatalf("counters not rebuilt: %d %d", n, b)
	}
}

func TestQueueFIFOAndAck(t *testing.T) {
	q, _ := openTestQueue(t, 1<<20, 1<<20)
	for _, p := range []string{"a", "b", "c"} {
		if _, err := q.Enqueue([]byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for {
		rec, found, err := first(q)
		if err != nil {
			t.Fatal(err)
		}
		if !found {
			break
		}
		got = append(got, string(rec.Payload))
		if err := q.Ack(rec.Seq); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(got, "") != "abc" {
		t.Fatalf("order: %v", got)
	}
	if n, b, _, _ := q.Stats(); n != 0 || b != 0 {
		t.Fatalf("counters after drain: %d %d", n, b)
	}
}

func TestQueueFullThenSpaceFreedByAck(t *testing.T) {
	q, _ := openTestQueue(t, 10, 100)
	if _, err := q.Enqueue([]byte("123456")); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Enqueue([]byte("12345")); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("want ErrQueueFull, got %v", err)
	}
	// A refused enqueue must not leave anything behind.
	if n, _, _, _ := q.Stats(); n != 1 {
		t.Fatalf("pending after refusal: %d", n)
	}
	rec, _, _ := first(q)
	if err := q.Ack(rec.Seq); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Enqueue([]byte("12345")); err != nil {
		t.Fatalf("enqueue after ack: %v", err)
	}
}

func TestQueuePersistFailure(t *testing.T) {
	q, _ := openTestQueue(t, 1<<20, 1<<20)
	if err := q.Close(); err != nil { // simulates the store becoming unusable
		t.Fatal(err)
	}
	_, err := q.Enqueue([]byte("x"))
	if !errors.Is(err, ErrPersist) {
		t.Fatalf("want ErrPersist, got %v", err)
	}
	if n, _, _, _ := q.Stats(); n != 0 {
		t.Fatalf("failed write must not be counted: %d", n)
	}
}

func TestQueueFailKeepsRecordAndRequeueKeepsID(t *testing.T) {
	q, _ := openTestQueue(t, 1<<20, 1<<20)
	id, _ := q.Enqueue([]byte("bad"))
	rec, _, _ := first(q)
	if err := q.Fail(rec.Seq, 400, "nope"); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := first(q); found {
		t.Fatalf("failed record still pending")
	}
	failed, err := q.Failed()
	if err != nil || len(failed) != 1 || failed[0].ID != id || failed[0].Status != 400 || string(failed[0].Payload) != "bad" {
		t.Fatalf("failed bucket: %+v %v", failed, err)
	}

	res, err := q.Requeue()
	if err != nil || res.Moved != 1 || res.Remaining != 0 {
		t.Fatalf("requeue: %+v %v", res, err)
	}
	rec, found, _ := first(q)
	if !found || rec.ID != id {
		t.Fatalf("requeued record: %+v", rec)
	}
}

func failOne(t *testing.T, q *Queue, payload string) string {
	t.Helper()
	id, err := q.Enqueue([]byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	rec, found, _ := first(q)
	if !found || rec.ID != id {
		t.Fatalf("unexpected head: %+v", rec)
	}
	if err := q.Fail(rec.Seq, 401, "x"); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestQueueNeverEvictsFailedBatchesAndRefusesNewOnes(t *testing.T) {
	q, _ := openTestQueue(t, 1<<20, 10) // failed budget: 10 bytes
	id1 := failOne(t, q, "aaaaaa")
	id2 := failOne(t, q, "bbbbbb") // allowed: budget was not yet exhausted, kept even though total is now 12 > 10

	failed, _ := q.Failed()
	if len(failed) != 2 || failed[0].ID != id1 || failed[1].ID != id2 {
		t.Fatalf("accepted batches must all be retained, got %+v", failed)
	}

	// Budget exhausted: new batches are refused, nothing is dropped to make room.
	if _, err := q.Enqueue([]byte("c")); !errors.Is(err, ErrFailedFull) {
		t.Fatalf("want ErrFailedFull, got %v", err)
	}
	if failed, _ := q.Failed(); len(failed) != 2 {
		t.Fatalf("refusal must not drop failed batches: %d", len(failed))
	}
	if n, _, fn, fb := q.Stats(); n != 0 || fn != 2 || fb != 12 {
		t.Fatalf("stats: pending=%d failed=%d bytes=%d", n, fn, fb)
	}
}

func TestQueueFailedBatchesSurviveReopen(t *testing.T) {
	q, path := openTestQueue(t, 1<<20, 1<<20)
	id := failOne(t, q, "payload")
	_ = q.Close()
	q2, err := OpenQueue(path, 1<<20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer q2.Close()
	failed, _ := q2.Failed()
	if len(failed) != 1 || failed[0].ID != id {
		t.Fatalf("failed batch lost across restart: %+v", failed)
	}
}

func TestQueueRequeueRespectsPendingBudgetAndKeepsRest(t *testing.T) {
	q, _ := openTestQueue(t, 12, 1<<20)
	id1 := failOne(t, q, "aaaaaa")                          // 6
	id2 := failOne(t, q, "bbbbbb")                          // 6
	id3 := failOne(t, q, "cccccc")                          // 6
	if _, err := q.Enqueue([]byte("ddddddd")); err != nil { // 7 pending -> 5 of 12 free
		t.Fatal(err)
	}

	res, err := q.Requeue()
	if err != nil || res.Moved != 0 || res.Remaining != 3 || res.Deferred != 3 || res.Oversized != 0 {
		// 5 bytes free, nothing of size 6 fits, but each fits the total of 12
		t.Fatalf("requeue with no room: %+v err=%v", res, err)
	}

	rec, _, _ := first(q)
	_ = q.Ack(rec.Seq) // pending now empty: budget 12 fits two 6-byte batches
	res, err = q.Requeue()
	if err != nil || res.Moved != 2 || res.Remaining != 1 || res.Deferred != 1 {
		t.Fatalf("requeue: %+v err=%v", res, err)
	}
	if n, b, fn, _ := q.Stats(); n != 2 || b != 12 || fn != 1 {
		t.Fatalf("stats after requeue: pending=%d bytes=%d failed=%d", n, b, fn)
	}

	// Oldest first, original IDs; the one that did not fit stays failed, intact.
	r1, _, _ := first(q)
	if r1.ID != id1 {
		t.Fatalf("oldest not requeued first: %s", r1.ID)
	}
	failed, _ := q.Failed()
	if len(failed) != 1 || failed[0].ID != id3 || string(failed[0].Payload) != "cccccc" || failed[0].Status != 401 {
		t.Fatalf("remaining failed batch changed: %+v", failed)
	}
	_ = id2
}

func TestQueueDeferPersistsScheduleAcrossReopen(t *testing.T) {
	q, path := openTestQueue(t, 1<<20, 1<<20)
	id, _ := q.Enqueue([]byte("payload"))
	rec, _, _ := first(q)
	t0 := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	if err := q.Defer(rec.Seq, 3, t0.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	_ = q.Close()

	q2, err := OpenQueue(path, 1<<20, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer q2.Close()

	// Before the persisted time: nothing is due, and the wake-up time is reported.
	_, found, wakeAt, err := q2.Next(t0.Add(9 * time.Minute))
	if err != nil || found || !wakeAt.Equal(t0.Add(10*time.Minute)) {
		t.Fatalf("early Next: found=%v wakeAt=%v err=%v", found, wakeAt, err)
	}
	// After it: the same batch, same ID, with its attempt count.
	got, found, _, err := q2.Next(t0.Add(10 * time.Minute))
	if err != nil || !found || got.ID != id || got.Attempts != 3 || string(got.Payload) != "payload" {
		t.Fatalf("due Next: %+v found=%v err=%v", got, found, err)
	}
}

func TestQueueDeferredRecordDoesNotBlockLaterOnes(t *testing.T) {
	q, _ := openTestQueue(t, 1<<20, 1<<20)
	q.Enqueue([]byte("a"))
	q.Enqueue([]byte("b"))
	rec, _, _ := first(q)
	now := time.Now()
	if err := q.Defer(rec.Seq, 1, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, found, _, _ := q.Next(now)
	if !found || string(got.Payload) != "b" {
		t.Fatalf("later batch should be next: %+v found=%v", got, found)
	}
}

func TestQueueDeferStillAppliesInMemoryWhenDiskWriteFails(t *testing.T) {
	q, _ := openTestQueue(t, 1<<20, 1<<20)
	q.Enqueue([]byte("a"))
	rec, _, _ := first(q)
	q.sched[rec.Seq] = schedule{} // unrelated stale entry must be replaced
	_ = q.Close()
	next := time.Now().Add(time.Hour)
	if err := q.Defer(rec.Seq, 1, next); err == nil {
		t.Fatalf("expected a persist error on a closed store")
	}
	if got := q.sched[rec.Seq]; !got.next.Equal(next) || got.attempts != 1 {
		t.Fatalf("in-memory schedule not kept: %+v", got)
	}
}

func allocatedBytes() uint64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m)
	return m.TotalAlloc
}

func TestQueueRequeueMemoryScalesWithMovedBatchesNotFailedBucket(t *testing.T) {
	const mib = 1 << 20
	const batches = 20
	q, _ := openTestQueue(t, 5*mib/2, 1<<30) // 2.5 MiB pending budget
	big := strings.Repeat("x", mib)
	for i := 0; i < batches; i++ {
		failOne(t, q, big)
	}
	if _, err := q.Enqueue([]byte(strings.Repeat("y", 2*mib))); err != nil { // 0.5 MiB free
		t.Fatal(err)
	}

	// Pending is (nearly) full: nothing moves, so nothing may be copied.
	before := allocatedBytes()
	res, err := q.Requeue()
	used := allocatedBytes() - before
	if err != nil || res.Moved != 0 || res.Remaining != batches || res.Deferred != batches {
		t.Fatalf("requeue: %+v err=%v", res, err)
	}
	if used > mib {
		t.Fatalf("requeue with no room allocated %d bytes for a %d MiB failed bucket", used, batches)
	}

	// Drain pending: two 1 MiB batches fit. Memory follows the 2 moved, not the 20 failed.
	rec, _, _ := first(q)
	_ = q.Ack(rec.Seq)
	before = allocatedBytes()
	res, err = q.Requeue()
	used = allocatedBytes() - before
	if err != nil || res.Moved != 2 || res.Remaining != batches-2 {
		t.Fatalf("requeue: %+v err=%v", res, err)
	}
	if used > 8*mib {
		t.Fatalf("requeue of 2 MiB allocated %d bytes (failed bucket holds %d MiB)", used, batches)
	}
}

func TestQueueRequeueDistinguishesDeferredFromOversized(t *testing.T) {
	q, path := openTestQueue(t, 1<<20, 1<<20)
	idSmall := failOne(t, q, strings.Repeat("s", 30))
	failOne(t, q, strings.Repeat("L", 100))
	_ = q.Close()

	// Reopen with a smaller pending capacity: 100 bytes can never fit in 50.
	q2, err := OpenQueue(path, 50, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer q2.Close()
	if _, err := q2.Enqueue([]byte(strings.Repeat("p", 40))); err != nil { // 10 bytes free
		t.Fatal(err)
	}
	res, err := q2.Requeue()
	if err != nil {
		t.Fatal(err)
	}
	if res.Moved != 0 || res.Remaining != 2 || res.Deferred != 1 || res.Oversized != 1 || res.MinCapacity != 100 {
		t.Fatalf("result: %+v", res)
	}

	// Free the room: the small one moves; the oversized one stays and is still reported.
	rec, _, _ := first(q2)
	_ = q2.Ack(rec.Seq)
	res, err = q2.Requeue()
	if err != nil || res.Moved != 1 || res.Remaining != 1 || res.Deferred != 0 || res.Oversized != 1 || res.MinCapacity != 100 {
		t.Fatalf("after drain: %+v err=%v", res, err)
	}
	if got, _, _ := first(q2); got.ID != idSmall {
		t.Fatalf("small batch not requeued under its ID")
	}
	if failed, _ := q2.Failed(); len(failed) != 1 || len(failed[0].Payload) != 100 {
		t.Fatalf("oversized batch must stay failed and intact: %+v", failed)
	}
}
