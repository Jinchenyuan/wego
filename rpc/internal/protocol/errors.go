package protocol

import "errors"

var (
	ErrInvalidMagic           = errors.New("rpc: invalid magic")
	ErrUnsupportedVersion     = errors.New("rpc: unsupported version")
	ErrUnsupportedMessageType = errors.New("rpc: unsupported message type")
	ErrInvalidFlags           = errors.New("rpc: invalid flags")
	ErrInvalidRequestID       = errors.New("rpc: invalid request ID")
	ErrInvalidTimeout         = errors.New("rpc: invalid timeout")
	ErrInvalidMetadata        = errors.New("rpc: invalid metadata")
	ErrInvalidPayload         = errors.New("rpc: unexpected payload")
	ErrMetadataTooLarge       = errors.New("rpc: metadata too large")
	ErrBodyTooLarge           = errors.New("rpc: body too large")
	ErrFrameTooLarge          = errors.New("rpc: frame too large")
	ErrIncompleteFrame        = errors.New("rpc: incomplete frame")
)
