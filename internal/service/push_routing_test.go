package service

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"sync/atomic"
	"testing"

	"github.com/klauspost/compress/snappy"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/orvice/loki-gateway/internal/config"
	"github.com/orvice/loki-gateway/internal/lokipush"
)

func routingCfg() config.LokiConfig {
	return config.LokiConfig{
		DefaultTarget: "loki-a",
		Targets: []config.LokiTarget{
			{Name: "loki-a", URL: "http://a", TimeoutMS: 1000},
			{Name: "loki-b", URL: "http://b", TimeoutMS: 1000},
		},
		Rules: []config.RouteRule{{Name: "staging", Match: map[string]string{"env": "staging"}, Target: "loki-b"}},
	}
}

func lokiProtoEntry(sec, nanos int64, line string, meta ...[2]string) []byte {
	var ts []byte
	ts = protowire.AppendTag(ts, 1, protowire.VarintType)
	ts = protowire.AppendVarint(ts, uint64(sec))
	if nanos != 0 {
		ts = protowire.AppendTag(ts, 2, protowire.VarintType)
		ts = protowire.AppendVarint(ts, uint64(nanos))
	}
	var e []byte
	e = protowire.AppendTag(e, 1, protowire.BytesType)
	e = protowire.AppendBytes(e, ts)
	e = protowire.AppendTag(e, 2, protowire.BytesType)
	e = protowire.AppendString(e, line)
	for _, m := range meta {
		var p []byte
		p = protowire.AppendTag(p, 1, protowire.BytesType)
		p = protowire.AppendString(p, m[0])
		p = protowire.AppendTag(p, 2, protowire.BytesType)
		p = protowire.AppendString(p, m[1])
		e = protowire.AppendTag(e, 3, protowire.BytesType)
		e = protowire.AppendBytes(e, p)
	}
	return e
}

type protoStreamSpec struct {
	labels  string
	entries [][]byte
}

// snappyProtoPush builds a Snappy-compressed logproto.PushRequest in stream order.
func snappyProtoPush(streams ...protoStreamSpec) []byte {
	var out []byte
	for _, st := range streams {
		var s []byte
		s = protowire.AppendTag(s, 1, protowire.BytesType)
		s = protowire.AppendString(s, st.labels)
		for _, e := range st.entries {
			s = protowire.AppendTag(s, 2, protowire.BytesType)
			s = protowire.AppendBytes(s, e)
		}
		out = protowire.AppendTag(out, 1, protowire.BytesType)
		out = protowire.AppendBytes(out, s)
	}
	return snappy.Encode(nil, out)
}

func gzipOf(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func handleAndWait(t *testing.T, svc *PushService, mock *pushForwarderMock, body []byte, h http.Header, want int) []pushCall {
	t.Helper()
	if err := svc.HandlePush(context.Background(), body, h); err != nil {
		t.Fatalf("HandlePush: %v", err)
	}
	waitCalls(t, mock.ch, want)
	calls := mock.snapshot()
	sort.Slice(calls, func(i, j int) bool { return calls[i].target < calls[j].target })
	return calls
}

// Single-target pushes are forwarded byte-for-byte with the original headers,
// whatever the wire format.
func TestPushSingleTargetPassesThroughUntouched(t *testing.T) {
	jsonBody := []byte(`{"streams":[{"stream":{"env":"staging"},"values":[["1","l1","meta"]]},{"stream":{"env":"staging","x":"y"},"values":[["2","l2"]]}]}`)
	protoBody := snappyProtoPush(
		protoStreamSpec{`{env="staging"}`, [][]byte{lokiProtoEntry(1700000000, 5, "a", [2]string{"trace", "t"})}},
		protoStreamSpec{`{env="staging", job="j"}`, [][]byte{lokiProtoEntry(1700000001, 0, "b")}},
	)
	protoDefault := snappyProtoPush(protoStreamSpec{`{env="prod"}`, [][]byte{lokiProtoEntry(1, 0, "x")}})

	cases := []struct {
		name       string
		body       []byte
		headers    http.Header
		wantTarget string
	}{
		{"plain json", jsonBody, http.Header{"Content-Type": {"application/json"}}, "loki-b"},
		{"gzip json", gzipOf(t, jsonBody), http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"gzip"}}, "loki-b"},
		{"protobuf by content-type", protoBody, http.Header{"Content-Type": {"application/x-protobuf"}}, "loki-b"},
		{"snappy by content-encoding", protoBody, http.Header{"Content-Type": {"application/x-protobuf"}, "Content-Encoding": {"snappy"}}, "loki-b"},
		{"protobuf default target", protoDefault, http.Header{"Content-Type": {"application/x-protobuf"}}, "loki-a"},
		{"no streams goes to default", []byte(`{"streams":[]}`), http.Header{"Content-Type": {"application/json"}}, "loki-a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := &pushForwarderMock{ch: make(chan struct{}, 4)}
			svc := NewPushService(routingCfg(), mock, nil)
			calls := handleAndWait(t, svc, mock, tc.body, tc.headers, 1)
			if len(calls) != 1 || calls[0].target != tc.wantTarget {
				t.Fatalf("want one forward to %s, got %+v", tc.wantTarget, calls)
			}
			if !bytes.Equal(calls[0].body, tc.body) {
				t.Fatalf("payload was re-encoded")
			}
			for _, k := range []string{"Content-Type", "Content-Encoding"} {
				if got, want := calls[0].headers.Get(k), tc.headers.Get(k); got != want {
					t.Fatalf("%s = %q, want %q", k, got, want)
				}
			}
		})
	}
}

