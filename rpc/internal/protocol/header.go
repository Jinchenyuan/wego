package protocol

import (
	"encoding/binary"
	"io"
)

// Header is a logical representation. The wire layout never depends on Go padding.
type Header struct {
	Magic       uint16
	Version     uint8
	Type        MessageType
	Flags       uint16
	MetadataLen uint16
	RequestID   uint64
	BodyLen     uint32
	Timeout     uint32
}

func ValidateHeader(h Header, limits Limits) error {
	if h.Magic != Magic {
		return ErrInvalidMagic
	}
	if h.Version != Version {
		return ErrUnsupportedVersion
	}
	if err := limits.check(uint64(h.MetadataLen), uint64(h.BodyLen)); err != nil {
		return err
	}
	switch h.Type {
	case Request, Response:
		codec := h.Flags & CodecMask
		if codec < CodecJSON || codec > CodecProtobuf || h.Flags&^(CodecMask|FlagError) != 0 {
			return ErrInvalidFlags
		}
		if h.Flags&FlagError != 0 {
			if h.Type != Response {
				return ErrInvalidFlags
			}
			if h.BodyLen != 0 {
				return ErrInvalidPayload
			}
		}
	case Cancel, Ping, Pong, GoAway:
		if h.Flags != 0 {
			return ErrInvalidFlags
		}
		if h.MetadataLen != 0 || h.BodyLen != 0 {
			return ErrInvalidPayload
		}
	default:
		return ErrUnsupportedMessageType
	}
	needsID := h.Type == Request || h.Type == Response || h.Type == Cancel
	if needsID != (h.RequestID != 0) {
		return ErrInvalidRequestID
	}
	if h.Type != Request && h.Timeout != 0 {
		return ErrInvalidTimeout
	}
	return nil
}

// EncodeHeader writes exactly HeaderSize bytes, leaving dst unchanged on error.
func EncodeHeader(dst []byte, h Header, limits Limits) error {
	if len(dst) < HeaderSize {
		return io.ErrShortBuffer
	}
	if err := ValidateHeader(h, limits); err != nil {
		return err
	}
	putHeader(dst, h)
	return nil
}

func putHeader(dst []byte, h Header) {
	be := binary.BigEndian
	be.PutUint16(dst, h.Magic)
	dst[2], dst[3] = h.Version, byte(h.Type)
	be.PutUint16(dst[4:], h.Flags)
	be.PutUint16(dst[6:], h.MetadataLen)
	be.PutUint64(dst[8:], h.RequestID)
	be.PutUint32(dst[16:], h.BodyLen)
	be.PutUint32(dst[20:], h.Timeout)
}

func DecodeHeader(src []byte, limits Limits) (Header, error) {
	if len(src) < HeaderSize {
		return Header{}, ErrIncompleteFrame
	}
	be := binary.BigEndian
	h := Header{
		Magic: be.Uint16(src), Version: src[2], Type: MessageType(src[3]),
		Flags: be.Uint16(src[4:]), MetadataLen: be.Uint16(src[6:]),
		RequestID: be.Uint64(src[8:]), BodyLen: be.Uint32(src[16:]),
		Timeout: be.Uint32(src[20:]),
	}
	if err := ValidateHeader(h, limits); err != nil {
		return Header{}, err
	}
	return h, nil
}
