package direct

import (
	"context"
	"errors"
	"maps"
	"unicode/utf8"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
	"github.com/Jinchenyuan/wego/rpc/internal/tracefields"
	"github.com/Jinchenyuan/wego/rpc/internal/transport"
)

var _ rpc.Registrar = (*Server)(nil)

// Metadata is an alias for rpc.Metadata for direct handlers.
func Metadata(ctx context.Context) map[string]string { return rpc.Metadata(ctx) }

// Register installs a typed unary handler. For Raw use []byte, and for
// Protobuf use the message struct as the generic argument (not a pointer).
func Register[Req, Rsp any](s *Server, service, name string, encoding codec.Type, handler func(context.Context, *Req) (*Rsp, error)) error {
	return s.RegisterRPC(service, rpc.NewMethod(name, encoding, handler))
}

// RegisterRPC validates the whole batch before publishing any of its routes.
func (s *Server) RegisterRPC(service string, methods ...rpc.Method) error {
	if s == nil || service == "" || len(service) > protocol.MaxValue || !utf8.ValidString(service) || len(methods) == 0 {
		return ErrRegistration
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return ErrClosed
	}
	if s.listener != nil {
		return ErrStarted
	}
	routes := s.routes[service]
	batch := make(map[string]rpc.Method, len(methods))
	for _, m := range methods {
		if err := m.Validate(); err != nil {
			return err
		}
		if _, exists := routes[m.Name()]; exists {
			return ErrRegistration
		}
		if _, exists := batch[m.Name()]; exists {
			return ErrRegistration
		}
		batch[m.Name()] = m
	}
	if routes == nil {
		s.routes[service] = batch
	} else {
		maps.Copy(routes, batch)
	}
	return nil
}

func (s *Server) dispatch(ctx context.Context, c *transport.Conn, f protocol.Frame) (code string, public *rpc.Error) {
	var done completions
	var result error
	defer func() {
		if recover() != nil {
			code, public = "internal", nil
		}
		if len(done) == 0 {
			return
		}
		if public != nil {
			result = public
		} else if code != "" {
			result = &Error{Code: code}
		}
		done.run(result)
	}()
	service, method, md, err := protocol.DecodeRequestMetadata(f.Metadata, s.cfg.limits)
	if err != nil {
		return "invalid_argument", nil
	}
	routes := s.routes[service]
	if routes == nil {
		return "service_not_found", nil
	}
	m, ok := routes[method]
	if !ok {
		return "method_not_found", nil
	}
	enc := m.Codec()
	if len(md) > 0 {
		ctx = tracefields.Extract(ctx, md)
		if len(md) > 0 {
			ctx = rpc.NewIncomingContext(ctx, md)
		}
	}
	if len(s.cfg.serverChain) > 0 {
		ctx, done, err = begin(ctx, rpc.CallInfo{Service: service, Method: method, Codec: enc.Type(), Server: true}, s.cfg.serverChain)
		if err != nil {
			// Only known framework statuses may escape a rejecting interceptor.
			switch status := Status(err); status {
			case "resource_exhausted", "unavailable", "canceled", "deadline_exceeded", "permission_denied", "unauthenticated", "invalid_argument":
				return status, nil
			default:
				return "internal", nil
			}
		}
	}
	if uint16(enc.Type()) != f.Header.Flags {
		return "unsupported_codec", nil
	}
	req, err := m.DecodeRequest(f.Body)
	if err != nil {
		return "invalid_argument", nil
	}
	if err := ctx.Err(); err != nil {
		return Status(err), nil
	}
	rsp, err := m.Invoke(ctx, req)
	if err := ctx.Err(); err != nil {
		return Status(err), nil
	}
	if err != nil {
		// Binary messages have no generated JSON response envelope.
		if enc.Type() != codec.JSON && errors.As(err, &public) && public != nil {
			return "application_error", public
		}
		return "internal", nil
	}
	c.Begin()
	if err := c.Encode(enc, rsp); err != nil {
		if errors.Is(err, protocol.ErrBodyTooLarge) || errors.Is(err, protocol.ErrFrameTooLarge) {
			return "resource_exhausted", nil
		}
		return "internal", nil
	}
	if len(done) != 0 {
		result = outcome(nil, rsp)
	}
	return "", nil
}
