package webhook

import (
	"bytes"
	"compress/gzip"
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/orvice/loki-gateway/internal/config"
)

func newTestDispatcher(t *testing.T, mutate func(*config.WebhookConfig)) *Dispatcher {
	t.Helper()
	cfg := config.WebhookConfig{
		Enabled:     true,
		URL:         "http://127.0.0.1:1", // never reached in these tests
		BearerToken: "tok",
		Match:       map[string]string{"service": "v2ray"},
		NodeLabel:   "node_id",
		TimeoutMS:   100,
		Queue:       config.WebhookQueue{Path: filepath.Join(t.TempDir(), "q.db"), MaxPendingBytes: 1 << 30, MaxFailedBytes: 1 << 30},
		Retry:       config.WebhookRetry{InitialBackoffMS: 10_000, MaxBackoffMS: 10_000},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	d, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestSelectLeavesOutStreamsWithoutNodeLabel(t *testing.T) {
	d := newTestDispatcher(t, nil)
	streams := []Stream{
		{Stream: map[string]string{"service": "v2ray", "node_id": "n1"}},
		{Stream: map[string]string{"service": "v2ray"}},
		{Stream: map[string]string{"service": "v2ray", "node_id": ""}},
		{Stream: map[string]string{"service": "other", "node_id": "n2"}},
	}
	got := d.Select(streams)
	if len(got) != 1 || got[0].Stream["node_id"] != "n1" {
		t.Fatalf("Select: %+v", got)
	}
}

func gzipBytes(b []byte) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(b)
	_ = zw.Close()
	return buf.Bytes()
}

func TestCaptureRefusesOversizedDecodedBody(t *testing.T) {
	withDecodeLimit(t, 1000)
	d := newTestDispatcher(t, nil)
	h := http.Header{"Content-Encoding": {"gzip"}, "Content-Type": {"application/json"}}

	err := d.Capture(gzipBytes(jsonPushOfSize(t, 1001)), h)
	if !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("want ErrPayloadTooLarge, got %v", err)
	}
	if err := d.Capture(gzipBytes(jsonPushOfSize(t, 1000)), h); err != nil {
		t.Fatalf("at-limit body must be accepted: %v", err)
	}
}

// Exercises the real 128 MiB limit end to end: a tiny gzip that expands past it.
func TestCaptureRefusesBodyOverRealLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("allocates >128 MiB")
	}
	d := newTestDispatcher(t, nil)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	chunk := make([]byte, 1<<20)
	for i := 0; i <= maxDecodedBytes>>20; i++ { // 129 MiB of zeros
		_, _ = zw.Write(chunk)
	}
	_ = zw.Close()
	if buf.Len() > 1<<20 {
		t.Fatalf("test body should compress small, got %d", buf.Len())
	}

	err := d.Capture(buf.Bytes(), http.Header{"Content-Encoding": {"gzip"}})
	if !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("want ErrPayloadTooLarge, got %v", err)
	}
}

func TestCaptureStillToleratesOtherDecodeErrors(t *testing.T) {
	d := newTestDispatcher(t, nil)
	// Corrupt data is logged/counted and left to the existing Loki fallback.
	if err := d.Capture([]byte("garbage"), http.Header{"Content-Encoding": {"gzip"}}); err != nil {
		t.Fatalf("corrupt body must not be refused: %v", err)
	}
	if err := d.Capture([]byte("x"), http.Header{"Content-Encoding": {"br"}}); err != nil {
		t.Fatalf("unsupported encoding must not be refused: %v", err)
	}
}
