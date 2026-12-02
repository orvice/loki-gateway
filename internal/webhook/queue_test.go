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

	n, err := q.Requeue()
	if err != nil || n != 1 {
		t.Fatalf("requeue: %d %v", n, err)
	}
	rec, found, _ := q.First(all)
	if !found || rec.ID != id {
		t.Fatalf("requeued record: %+v", rec)
	}
}

func TestQueueFailedBucketEvictsOldest(t *testing.T) {
	q, _ := openTestQueue(t, 1<<20, 10)
	for _, p := range []string{"aaaaaa", "bbbbbb", "cccccc"} {
		if _, err := q.Enqueue([]byte(p)); err != nil {
			t.Fatal(err)
		}
		rec, _, _ := q.First(all)
		if err := q.Fail(rec.Seq, 422, "x"); err != nil {
			t.Fatal(err)
		}
	}
	failed, _ := q.Failed()
	if len(failed) != 1 || string(failed[0].Payload) != "cccccc" {
		t.Fatalf("expected only newest retained, got %d", len(failed))
	}
	if _, _, n, b := q.Stats(); n != 1 || b != 6 {
		t.Fatalf("failed counters: %d %d", n, b)
	}
}
