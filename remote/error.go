package remote

import (
	"context"
	"errors"

	"github.com/Jinchenyuan/wego/logger"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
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

// HandlerError records a failure on the server span before go-micro encodes it.
func HandlerError(ctx context.Context, endpoint string, err error) *Error {
	public := FromError(err)
	if public == nil {
		return nil
	}
	if public.Code == "internal" {
		logger.GetLogger("remote").ErrorContext(ctx, "RPC ", endpoint, " failed: ", err)
	}
	span := trace.SpanFromContext(ctx)
	span.SetStatus(codes.Error, public.Code)
	span.SetAttributes(attribute.String("wego.rpc.error_code", public.Code))
	return public
}
