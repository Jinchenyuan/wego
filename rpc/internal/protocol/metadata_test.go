package protocol

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestMetadataWire(t *testing.T) {
	raw, err := AppendUserMetadata(nil, "a.1_b-", "值", Limits{})
	if err != nil || !bytes.Equal(raw, []byte("\x06\x00\x03a.1_b-值")) {
		t.Fatal(raw, err)
	}
	raw, err = AppendMetadata(raw, "empty", "", Limits{})
	if err != nil {
		t.Fatal(err)
	}
	md, err := DecodeMetadata(raw, Limits{})
	clear(raw)
	if err != nil || md["a.1_b-"] != "值" || len(md) != 2 || md["empty"] != "" {
		t.Fatal(md, err)
	}
	for _, key := range []string{Service, Method, ErrorCode, ErrorMessage, TraceParent, TraceState, Baggage} {
		if _, err := AppendUserMetadata(nil, key, "override", Limits{}); !errors.Is(err, ErrInvalidMetadata) {
			t.Fatal(key, err)
		}
	}
}

func TestMetadataBounds(t *testing.T) {
	for _, b := range []string{"x", "xx", "\x00\x00\x00", "\x02\x00\x00a", "\x01\x00\x02ab", "\x01\x00\x00X", "\x01\x00\x01a\xff", "\x01\x00\x00a\x01\x00\x00a"} {
		if md, err := DecodeMetadata([]byte(b), Limits{}); !errors.Is(err, ErrInvalidMetadata) || md != nil {
			t.Fatalf("%x: %v", b, err)
		}
	}
	for _, key := range []string{"", "bad ", "a:b", "大", strings.Repeat("k", MaxKey+1)} {
		if _, err := AppendMetadata(nil, key, "", Limits{}); !errors.Is(err, ErrInvalidMetadata) {
			t.Error(key, err)
		}
	}
	if _, err := AppendMetadata(nil, "a", strings.Repeat("x", MaxValue+1), Limits{}); !errors.Is(err, ErrInvalidMetadata) {
		t.Fatal(err)
	}
	raw, err := AppendMetadata(nil, strings.Repeat("k", MaxKey), strings.Repeat("x", MaxValue), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err = AppendMetadata(raw, "b", strings.Repeat("x", DefaultMaxMetadata-len(raw)-4), Limits{})
	if err != nil || len(raw) != DefaultMaxMetadata {
		t.Fatal(len(raw), err)
	}
	if _, err := AppendMetadata(raw, "c", "", Limits{}); !errors.Is(err, ErrMetadataTooLarge) {
		t.Fatal(err)
	}
	if _, err := DecodeMetadata(raw, Limits{MaxMetadata: 12}); !errors.Is(err, ErrMetadataTooLarge) {
		t.Fatal(err)
	}
	raw = nil
	for i := range MaxFields {
		raw, err = AppendMetadata(raw, fmt.Sprint(i), "", Limits{})
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := AppendMetadata(raw, "more", "", Limits{}); !errors.Is(err, ErrInvalidMetadata) {
		t.Fatal(err)
	}
}

func TestRouteMetadata(t *testing.T) {
	var limits Limits
	prefix := []byte("header")
	raw, err := AppendRoute(bytes.Clone(prefix), "订单", "Get", limits)
	if err != nil || !bytes.HasPrefix(raw, prefix) {
		t.Fatal(raw, err)
	}
	raw = raw[len(prefix):]
	want, err := AppendMetadata(nil, Service, "订单", limits)
	if err != nil {
		t.Fatal(err)
	}
	want, err = AppendMetadata(want, Method, "Get", limits)
	if err != nil || !bytes.Equal(raw, want) {
		t.Fatal("different route encoding", err)
	}
	s, m, md, err := DecodeRequestMetadata(raw, limits)
	clear(raw)
	if err != nil || s != "订单" || m != "Get" || md != nil {
		t.Fatal(s, m, md, err)
	}

	// Peers may send fields in any order. All values must outlive the frame.
	raw = nil
	for _, p := range [][2]string{{Method, "Get"}, {"tenant", "blue"}, {TraceParent, "trace"}, {Service, "orders"}} {
		raw, err = AppendMetadata(raw, p[0], p[1], limits)
		if err != nil {
			t.Fatal(err)
		}
	}
	s, m, md, err = DecodeRequestMetadata(raw, limits)
	clear(raw)
	if err != nil || s != "orders" || m != "Get" || len(md) != 2 || md["tenant"] != "blue" || md[TraceParent] != "trace" {
		t.Fatal(s, m, md, err)
	}
	for _, bad := range []string{"", "\xff", strings.Repeat("x", MaxValue+1)} {
		for _, pair := range [][2]string{{bad, "m"}, {"s", bad}} {
			if out, err := AppendRoute(prefix, pair[0], pair[1], limits); err != ErrInvalidMetadata || !bytes.Equal(out, prefix) {
				t.Fatal("accepted invalid route", err)
			}
		}
	}
	tiny := Limits{MaxMetadata: uint16(len(want) - 1)}
	if _, err := AppendRoute(nil, "订单", "Get", tiny); err != ErrMetadataTooLarge {
		t.Fatal(err)
	}
	if _, _, _, err := DecodeRequestMetadata(want, tiny); err != ErrMetadataTooLarge {
		t.Fatal(err)
	}
	for _, invalid := range [][]byte{nil, want[:len(want)-1], append(bytes.Clone(want), want...), append(bytes.Clone(want), []byte("\x0a\x00\x01error-codex")...)} {
		if s, m, fields, err := DecodeRequestMetadata(invalid, limits); err != ErrInvalidMetadata || s != "" || m != "" || fields != nil {
			t.Fatal("partially decoded bad route", s, m, fields, err)
		}
	}
}
