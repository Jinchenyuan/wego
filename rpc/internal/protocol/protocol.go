// Package protocol implements Wego RPC v1 framing independently of the
// transport, serialization libraries, and service runtime.
package protocol

import (
	"context"
	"math"
	"time"
)

const (
	Magic      = 0x5747
	Version    = 1
	HeaderSize = 24
)

type MessageType uint8

const (
	Request  MessageType = 0x01
	Response MessageType = 0x02
	Cancel   MessageType = 0x03
	Ping     MessageType = 0x04
	Pong     MessageType = 0x05
	GoAway   MessageType = 0x06

	// Reserved for a future protocol revision.
	StreamOpen  MessageType = 0x10
	StreamData  MessageType = 0x11
	StreamClose MessageType = 0x12
)

const (
	CodecNone     = 0
	CodecJSON     = 1
	CodecRaw      = 2
	CodecProtobuf = 3

	CodecMask = 0x000f
	FlagError = 0x0100
)

// TimeoutMillis converts a remaining deadline to a nonzero wire budget.
// A caller without a deadline leaves the header field at zero.
func TimeoutMillis(remaining time.Duration) (uint32, error) {
	if remaining <= 0 {
		return 0, context.DeadlineExceeded
	}
	ms := (remaining-1)/time.Millisecond + 1
	if ms > math.MaxUint32 {
		return math.MaxUint32, nil
	}
	return uint32(ms), nil
}
