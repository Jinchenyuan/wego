package codec

import "bytes"

type rawCodec struct{}

func (rawCodec) Type() Type { return Raw }

func (rawCodec) MarshalAppend(dst []byte, value any) ([]byte, error) {
	data, ok := value.([]byte)
	if !ok {
		return dst, ErrInvalidMessage
	}
	return append(dst, data...), nil
}

func (rawCodec) Unmarshal(data []byte, value any) error {
	dst, ok := value.(*[]byte)
	if !ok || dst == nil {
		return ErrInvalidDestination
	}
	*dst = bytes.Clone(data)
	return nil
}
