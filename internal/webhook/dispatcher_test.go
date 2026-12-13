package webhook

import (
	"bytes"
	"compress/gzip"
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/orvice/loki-gateway/internal/config"
	"github.com/orvice/loki-gateway/internal/lokipush"
)

func newTestDispatcher(t *testing.T, mutate func(*config.WebhookConfig)) *Dispatcher {
	t.Helper()
	cfg := config.WebhookConfig{
		Enabled:     true,
		URL:         "http://127.0.0.1:1", // never reached in these tests
		BearerToken: "tok",
		Match:       map[string]config.LabelValues{"service": {"v2ray"}},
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

func TestSelectMultiValueMatch(t *testing.T) {
	d := newTestDispatcher(t, func(c *config.WebhookConfig) {
		c.Match = map[string]config.LabelValues{
			"type":            {"mu"},
			"source":          {"stdout"},
			"compose_service": {"v2ray", "trojan", "trajon"},
		}
		c.NodeLabel = "nodes"
	})
	mk := func(svc, typ string) Stream {
		return Stream{Stream: map[string]string{
			"type": typ, "source": "stdout", "compose_service": svc, "nodes": "n1",
		}}
	}
	streams := []Stream{
		mk("v2ray", "mu"), mk("trojan", "mu"), mk("trajon", "mu"), // all hit
		mk("nginx", "mu"),     // value not in list
		mk("trojan", "other"), // AND semantics: other key mismatches
		{Stream: map[string]string{"type": "mu", "source": "stdout", "nodes": "n1"}}, // key missing
	}
	got := d.Select(streams)
	if len(got) != 3 {
		t.Fatalf("want 3 matched streams, got %d: %+v", len(got), got)
	}
	for i, svc := range []string{"v2ray", "trojan", "trajon"} {
		if got[i].Stream["compose_service"] != svc {
			t.Fatalf("stream %d: want %s, got %+v", i, svc, got[i].Stream)
		}
		// Original labels are preserved untouched for the receiver.
		if got[i].Stream["nodes"] != "n1" || got[i].Stream["type"] != "mu" || got[i].Stream["source"] != "stdout" {
			t.Fatalf("labels not preserved: %+v", got[i].Stream)
		}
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
	for i := 0; i <= lokipush.MaxDecodedBytes>>20; i++ { // 129 MiB of zeros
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

func withDecodeLimit(t *testing.T, n int) {
	t.Helper()
	old := lokipush.MaxDecodedBytes
	lokipush.MaxDecodedBytes = n
	t.Cleanup(func() { lokipush.MaxDecodedBytes = old })
}

// jsonPushOfSize returns a valid Loki JSON push of exactly size bytes.
func jsonPushOfSize(t *testing.T, size int) []byte {
	t.Helper()
	const head, tail = `{"streams":[{"stream":{"a":"b"},"values":[["1","`, `"]]}]}`
	fill := size - len(head) - len(tail)
	if fill < 0 {
		t.Fatalf("size too small")
	}
	return []byte(head + string(bytes.Repeat([]byte("x"), fill)) + tail)
}
