package detail

import (
	"bytes"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/Jinchenyuan/wego/remote"
)

func TestGeneratedJSON(t *testing.T) {
	for _, rows := range [][]OrderItem{
		nil, {},
		{{SKU: "商品", Name: "蓝色🍎", Cents: math.MinInt, Available: true}, {SKU: "x", Name: "蓝色🍎", Quantity: math.MaxInt}},
		{{SKU: "},{", Name: "]"}, {SKU: "", Name: ""}},
	} {
		order := DetailedOrder{ID: "订单", Items: rows}
		req := DetailsPreviewRequest{Arg0: order}
		rsp := DetailsPreviewResponse{Result: order}
		for _, v := range []interface{ WegoEncodeJSON(*remote.JSONWriter) bool }{&req, &rsp} {
			var buf remote.JSONWriter
			want, err := json.Marshal(v)
			if err != nil || !v.WegoEncodeJSON(&buf) || !bytes.Equal(buf, want) {
				t.Fatalf("encoding mismatch: %s vs %s, %v", buf, want, err)
			}
			var in DetailsPreviewRequest
			var out DetailsPreviewResponse
			if v == &req {
				if !in.WegoDecodeJSON(remote.JSONReader(buf)) {
					t.Fatal("request rejected")
				}
				clear(buf)
				if !reflect.DeepEqual(in, req) {
					t.Fatalf("request mismatch: %+v", in)
				}
			} else {
				if !out.WegoDecodeJSON(append(remote.JSONReader(buf), '\n')) || !reflect.DeepEqual(out, rsp) {
					t.Fatalf("response mismatch: %+v", out)
				}
			}
		}
	}
}

func TestGeneratedJSONFallback(t *testing.T) {
	for _, s := range []string{"<&>", "quote\"", "line\n", "\\", "\xff", "\u2028", "\u2029"} {
		var w remote.JSONWriter
		req := DetailsPreviewRequest{Arg0: DetailedOrder{ID: s}}
		if req.WegoEncodeJSON(&w) {
			t.Errorf("expected fallback for %q", s)
		}
	}
	var w remote.JSONWriter
	rsp := DetailsPreviewResponse{Error: remote.NewError("invalid", "rejected")}
	if rsp.WegoEncodeJSON(&w) {
		t.Fatal("dropped error")
	}
	const frame = `{"arg0":{"id":"a","status":"ok","items":[{"sku":"k","name":"v","quantity":10,"cents":1,"available":true}]}}`
	for _, data := range []string{
		frame + "{}", frame[:len(frame)-1], frame + " \n",
		strings.Replace(frame, "10", "01", 1), strings.Replace(frame, "10", "+1", 1),
		strings.Replace(frame, "10", "999999999999999999999", 1),
		strings.Replace(frame, "true", "falsex", 1), strings.Replace(frame, "true", "null", 1),
		strings.Replace(frame, `"a"`, `"\u0061"`, 1), strings.Replace(frame, `"k"`, "\"\xff\"", 1),
		strings.Replace(frame, `"id"`, `"extra":true,"id"`, 1),
		strings.Replace(frame, `"id"`, `"ID"`, 1),
	} {
		v := DetailsPreviewRequest{Arg0: DetailedOrder{ID: "untouched"}}
		if v.WegoDecodeJSON([]byte(data)) || v.Arg0.ID != "untouched" || v.Arg0.Items != nil {
			t.Errorf("accepted or partly decoded %q", data)
		}
	}
}

func FuzzGeneratedJSON(f *testing.F) {
	f.Add([]byte(`{"arg0":{"id":"a","status":"b","items":[]}}`))
	f.Add([]byte(`{"arg0":{"id":"订单","status":"b","items":[{"sku":"","name":"n","quantity":-1,"cents":0,"available":false}]}}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		var got, want DetailsPreviewRequest
		if !got.WegoDecodeJSON(data) {
			if !reflect.DeepEqual(got, want) {
				t.Fatal("modified on fallback")
			}
			return
		}
		if err := json.Unmarshal(data, &want); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("different results for %q: %v", data, err)
		}
	})
}