// Protobuf clients no longer fall back wholesale to the default target: they
// match routing rules like any other push.
func TestPushProtobufMatchesRoutingRules(t *testing.T) {
	body := snappyProtoPush(protoStreamSpec{`{env="staging"}`, [][]byte{lokiProtoEntry(1, 0, "x")}})
	mock := &pushForwarderMock{ch: make(chan struct{}, 2)}
	svc := NewPushService(routingCfg(), mock, nil)
	calls := handleAndWait(t, svc, mock, body, http.Header{"Content-Type": {"application/x-protobuf"}}, 1)
	if calls[0].target != "loki-b" {
		t.Fatalf("protobuf push not routed by rule: %+v", calls)
	}
}

func TestPushMultiTargetSplitsToLokiJSON(t *testing.T) {
	body := snappyProtoPush(
		protoStreamSpec{`{env="staging"}`, [][]byte{lokiProtoEntry(1700000000, 123456789, "to b", [2]string{"trace", "t1"})}},
		protoStreamSpec{`{env="prod"}`, [][]byte{lokiProtoEntry(1700000001, 0, "to a")}},
	)
	headers := http.Header{
		"Content-Type":     {"application/x-protobuf"},
		"Content-Encoding": {"snappy"},
		"Content-Length":   {"999"},
		"X-Scope-Orgid":    {"tenant-1"},
	}
	orig := cloneHeaders(headers)
	mock := &pushForwarderMock{ch: make(chan struct{}, 2)}
	svc := NewPushService(routingCfg(), mock, nil)

	calls := handleAndWait(t, svc, mock, body, headers, 2)
	if len(calls) != 2 || calls[0].target != "loki-a" || calls[1].target != "loki-b" {
		t.Fatalf("unexpected forwards: %+v", calls)
	}
	for _, c := range calls {
		if got := c.headers.Get("Content-Type"); got != "application/json" {
			t.Fatalf("%s: Content-Type = %q", c.target, got)
		}
		if c.headers.Get("Content-Encoding") != "" || c.headers.Get("Content-Length") != "" {
			t.Fatalf("%s: stale Content-Encoding/Length: %v", c.target, c.headers)
		}
		if c.headers.Get("X-Scope-Orgid") != "tenant-1" {
			t.Fatalf("%s: tenant header dropped", c.target)
		}
	}
	if string(calls[1].body) != `{"streams":[{"stream":{"env":"staging"},"values":[["1700000000123456789","to b",{"trace":"t1"}]]}]}` {
		t.Fatalf("loki-b payload: %s", calls[1].body)
	}
	if string(calls[0].body) != `{"streams":[{"stream":{"env":"prod"},"values":[["1700000001000000000","to a"]]}]}` {
		t.Fatalf("loki-a payload: %s", calls[0].body)
	}
	// The caller's headers are never mutated.
	for k, v := range orig {
		if headers.Get(k) != v[0] {
			t.Fatalf("input header %s mutated", k)
		}
	}
}

func TestPushMultiTargetJSONKeepsStructuredMetadata(t *testing.T) {
	body := []byte(`{"streams":[{"stream":{"env":"staging"},"values":[["1","a",{"k":"v"}]]},{"stream":{"env":"prod"},"values":[["2","b"]]}]}`)
	mock := &pushForwarderMock{ch: make(chan struct{}, 2)}
	svc := NewPushService(routingCfg(), mock, nil)
	calls := handleAndWait(t, svc, mock, gzipOf(t, body), http.Header{"Content-Encoding": {"gzip"}, "Content-Type": {"application/json"}}, 2)

	var b lokipush.PushRequest
	if err := json.Unmarshal(calls[1].body, &b); err != nil || len(b.Streams) != 1 {
		t.Fatalf("loki-b payload: %s (%v)", calls[1].body, err)
	}
	if string(b.Streams[0].Values[0]) != `["1","a",{"k":"v"}]` {
		t.Fatalf("structured metadata lost: %s", b.Streams[0].Values[0])
	}
	if calls[1].headers.Get("Content-Encoding") != "" {
		t.Fatalf("Content-Encoding should be cleared after decode")
	}
}

