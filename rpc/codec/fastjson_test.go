package codec

import (
	"bytes"
	"encoding/json"
	"testing"
)

type generated struct{ Text string }

func (v generated) WegoEncodeJSON(w *JSONWriter) bool {
	w.Raw(`{"Text":`)
	if !w.String(v.Text) {
		return false
	}
	w.Raw("}")
	return true
}

func (v *generated) WegoDecodeJSON(r JSONReader) bool {
	v.Text = "partial"
	return r.Match(`{"Text":`) && r.String(&v.Text) && r.Match("}") && len(r) == 0
}

func TestFastJSONFallback(t *testing.T) {
	c, _ := Lookup(JSON)
	for _, text := range []string{"hello", "中文", "\n<>&\"", "\u2028", "\xff"} {
		v := generated{Text: text}
		want, _ := json.Marshal(v)
		data, err := c.MarshalAppend([]byte("prefix"), v)
		if err != nil || string(data) != "prefix"+string(want) {
			t.Fatal(string(data), err)
		}
		var a, b generated
		if err := json.Unmarshal(want, &a); err != nil {
			t.Fatal(err)
		}
		if err := c.Unmarshal(data[6:], &b); err != nil {
			t.Fatal(err)
		}
		clear(data)
		if a != b {
			t.Fatal(a, b)
		}
	}
	dst := generated{Text: "untouched"}
	if err := c.Unmarshal(bytes.Repeat([]byte{'{'}, 2), &dst); err == nil || dst.Text != "untouched" {
		t.Fatal(dst, err)
	}
	if err := c.Unmarshal([]byte("{}"), &dst); err != nil || dst.Text != "" {
		t.Fatal(dst, err)
	}
}
