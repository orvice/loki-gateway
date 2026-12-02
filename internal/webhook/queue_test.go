package webhook

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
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

func all(uint64) bool { return true }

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
	rec, found, err := q2.First(all)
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
		rec, found, err := q.First(all)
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
	rec, _, _ := q.First(all)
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
	rec, _, _ := q.First(all)
	if err := q.Fail(rec.Seq, 400, "nope"); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := q.First(all); found {
		t.Fatalf("failed record still pending")
	}
	failed, err := q.Failed()
	if err != nil || len(failed) != 1 || failed[0].ID != id || failed[0].Status != 400 || string(failed[0].Payload) != "bad" {
		t.Fatalf("failed bucket: %+v %v", failed, err)
	}

	n, rem, err := q.Requeue()
	if err != nil || n != 1 || rem != 0 {
		t.Fatalf("requeue: %d %d %v", n, rem, err)
	}
	rec, found, _ := q.First(all)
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
	rec, found, _ := q.First(all)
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

	moved, remaining, err := q.Requeue()
	if err != nil || moved != 0 || remaining != 3 {
		// 5 bytes free, nothing of size 6 fits
		t.Fatalf("requeue with no room: moved=%d remaining=%d err=%v", moved, remaining, err)
	}

	rec, _, _ := q.First(all)
	_ = q.Ack(rec.Seq) // pending now empty: budget 12 fits two 6-byte batches
	moved, remaining, err = q.Requeue()
	if err != nil || moved != 2 || remaining != 1 {
		t.Fatalf("requeue: moved=%d remaining=%d err=%v", moved, remaining, err)
	}
	if n, b, fn, _ := q.Stats(); n != 2 || b != 12 || fn != 1 {
		t.Fatalf("stats after requeue: pending=%d bytes=%d failed=%d", n, b, fn)
	}

	// Oldest first, original IDs; the one that did not fit stays failed, intact.
	r1, _, _ := q.First(all)
	if r1.ID != id1 {
		t.Fatalf("oldest not requeued first: %s", r1.ID)
	}
	failed, _ := q.Failed()
	if len(failed) != 1 || failed[0].ID != id3 || string(failed[0].Payload) != "cccccc" || failed[0].Status != 401 {
		t.Fatalf("remaining failed batch changed: %+v", failed)
	}
	_ = id2
}
