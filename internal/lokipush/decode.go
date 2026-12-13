// Package lokipush decodes Loki push requests (JSON, gzip JSON, and
// Snappy-compressed protobuf) into a shared stream representation used by both
// the webhook capture path and the push routing path.
package lokipush

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/klauspost/compress/snappy"
	"google.golang.org/protobuf/encoding/protowire"
)

// MaxDecodedBytes bounds decompressed push bodies so a tiny hostile payload
// cannot exhaust memory while decoding.
var MaxDecodedBytes = 128 << 20

// errDecodedTooLarge marks a body whose decompressed size exceeds the limit.
var errDecodedTooLarge = errors.New("decoded body too large")

// Decode failure reasons, used as the metric label.
const (
	ReasonUnsupportedEncoding = "unsupported_encoding"
	ReasonTooLarge            = "too_large"
	ReasonGzip                = "gzip"
	ReasonSnappy              = "snappy"
	ReasonProtobuf            = "protobuf"
	ReasonJSON                = "json"
)

// DecodeError reports why a push body could not be turned into streams.
type DecodeError struct {
	Reason string
	Err    error
}

func (e *DecodeError) Error() string { return fmt.Sprintf("decode push (%s): %v", e.Reason, e.Err) }
func (e *DecodeError) Unwrap() error { return e.Err }

// Stream is one Loki stream in the JSON push shape. Values keep each entry
// verbatim: [ "<unix ns>", "<line>" ] with an optional third structured
// metadata object. Timestamps therefore pass through untouched.
type Stream struct {
	Stream map[string]string `json:"stream"`
	Values []json.RawMessage `json:"values"`
}

// PushRequest is the Loki JSON push body.
type PushRequest struct {
	Streams []Stream `json:"streams"`
}

// Decode turns a Loki push request into streams. It understands Loki JSON
// (optionally gzip) and the Snappy-compressed protobuf that Promtail and
// Grafana Alloy send.
func Decode(body []byte, headers http.Header) (PushRequest, error) {
	encoding := strings.ToLower(strings.TrimSpace(headers.Get("Content-Encoding")))
	snappyEncoded := false
	switch encoding {
	case "", "identity":
	case "gzip":
		decoded, err := gunzip(body)
		if err != nil {
			return PushRequest{}, &DecodeError{Reason: reasonFor(err, ReasonGzip), Err: err}
		}
		body = decoded
	case "snappy":
		snappyEncoded = true
	default:
		return PushRequest{}, &DecodeError{Reason: ReasonUnsupportedEncoding, Err: fmt.Errorf("content encoding %q", encoding)}
	}

	mediaType, _, _ := mime.ParseMediaType(headers.Get("Content-Type"))
	if mediaType == "application/x-protobuf" || snappyEncoded {
		decoded, err := snappyDecode(body)
		if err != nil {
			return PushRequest{}, &DecodeError{Reason: reasonFor(err, ReasonSnappy), Err: err}
		}
		req, err := parseProtobufPush(decoded)
		if err != nil {
			return PushRequest{}, &DecodeError{Reason: ReasonProtobuf, Err: err}
		}
		return req, nil
	}

	var req PushRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return PushRequest{}, &DecodeError{Reason: ReasonJSON, Err: err}
	}
	if req.Streams == nil {
		return PushRequest{}, &DecodeError{Reason: ReasonJSON, Err: errors.New("missing streams")}
	}
	return req, nil
}

// IsTooLarge reports whether err means the decompressed body exceeded
// MaxDecodedBytes.
func IsTooLarge(err error) bool {
	var de *DecodeError
	return errors.As(err, &de) && de.Reason == ReasonTooLarge
}

func reasonFor(err error, fallback string) string {
	if errors.Is(err, errDecodedTooLarge) {
		return ReasonTooLarge
	}
	return fallback
}

