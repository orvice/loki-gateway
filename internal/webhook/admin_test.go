package webhook

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAdminFailedListing(t *testing.T) {
	q, path := openTestQueue(t, 1<<20, 1<<20)
	id := failOne(t, q, "x")
	_ = q.Close() // the admin command needs the file lock

	var out bytes.Buffer
	if err := RunAdmin([]string{"failed", path}, &out); err != nil || !strings.Contains(out.String(), id) || !strings.Contains(out.String(), "status=401") {
		t.Fatalf("failed listing: %q %v", out.String(), err)
	}
	if err := RunAdmin([]string{"bogus"}, &out); err == nil {
		t.Fatalf("expected usage error")
	}
}

func TestAdminRequeueRequiresBudgetAndHonoursIt(t *testing.T) {
	q, path := openTestQueue(t, 1<<20, 1<<20)
	failOne(t, q, "aaaaaa")
	failOne(t, q, "bbbbbb")
	_ = q.Close()

	var out bytes.Buffer
	// No budget source: must refuse rather than replay without a limit.
	t.Setenv("BUTTERFLY_CONFIG_FILE_PATH", "")
	if err := RunAdmin([]string{"requeue", path}, &out); err == nil || !strings.Contains(err.Error(), "pending budget") {
		t.Fatalf("expected budget error, got %v", err)
	}

	// Explicit budget that fits one batch: the other stays failed.
	out.Reset()
	if err := RunAdmin([]string{"requeue", "--max-pending-bytes", "8", path}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "requeued 1 batch(es); 1 remain failed") {
		t.Fatalf("output: %q", out.String())
	}

	q2, err := OpenQueue(path, 8, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer q2.Close()
	if n, b, fn, _ := q2.Stats(); n != 1 || b != 6 || fn != 1 {
		t.Fatalf("stats: pending=%d bytes=%d failed=%d", n, b, fn)
	}
}

func TestAdminReadsBudgetAndPathFromConfig(t *testing.T) {
	q, path := openTestQueue(t, 1<<20, 1<<20)
	failOne(t, q, "aaaaaa")
	failOne(t, q, "bbbbbb")
	_ = q.Close()

	cfg := filepath.Join(t.TempDir(), "service.yaml")
	yaml := "webhook:\n  enabled: true\n  queue:\n    path: " + path + "\n    max_pending_bytes: 6\n"
	if err := os.WriteFile(cfg, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := RunAdmin([]string{"requeue", "--config", cfg}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "requeued 1 batch(es); 1 remain failed") {
		t.Fatalf("output: %q", out.String())
	}
}
