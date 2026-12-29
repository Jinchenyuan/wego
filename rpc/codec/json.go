package codec

import (
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/Jinchenyuan/wego/rpc/internal/fastjson"
)

// These aliases keep generated JSON methods independent of the transport.
type JSONWriter = fastjson.JSONWriter
type JSONReader = fastjson.JSONReader

type jsonCodec struct{}

func (jsonCodec) Type() Type { return JSON }

func (jsonCodec) MarshalAppend(dst []byte, value any) ([]byte, error) {
	if enc, ok := value.(interface{ WegoEncodeJSON(*JSONWriter) bool }); ok {
		w := JSONWriter(dst)
		if enc.WegoEncodeJSON(&w) {
			return w, nil
		}
		// The generated encoder can decline after writing a partial object.
		dst = w[:len(dst)]
	}
	b, err := json.Marshal(value)
	if err != nil {
		return dst, fmt.Errorf("%w: %w", ErrMarshal, err)
	}
	return append(dst, b...), nil
}

func (jsonCodec) Unmarshal(data []byte, value any) error {
	if !validPointer(value) {
		return ErrInvalidDestination
	}
	dst := reflect.ValueOf(value).Elem()
	tmp := reflect.New(dst.Type())
	if dec, ok := tmp.Interface().(interface{ WegoDecodeJSON(JSONReader) bool }); ok {
		if dec.WegoDecodeJSON(data) {
			dst.Set(tmp.Elem())
			return nil
		}
		tmp.Elem().SetZero()
	}
	if err := json.Unmarshal(data, tmp.Interface()); err != nil {
		return fmt.Errorf("%w: %w", ErrUnmarshal, err)
	}
	dst.Set(tmp.Elem())
	return nil
}
