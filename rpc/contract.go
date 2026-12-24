package rpc

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"unicode/utf8"

	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
	"google.golang.org/protobuf/proto"
)

// Registrar installs a complete interface atomically. A failed registration
// must leave all existing routes unchanged.
type Registrar interface {
	RegisterRPC(service string, methods ...Method) error
}

var (
	ErrInvalidClient  = errors.New("remote client is not configured")
	ErrInvalidHandler = errors.New("remote handler or registrar is nil")
	ErrRegistration   = errors.New("rpc: invalid or duplicate method")
)

// IsNil detects nil implementations hidden inside interface values.
func IsNil(v any) bool {
	if v == nil {
		return true
	}
	r := reflect.ValueOf(v)
	switch r.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice, reflect.Interface:
		return r.IsNil()
	}
	return false
}

// Method describes a typed unary handler independently of its transport.
type Method struct {
	name       string
	enc        codec.Codec
	newRequest func() any
	invoke     func(context.Context, any) (any, error)
	err        error
}

func (m Method) Name() string                                     { return m.name }
func (m Method) Codec() codec.Codec                               { return m.enc }
func (m Method) NewRequest() any                                  { return m.newRequest() }
func (m Method) Invoke(ctx context.Context, req any) (any, error) { return m.invoke(ctx, req) }

// Validate must succeed before the method can be invoked.
func (m Method) Validate() error {
	if m.err != nil {
		return m.err
	}
	if m.invoke == nil || m.name == "" || len(m.name) > protocol.MaxValue || !utf8.ValidString(m.name) {
		return ErrRegistration
	}
	return nil
}

// NewMethod adapts a typed function once at registration. The transport
// decodes into NewRequest and encodes the result of Invoke without reflect.Call.
func NewMethod[Req, Rsp any](name string, encoding codec.Type, handler func(context.Context, *Req) (*Rsp, error)) Method {
	enc, err := codec.Lookup(encoding)
	if err != nil {
		return Method{err: err}
	}
	if handler == nil {
		return Method{err: ErrRegistration}
	}
	switch encoding {
	case codec.Raw:
		_, in := any(new(Req)).(*[]byte)
		_, out := any(new(Rsp)).(*[]byte)
		if !in || !out {
			return Method{err: ErrRegistration}
		}
	case codec.Protobuf:
		_, in := any(new(Req)).(proto.Message)
		_, out := any(new(Rsp)).(proto.Message)
		if !in || !out {
			return Method{err: ErrRegistration}
		}
	}
	return Method{name: name, enc: enc, newRequest: func() any { return new(Req) },
		invoke: func(ctx context.Context, req any) (any, error) {
			arg, ok := req.(*Req)
			if !ok || arg == nil {
				return nil, codec.ErrInvalidMessage
			}
			rsp, err := handler(ctx, arg)
			if err != nil {
				return nil, err
			}
			if rsp == nil {
				return nil, codec.ErrInvalidMessage
			}
			if encoding == codec.Raw {
				return *any(rsp).(*[]byte), nil
			}
			return rsp, nil
		}}
}

// UnaryCall is a generated proxy's binding to a single endpoint.
type UnaryCall func(ctx context.Context, req, rsp any) error

// Bind snapshots the options. The contract always selects the wire codec.
func Bind(c Client, service, method string, encoding codec.Type, opts ...CallOption) UnaryCall {
	options := make([]CallOption, len(opts)+1)
	copy(options, opts)
	options[len(opts)] = WithCodec(encoding)
	return func(ctx context.Context, req, rsp any) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return c.Call(ctx, service, method, req, rsp, options...)
	}
}

// BindProtobuf allocates the response inside the binding. No partially
// decoded message escapes when decoding fails. Custom clients still receive
// the concrete protobuf pointer and the normal wire codec.
func BindProtobuf[T any](c Client, service, method string, opts ...CallOption) func(context.Context, any) (*T, error) {
	options := make([]CallOption, len(opts)+1)
	copy(options, opts)
	options[len(opts)] = func(o *CallOptions) {
		o.Codec = codec.Protobuf
		o.privateResponse = true
	}
	return func(ctx context.Context, req any) (*T, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rsp := new(T)
		if err := c.Call(ctx, service, method, req, rsp, options...); err != nil {
			return nil, err
		}
		return rsp, nil
	}
}

// DecodeRequest publishes a new request only after successful decoding.
func (m Method) DecodeRequest(data []byte) (any, error) {
	req := m.NewRequest()
	if err := decodeNew(m.enc, data, req); err != nil {
		return nil, err
	}
	return req, nil
}

// DecodeResponse preserves caller-owned targets on failure. Only a binding
// with its own unpublished destination can skip the protobuf staging copy.
func (o CallOptions) DecodeResponse(enc codec.Codec, data []byte, dst any) error {
	if o.privateResponse {
		return decodeNew(enc, data, dst)
	}
	return enc.Unmarshal(data, dst)
}

func decodeNew(enc codec.Codec, data []byte, dst any) error {
	if enc.Type() != codec.Protobuf {
		return enc.Unmarshal(data, dst)
	}
	msg, ok := dst.(proto.Message)
	if !ok || IsNil(msg) || !msg.ProtoReflect().IsValid() {
		return codec.ErrInvalidDestination
	}
	if err := proto.Unmarshal(data, msg); err != nil {
		return fmt.Errorf("%w: %w", codec.ErrUnmarshal, err)
	}
	return nil
}