func TestPushInvalidPayloadsFallBackToDefaultRaw(t *testing.T) {
	cases := []struct {
		name    string
		body    []byte
		headers http.Header
	}{
		{"bad json", []byte("not-json"), http.Header{}},
		{"missing streams", []byte(`{}`), http.Header{}},
		{"bad snappy", []byte("\xff\xff\xff"), http.Header{"Content-Type": {"application/x-protobuf"}}},
		{"bad gzip", []byte("nope"), http.Header{"Content-Encoding": {"gzip"}}},
		{"unsupported encoding", []byte("x"), http.Header{"Content-Encoding": {"br"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := &pushForwarderMock{ch: make(chan struct{}, 1)}
			svc := NewPushService(routingCfg(), mock, nil)
			calls := handleAndWait(t, svc, mock, tc.body, tc.headers, 1)
			if calls[0].target != "loki-a" || !bytes.Equal(calls[0].body, tc.body) {
				t.Fatalf("expected raw forward to default, got %+v", calls[0])
			}
			if calls[0].headers.Get("Content-Encoding") != tc.headers.Get("Content-Encoding") {
				t.Fatalf("headers altered on fallback")
			}
		})
	}
}

// Without a webhook, an oversized body is not refused: it falls back to the
// default target like any other undecodable push.
func TestPushOversizedBodyWithoutWebhookFallsBack(t *testing.T) {
	old := lokipush.MaxDecodedBytes
	lokipush.MaxDecodedBytes = 100
	t.Cleanup(func() { lokipush.MaxDecodedBytes = old })

	big := gzipOf(t, []byte(`{"streams":[{"stream":{"env":"staging"},"values":[["1","`+string(bytes.Repeat([]byte("x"), 500))+`"]]}]}`))
	mock := &pushForwarderMock{ch: make(chan struct{}, 1)}
	svc := NewPushService(routingCfg(), mock, nil)
	calls := handleAndWait(t, svc, mock, big, http.Header{"Content-Encoding": {"gzip"}}, 1)
	if calls[0].target != "loki-a" || !bytes.Equal(calls[0].body, big) {
		t.Fatalf("expected raw fallback to default, got %+v", calls[0])
	}
}

// countingCapturer implements DecodedWebhookCapturer and records which entry
// point HandlePush used.
type countingCapturer struct {
	decoded, legacy atomic.Int32
	gotStreams      int
	gotErr          error
}

func (c *countingCapturer) Capture([]byte, http.Header) error { c.legacy.Add(1); return nil }
func (c *countingCapturer) CaptureDecoded(req lokipush.PushRequest, err error, _ http.Header) error {
	c.decoded.Add(1)
	c.gotStreams, c.gotErr = len(req.Streams), err
	return nil
}

func TestPushDecodesOnceAndSharesResultWithWebhook(t *testing.T) {
	body := snappyProtoPush(
		protoStreamSpec{`{env="staging"}`, [][]byte{lokiProtoEntry(1, 0, "a")}},
		protoStreamSpec{`{env="prod"}`, [][]byte{lokiProtoEntry(2, 0, "b")}},
	)
	mock := &pushForwarderMock{ch: make(chan struct{}, 2)}
	cap := &countingCapturer{}
	svc := NewPushService(routingCfg(), mock, nil).WithWebhook(cap)
	handleAndWait(t, svc, mock, body, http.Header{"Content-Type": {"application/x-protobuf"}}, 2)
	if cap.decoded.Load() != 1 || cap.legacy.Load() != 0 {
		t.Fatalf("capturer calls: decoded=%d legacy=%d", cap.decoded.Load(), cap.legacy.Load())
	}
	if cap.gotErr != nil || cap.gotStreams != 2 {
		t.Fatalf("capturer got streams=%d err=%v", cap.gotStreams, cap.gotErr)
	}
}

func TestWebhookDecodeErrorIsSharedAndFallsBackToLoki(t *testing.T) {
	mock := &pushForwarderMock{ch: make(chan struct{}, 1)}
	cap := &countingCapturer{}
	svc := NewPushService(routingCfg(), mock, nil).WithWebhook(cap)
	handleAndWait(t, svc, mock, []byte("garbage"), http.Header{"Content-Type": {"application/x-protobuf"}}, 1)
	if cap.gotErr == nil || cap.decoded.Load() != 1 {
		t.Fatalf("decode error not forwarded to capturer: %v", cap.gotErr)
	}
}
