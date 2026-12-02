package webhook

import (
	"bytes"
	"strings"
	"testing"
)

func TestAdminFailedAndRequeue(t *testing.T) {
	q, path := openTestQueue(t, 1<<20, 1<<20)
	id, _ := q.Enqueue([]byte("x"))
	rec, _, _ := q.First(all)
	if err := q.Fail(rec.Seq, 401, "receiver returned 401"); err != nil {
		t.Fatal(err)
	}
	_ = q.Close() // the admin command needs the file lock

	var out bytes.Buffer
	if err := RunAdmin([]string{"failed", path}, &out); err != nil || !strings.Contains(out.String(), id) || !strings.Contains(out.String(), "status=401") {
		t.Fatalf("failed listing: %q %v", out.String(), err)
	}
	out.Reset()
	if err := RunAdmin([]string{"requeue", path}, &out); err != nil || !strings.Contains(out.String(), "requeued 1") {
		t.Fatalf("requeue: %q %v", out.String(), err)
	}
	if err := RunAdmin([]string{"bogus"}, &out); err == nil {
		t.Fatalf("expected usage error")
	}
}
