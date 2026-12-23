package micro

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/Jinchenyuan/wego/remote"
	"go-micro.dev/v5/codec"
	microjson "go-micro.dev/v5/codec/json"
	"go-micro.dev/v5/transport/headers"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type jsonFrame struct{ bytes.Buffer }

func (*jsonFrame) Close() error { return nil }

func largeMessage(data string) *codec.Message {
	return &codec.Message{
		Header: map[string]string{
			headers.Endpoint: "Probe.Echo",
			"Content-Length": strconv.Itoa(len(data)),
		},
		Body: []byte(data),
	}
}

func TestRPCJSONFraming(t *testing.T) {
	data := strings.Repeat(" ", largeJSONFrame-3) + `"v"`
	for _, tc := range []struct {
		name  string
		kind  codec.MessageType
		size  string
		frame bool
	}{
		{"request", codec.Request, "", true},
		{"response", codec.Response, strconv.Itoa(len(data)), true},
		{"underreported", codec.Response, strconv.Itoa(largeJSONFrame), true},
		{"overreported", codec.Response, "99999", true},
		{"missing", codec.Response, "", false},
		{"invalid", codec.Response, "-1", false},
		{"oversize", codec.Response, "1048577", false},
		{"small", codec.Response, "12", false},
		{"event", codec.Event, "99999", false},
		{"stream", codec.Request, "99999", false},
		{"stream-reply", codec.Response, "99999", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := data
			if tc.name == "underreported" {
				body = strings.Repeat(" ", 4096) + data
			}
			m := largeMessage(body)
			m.Header["Content-Length"] = tc.size
			if strings.HasPrefix(tc.name, "stream") {
				m.Header[headers.Stream] = "1"
			}
			if tc.kind == codec.Response {
				m.Body = nil
			}
			buf := new(jsonFrame)
			buf.WriteString(body)
			c := newRPCJSONCodec(buf).(*rpcJSONCodec)
			if err := c.ReadHeader(m, tc.kind); err != nil {
				t.Fatal(err)
			}
			if selected := c.body != nil || c.responseSize != 0; selected != tc.frame {
				t.Fatalf("selected frame decode = %t", selected)
			}
			var got string
			if err := c.ReadBody(&got); err != nil || got != "v" {
				t.Fatalf("read: %q %v", got, err)
			}
			if c.body != nil || c.responseSize != 0 {
				t.Fatal("retained frame after ReadBody")
			}
		})
	}
}

func TestRPCJSONCompatibility(t *testing.T) {
	// The old decoder consumes one JSON value, including on a frame that
	// contains trailing input. Match its value and visible error.
	for _, suffix := range []string{
		`{"id":"one","extra":1}` + "\n", `{"id":"one"}{"id":"two"}`,
		`{"id":"ok"}junk`, `{"id":"x","id":"y"}`, `{"id":123}`,
		`{"id":`, `{]`, `null`, "",
	} {
		data := strings.Repeat(" ", largeJSONFrame) + suffix
		type value struct {
			ID string `json:"id"`
		}
		decode := func(factory codec.NewCodec, kind codec.MessageType) (v value, err error) {
			buf := new(jsonFrame)
			buf.WriteString(data)
			c := factory(buf)
			m := largeMessage(data)
			if kind == codec.Response {
				m.Body = nil
			}
			if err = c.ReadHeader(m, kind); err != nil {
				return
			}
			err = c.ReadBody(&v)
			return
		}
		for _, kind := range []codec.MessageType{codec.Request, codec.Response} {
			want, oldErr := decode(microjson.NewCodec, kind)
			got, err := decode(newRPCJSONCodec, kind)
			if got != want || (oldErr == nil) != (err == nil) || err != nil && err.Error() != oldErr.Error() {
				t.Errorf("frame %q, kind %d: got %+v, %v, want %+v, %v", suffix, kind, got, err, want, oldErr)
			}
		}
	}
}

type rejectedJSON struct{ calls int }

func (v *rejectedJSON) UnmarshalJSON([]byte) error {
	v.calls++
	return &json.SyntaxError{Offset: 1}
}

func TestRPCJSONCustomUnmarshal(t *testing.T) {
	body := strings.Repeat(" ", largeJSONFrame) + `{}`
	buf := new(jsonFrame)
	buf.WriteString(body)
	c := newRPCJSONCodec(buf)
	if err := c.ReadHeader(largeMessage(body), codec.Request); err != nil {
		t.Fatal(err)
	}
	var v rejectedJSON
	if err := c.ReadBody(&v); err == nil || v.calls != 1 {
		t.Fatalf("called UnmarshalJSON %d times, err %v", v.calls, err)
	}
}

func TestRPCJSONProtobuf(t *testing.T) {
	want := strings.Repeat("x", largeJSONFrame)
	buf := new(jsonFrame)
	c := newRPCJSONCodec(buf)
	if err := c.Write(nil, wrapperspb.String(want)); err != nil {
		t.Fatal(err)
	}
	if err := c.ReadHeader(largeMessage(buf.String()), codec.Request); err != nil {
		t.Fatal(err)
	}
	var got wrapperspb.StringValue
	if err := c.ReadBody(&got); err != nil || got.Value != want {
		t.Fatalf("protobuf bytes %d, error %v", len(got.Value), err)
	}
}

type brokenJSONFrame struct{ jsonFrame }

func (*brokenJSONFrame) Read([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestRPCJSONReadError(t *testing.T) {
	c := newRPCJSONCodec(new(brokenJSONFrame))
	if err := c.ReadHeader(largeMessage(strings.Repeat(" ", largeJSONFrame)), codec.Response); err != nil {
		t.Fatal(err)
	}
	if err := c.ReadBody(new(string)); err != io.ErrClosedPipe {
		t.Fatalf("read error: %v", err)
	}
}

type testGeneratedFrame struct{ Name string }

func (v testGeneratedFrame) WegoEncodeJSON(w *remote.JSONWriter) bool {
	w.Raw(`{"Name":`)
	if !w.String(v.Name) {
		return false
	}
	w.Raw("}")
	return true
}

type shortJSONWrite struct{ jsonFrame }

func (*shortJSONWrite) Write(b []byte) (int, error) { return len(b) - 1, nil }

func TestRPCJSONGeneratedWrite(t *testing.T) {
	var buf jsonFrame
	c := newRPCJSONCodec(&buf)
	for _, name := range []string{"hello", "中文", "escape\n<&>", strings.Repeat("x", 150<<10), "again"} {
		buf.Reset()
		v := testGeneratedFrame{Name: name}
		want, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Write(nil, v); err != nil || !bytes.Equal(buf.Bytes(), append(want, '\n')) {
			t.Fatalf("write of %d bytes gave %d, err %v", len(name), buf.Len(), err)
		}
	}
	if err := newRPCJSONCodec(new(shortJSONWrite)).Write(nil, testGeneratedFrame{}); err != io.ErrShortWrite {
		t.Fatalf("short write: %v", err)
	}
}
