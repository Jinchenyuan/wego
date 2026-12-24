package protocol

import "math"

const (
	DefaultMaxMetadata = 16 << 10
	DefaultMaxBody     = 8 << 20
	MaxFields          = 64
	MaxKey             = 255
	MaxValue           = 8 << 10
)

// Limits applies to both directions. Zero fields select the defaults.
type Limits struct {
	MaxMetadata uint16
	MaxBody     uint32
}

// Check sizes before narrowing to the wire widths or the host's int.
func (l Limits) check(metadata, body uint64) error {
	if l.MaxMetadata == 0 {
		l.MaxMetadata = DefaultMaxMetadata
	}
	if l.MaxBody == 0 {
		l.MaxBody = DefaultMaxBody
	}
	switch {
	case metadata > uint64(l.MaxMetadata):
		return ErrMetadataTooLarge
	case body > uint64(l.MaxBody):
		return ErrBodyTooLarge
	case HeaderSize+metadata+body > math.MaxInt:
		return ErrFrameTooLarge
	}
	return nil
}

// CheckBody checks an encoded body before constructing a response header.
func (l Limits) CheckBody(n int) error { return l.check(0, uint64(n)) }
