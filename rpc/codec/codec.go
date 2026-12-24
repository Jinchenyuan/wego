// Package codec implements the built-in Wego RPC payload encodings.
package codec

import (
	"errors"
	"reflect"

	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
)

type Type uint8

const (
	None     Type = protocol.CodecNone
	JSON     Type = protocol.CodecJSON
	Raw      Type = protocol.CodecRaw
	Protobuf Type = protocol.CodecProtobuf
)

var (
	ErrUnsupportedCodec   = errors.New("rpc: unsupported codec")
	ErrInvalidMessage     = errors.New("rpc: invalid message")
	ErrInvalidDestination = errors.New("rpc: invalid destination")
	ErrMarshal            = errors.New("rpc: marshal failed")
	ErrUnmarshal          = errors.New("rpc: unmarshal failed")
)

// Codec instances are safe for concurrent use. MarshalAppend preserves
// the existing prefix. Unmarshal replaces the destination on success and
// never retains the input bytes. Custom JSON methods must copy retained data.
type Codec interface {
	Type() Type
	MarshalAppend(dst []byte, value any) ([]byte, error)
	Unmarshal(data []byte, value any) error
}

// Lookup returns an immutable codec. Control frames have no payload codec.
func Lookup(t Type) (Codec, error) {
	switch t {
	case JSON:
		return jsonCodec{}, nil
	case Protobuf:
		return protobufCodec{}, nil
	case Raw:
		return rawCodec{}, nil
	default:
		return nil, ErrUnsupportedCodec
	}
}

func validPointer(v any) bool {
	r := reflect.ValueOf(v)
	return r.Kind() == reflect.Pointer && !r.IsNil()
}
