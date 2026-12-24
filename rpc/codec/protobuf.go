package codec

import (
	"fmt"

	"google.golang.org/protobuf/proto"
)

type protobufCodec struct{}

func (protobufCodec) Type() Type { return Protobuf }

func (protobufCodec) MarshalAppend(dst []byte, value any) ([]byte, error) {
	msg, ok := value.(proto.Message)
	if !ok || !validPointer(msg) || !msg.ProtoReflect().IsValid() {
		return dst, ErrInvalidMessage
	}
	out, err := (proto.MarshalOptions{}).MarshalAppend(dst, msg)
	if err != nil {
		return dst, fmt.Errorf("%w: %w", ErrMarshal, err)
	}
	return out, nil
}

func (protobufCodec) Unmarshal(data []byte, value any) error {
	msg, ok := value.(proto.Message)
	if !ok || !validPointer(msg) || !msg.ProtoReflect().IsValid() {
		return ErrInvalidDestination
	}
	// A failed proto.Unmarshal can reset or partially fill its target.
	// Commit via the protobuf API without copying generated message state.
	tmp := msg.ProtoReflect().New().Interface()
	if err := proto.Unmarshal(data, tmp); err != nil {
		return fmt.Errorf("%w: %w", ErrUnmarshal, err)
	}
	proto.Reset(msg)
	proto.Merge(msg, tmp)
	return nil
}
