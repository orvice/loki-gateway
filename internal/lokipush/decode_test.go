package lokipush

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/klauspost/compress/snappy"
	"google.golang.org/protobuf/encoding/protowire"
)

func protoEntry(sec, nanos int64, line string, meta ...[2]string) []byte {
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

func protoPush(streams map[string][][]byte) []byte {
	var out []byte
	for labels, entries := range streams {
		var s []byte
		s = protowire.AppendTag(s, 1, protowire.BytesType)
		s = protowire.AppendString(s, labels)
		for _, e := range entries {
			s = protowire.AppendTag(s, 2, protowire.BytesType)
			s = protowire.AppendBytes(s, e)
		}
		s = protowire.AppendTag(s, 3, protowire.VarintType)
		s = protowire.AppendVarint(s, 12345) // hash, ignored
		out = protowire.AppendTag(out, 1, protowire.BytesType)
		out = protowire.AppendBytes(out, s)
	}
	return out
}

func TestDecodeJSONKeepsValuesVerbatim(t *testing.T) {
	body := `{"streams":[{"stream":{"service":"v2ray","node_id":"n1"},"values":[["1700000000123456789","line","x"]]},{"stream":{"a":"b"},"values":[["2","l2",{"k":"v"}]]}]}`
	req, err := Decode([]byte(body), http.Header{"Content-Type": {"application/json"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Streams) != 2 || req.Streams[0].Stream["node_id"] != "n1" {
		t.Fatalf("unexpected streams: %+v", req.Streams)
	}
	if string(req.Streams[0].Values[0]) != `["1700000000123456789","line","x"]` {
		t.Fatalf("value not verbatim: %s", req.Streams[0].Values[0])
	}
	if string(req.Streams[1].Values[0]) != `["2","l2",{"k":"v"}]` {
		t.Fatalf("structured metadata dropped: %s", req.Streams[1].Values[0])
	}
}

func TestDecodeGzipJSON(t *testing.T) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write([]byte(`{"streams":[{"stream":{"a":"b"},"values":[["1","x"]]}]}`))
	_ = zw.Close()
	req, err := Decode(buf.Bytes(), http.Header{"Content-Encoding": {"gzip"}, "Content-Type": {"application/json"}})
	if err != nil || len(req.Streams) != 1 {
		t.Fatalf("gzip decode failed: %v %+v", err, req)
	}
}

func TestDecodeSnappyProtobuf(t *testing.T) {
	raw := protoPush(map[string][][]byte{
		`{node_id="n1", service="v2ray"}`: {
			protoEntry(1700000000, 123456789, "accepted tcp:1.2.3.4"),
			protoEntry(1700000001, 0, "second", [2]string{"trace", "t1"}),
		},
	})
	body := snappy.Encode(nil, raw)
	req, err := Decode(body, http.Header{"Content-Type": {"application/x-protobuf"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Streams) != 1 {
		t.Fatalf("want 1 stream, got %d", len(req.Streams))
	}
	s := req.Streams[0]
	if s.Stream["node_id"] != "n1" || s.Stream["service"] != "v2ray" {
		t.Fatalf("labels: %+v", s.Stream)
	}
	if string(s.Values[0]) != `["1700000000123456789","accepted tcp:1.2.3.4"]` {
		t.Fatalf("entry 0: %s", s.Values[0])
	}
	var second []any
	if err := json.Unmarshal(s.Values[1], &second); err != nil || len(second) != 3 || second[0] != "1700000001000000000" {
		t.Fatalf("entry 1: %s (%v)", s.Values[1], err)
	}
}

func TestDecodeErrorsAreClassified(t *testing.T) {
	cases := []struct {
		name    string
		body    []byte
		headers http.Header
		reason  string
	}{
		{"unsupported encoding", []byte("x"), http.Header{"Content-Encoding": {"br"}}, ReasonUnsupportedEncoding},
		{"bad gzip", []byte("not gzip"), http.Header{"Content-Encoding": {"gzip"}}, ReasonGzip},
		{"bad snappy", []byte("\xff\xff\xff"), http.Header{"Content-Type": {"application/x-protobuf"}}, ReasonSnappy},
		{"bad protobuf", snappy.Encode(nil, []byte{0x0a, 0x7f, 0x01}), http.Header{"Content-Type": {"application/x-protobuf"}}, ReasonProtobuf},
		{"bad json", []byte("nope"), http.Header{}, ReasonJSON},
		{"missing streams", []byte(`{}`), http.Header{}, ReasonJSON},
	}
	for _, tc := range cases {
		_, err := Decode(tc.body, tc.headers)
		de, ok := err.(*DecodeError)
		if !ok || de.Reason != tc.reason {
			t.Errorf("%s: want reason %s, got %v", tc.name, tc.reason, err)
		}
	}
}

func TestParseLabels(t *testing.T) {
	got, err := ParseLabels(`{a="b", c="x\"y,z", d="", e="\u00e9"}`)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"a": "b", "c": `x"y,z`, "d": "", "e": "é"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %q want %q", k, got[k], v)
		}
	}
	if m, err := ParseLabels(`{}`); err != nil || len(m) != 0 {
		t.Errorf("empty set: %v %v", m, err)
	}
	for _, bad := range []string{``, `a="b"`, `{a=b}`, `{a="b"`, `{a="b" c="d"}`, `{="b"}`} {
		if _, err := ParseLabels(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}

func withDecodeLimit(t *testing.T, n int) {
	t.Helper()
	old := MaxDecodedBytes
	MaxDecodedBytes = n
	t.Cleanup(func() { MaxDecodedBytes = old })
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

func TestDecodeLimitGzipBoundary(t *testing.T) {
	withDecodeLimit(t, 1000)
	gz := func(b []byte) []byte {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		_, _ = zw.Write(b)
		_ = zw.Close()
		return buf.Bytes()
	}
	h := http.Header{"Content-Encoding": {"gzip"}, "Content-Type": {"application/json"}}

	if _, err := Decode(gz(jsonPushOfSize(t, 1000)), h); err != nil {
		t.Fatalf("body exactly at the limit must decode: %v", err)
	}
	_, err := Decode(gz(jsonPushOfSize(t, 1001)), h)
	if de, ok := err.(*DecodeError); !ok || de.Reason != ReasonTooLarge {
		t.Fatalf("one byte over the limit must be too_large, got %v", err)
	}
}

func TestDecodeLimitSnappyBoundary(t *testing.T) {
	withDecodeLimit(t, 1000)
	h := http.Header{"Content-Type": {"application/x-protobuf"}}

	atLimit := make([]byte, 1000) // zeros: a (malformed) body of exactly 1000 decoded bytes
	_, err := Decode(snappy.Encode(nil, atLimit), h)
	if de, ok := err.(*DecodeError); !ok || de.Reason != ReasonProtobuf {
		t.Fatalf("at the limit must pass the size check (and fail later as protobuf), got %v", err)
	}
	_, err = Decode(snappy.Encode(nil, make([]byte, 1001)), h)
	if de, ok := err.(*DecodeError); !ok || de.Reason != ReasonTooLarge {
		t.Fatalf("over the limit must be too_large, got %v", err)
	}
}