func gunzip(body []byte) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	decoded, err := io.ReadAll(io.LimitReader(r, int64(MaxDecodedBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(decoded) > MaxDecodedBytes {
		return nil, errDecodedTooLarge
	}
	return decoded, nil
}

func snappyDecode(body []byte) ([]byte, error) {
	n, err := snappy.DecodedLen(body)
	if err != nil {
		return nil, err
	}
	if n > MaxDecodedBytes {
		return nil, errDecodedTooLarge
	}
	return snappy.Decode(nil, body)
}

// parseProtobufPush decodes logproto.PushRequest:
//
//	PushRequest { repeated Stream streams = 1; }
//	Stream      { string labels = 1; repeated Entry entries = 2; uint64 hash = 3; }
//	Entry       { Timestamp timestamp = 1; string line = 2; repeated LabelPair structuredMetadata = 3; }
//	LabelPair   { string name = 1; string value = 2; }
func parseProtobufPush(b []byte) (PushRequest, error) {
	req := PushRequest{Streams: []Stream{}}
	err := eachField(b, func(num protowire.Number, typ protowire.Type, raw []byte) error {
		if num != 1 || typ != protowire.BytesType {
			return nil
		}
		s, err := parseProtobufStream(raw)
		if err != nil {
			return err
		}
		req.Streams = append(req.Streams, s)
		return nil
	})
	return req, err
}

func parseProtobufStream(b []byte) (Stream, error) {
	s := Stream{Values: []json.RawMessage{}}
	err := eachField(b, func(num protowire.Number, typ protowire.Type, raw []byte) error {
		if typ != protowire.BytesType {
			return nil
		}
		switch num {
		case 1:
			labels, err := ParseLabels(string(raw))
			if err != nil {
				return err
			}
			s.Stream = labels
		case 2:
			v, err := parseProtobufEntry(raw)
			if err != nil {
				return err
			}
			s.Values = append(s.Values, v)
		}
		return nil
	})
	if s.Stream == nil {
		s.Stream = map[string]string{}
	}
	return s, err
}

func parseProtobufEntry(b []byte) (json.RawMessage, error) {
	var (
		line string
		meta [][2]string
	)
	err := eachField(b, func(num protowire.Number, typ protowire.Type, raw []byte) error {
		if typ != protowire.BytesType {
			return nil
		}
		switch num {
		case 2:
			line = string(raw)
		case 3:
			var pair [2]string
			if err := eachField(raw, func(n protowire.Number, t protowire.Type, r []byte) error {
				if t != protowire.BytesType {
					return nil
				}
				switch n {
				case 1:
					pair[0] = string(r)
				case 2:
					pair[1] = string(r)
				}
				return nil
			}); err != nil {
				return err
			}
			meta = append(meta, pair)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Timestamp is a nested message with varint fields, parsed separately from
	// the walk above, which only surfaces length-delimited payloads.
	seconds, nanos, err := entryTimestamp(b)
	if err != nil {
		return nil, err
	}

	ts := strconv.FormatInt(seconds*1_000_000_000+nanos, 10)
	elems := []any{ts, line}
	if len(meta) > 0 {
		m := make(map[string]string, len(meta))
		for _, p := range meta {
			m[p[0]] = p[1]
		}
		elems = append(elems, m)
	}
	return json.Marshal(elems)
}

func entryTimestamp(entry []byte) (seconds, nanos int64, err error) {
	err = eachField(entry, func(num protowire.Number, typ protowire.Type, raw []byte) error {
		if num != 1 || typ != protowire.BytesType {
			return nil
		}
		for len(raw) > 0 {
			n, t, l := protowire.ConsumeTag(raw)
			if l < 0 {
				return protowire.ParseError(l)
			}
			raw = raw[l:]
			if t == protowire.VarintType {
				v, l := protowire.ConsumeVarint(raw)
				if l < 0 {
					return protowire.ParseError(l)
				}
				raw = raw[l:]
				switch n {
				case 1:
					seconds = int64(v)
				case 2:
					nanos = int64(int32(v))
				}
				continue
			}
			l = protowire.ConsumeFieldValue(n, t, raw)
			if l < 0 {
				return protowire.ParseError(l)
			}
			raw = raw[l:]
		}
		return nil
	})
	return
}

// eachField walks the top-level fields of a protobuf message. raw is the
// payload for length-delimited fields and nil for other wire types.
func eachField(b []byte, fn func(num protowire.Number, typ protowire.Type, raw []byte) error) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		var raw []byte
		if typ == protowire.BytesType {
			v, l := protowire.ConsumeBytes(b)
			if l < 0 {
				return protowire.ParseError(l)
			}
			raw = v
			b = b[l:]
		} else {
			l := protowire.ConsumeFieldValue(num, typ, b)
			if l < 0 {
				return protowire.ParseError(l)
			}
			b = b[l:]
		}
		if err := fn(num, typ, raw); err != nil {
			return err
		}
	}
	return nil
}

// ParseLabels parses a Prometheus-style label selector such as
// {job="a", node_id="b\"c"} into a map.
func ParseLabels(s string) (map[string]string, error) {
	s = strings.TrimSpace(s)
	if len(s) < 2 || s[0] != '{' || s[len(s)-1] != '}' {
		return nil, fmt.Errorf("invalid label set %q", s)
	}
	s = s[1 : len(s)-1]
	out := make(map[string]string)
	for {
		s = strings.TrimLeft(s, " \t\n")
		if s == "" {
			return out, nil
		}
		eq := strings.IndexByte(s, '=')
		if eq <= 0 {
			return nil, fmt.Errorf("invalid label set near %q", s)
		}
		name := strings.TrimSpace(s[:eq])
		s = strings.TrimLeft(s[eq+1:], " \t\n")
		if s == "" || s[0] != '"' {
			return nil, fmt.Errorf("label %q value is not quoted", name)
		}
		end := quotedEnd(s)
		if end < 0 {
			return nil, fmt.Errorf("label %q has unterminated value", name)
		}
		value, err := strconv.Unquote(s[:end])
		if err != nil {
			return nil, fmt.Errorf("label %q value: %w", name, err)
		}
		if !utf8.ValidString(value) {
			return nil, fmt.Errorf("label %q value is not valid UTF-8", name)
		}
		out[name] = value
		s = strings.TrimLeft(s[end:], " \t\n")
		if s == "" {
			return out, nil
		}
		if s[0] != ',' {
			return nil, fmt.Errorf("invalid label set near %q", s)
		}
		s = s[1:]
	}
}

// quotedEnd returns the index just past the closing quote of the
// double-quoted string at the start of s, or -1.
func quotedEnd(s string) int {
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
	return -1
}
