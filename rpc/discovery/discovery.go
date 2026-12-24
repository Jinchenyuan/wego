// Package discovery defines the Wego RPC registry and resolver contracts.
// Implementations publish only endpoints that speak multiplexed Wego RPC v1.
package discovery

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
)

var (
	ErrInvalidInstance = errors.New("rpc: invalid service instance")
	ErrConflict        = errors.New("rpc: instance ID already registered")
	ErrNoInstances     = errors.New("rpc: service has no instances")
	ErrUnavailable     = errors.New("rpc: service discovery or nodes unavailable")
	ErrClosed          = errors.New("rpc: registration closed")
)

// Instance identifies one endpoint within a service. IDs are unique per
// service. Address must be a dialable TCP host:port, not a wildcard listener.
type Instance struct {
	Service string `json:"service"`
	ID      string `json:"id"`
	Address string `json:"address"`
	Weight  uint16 `json:"weight,omitempty"` // Zero defaults to one for weighted selection.
}

func ValidName(name string) bool {
	return name != "" && name != "." && name != ".." && len(name) <= protocol.MaxValue && utf8.ValidString(name) &&
		strings.IndexFunc(name, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}

func (n Instance) Validate() error {
	if !ValidName(n.Service) || !ValidName(n.ID) {
		return ErrInvalidInstance
	}
	host, port, err := net.SplitHostPort(n.Address)
	if err != nil || !ValidName(host) || strings.ContainsAny(host, "/\\") {
		return ErrInvalidInstance
	}
	ip, _, _ := strings.Cut(host, "%")
	if addr := net.ParseIP(ip); addr != nil && addr.IsUnspecified() {
		return ErrInvalidInstance
	}
	p, err := strconv.ParseUint(port, 10, 16)
	if err != nil || p == 0 {
		return ErrInvalidInstance
	}
	return nil
}

// Registry publishes an instance until the registration is closed or ctx
// ends. Register must never replace a competing live owner of the same ID.
type Registry interface {
	Register(ctx context.Context, instance Instance) (Registration, error)
}

// Registration owns exactly one instance. Err reports renewal failures.
// Close stops renewal and withdraws only this registration. It is idempotent.
type Registration interface {
	Err() error
	Close(ctx context.Context) error
}

// Resolver delivers a complete initial snapshot (possibly empty), then
// complete replacements, in order. Watch blocks until ctx ends or an error
// occurs. It must not call publish after returning.
type Resolver interface {
	Watch(ctx context.Context, service string, publish func([]Instance)) error
}
