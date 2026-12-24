package detail

import (
	"bytes"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/Jinchenyuan/wego/remote"
	"github.com/Jinchenyuan/wego/rpc/codec"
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

func TestNativeGeneratedJSON(t *testing.T) {
	order := DetailedOrder{ID: "订单", Items: []OrderItem{{SKU: "A", Name: "中文", Quantity: 3}}}
	c, err := codec.Lookup(codec.JSON)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"plain", "escaped\n<&>"} {
		order.Items[0].Name = name
		req := &DetailsRPCPreviewRequest{Arg0: order}
		var w codec.JSONWriter
		if fast := req.WegoEncodeJSON(&w); fast != (name == "plain") {
			t.Fatalf("unexpected fast path %q: %v", name, fast)
		}
		data, err := c.MarshalAppend([]byte("prefix"), req)
		if err != nil {
			t.Fatal(err)
		}
		legacy, err := json.Marshal(&DetailsPreviewRequest{Arg0: order})
		if err != nil || !bytes.Equal(data, append([]byte("prefix"), legacy...)) {
			t.Fatal("request mismatch", err)
		}
		var got DetailsRPCPreviewRequest
		if err := c.Unmarshal(data[6:], &got); err != nil || !reflect.DeepEqual(got.Arg0, order) {
			t.Fatal(got, err)
		}
	}
	public := remote.NewError("invalid", "rejected")
	rsp := &DetailsRPCPreviewResponse{Error: public}
	var w codec.JSONWriter
	if rsp.WegoEncodeJSON(&w) {
		t.Fatal("business error must fall back")
	}
	data, err := c.MarshalAppend(nil, rsp)
	if err != nil {
		t.Fatal(err)
	}
	var out DetailsPreviewResponse
	if err := json.Unmarshal(data, &out); err != nil || !reflect.DeepEqual(out.Error, public) {
		t.Fatal(out, err)
	}
	var success DetailsRPCPreviewResponse
	if !success.WegoDecodeJSON(codec.JSONReader(`{"result":{"id":"ok","status":"accepted","items":[]}}`)) || success.Result.ID != "ok" {
		t.Fatal(success)
	}
}
