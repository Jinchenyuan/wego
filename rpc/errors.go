package rpc

import (
	"context"
	"errors"

	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
)

// Callers can check metadata and size violations with errors.Is without importing the
// internal wire protocol.
var (
	ErrInvalidMetadata  = protocol.ErrInvalidMetadata
	ErrBodyTooLarge     = protocol.ErrBodyTooLarge
	ErrMetadataTooLarge = protocol.ErrMetadataTooLarge
	ErrFrameTooLarge    = protocol.ErrFrameTooLarge
)

// Error contains only information the service intends to share with callers.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func NewError(code, message string) *Error { return &Error{Code: code, Message: message} }

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	return e.Code + ": " + e.Message
}

// FromError preserves explicit public errors and sanitizes private failures.
func FromError(err error) *Error {
	var public *Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &public) && public != nil:
		return public
	case errors.Is(err, context.Canceled):
		return NewError("canceled", context.Canceled.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return NewError("deadline_exceeded", context.DeadlineExceeded.Error())
	default:
		return NewError("internal", "remote method failed")
	}
}
