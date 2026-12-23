// Package remote defines the dependencies of generated Wego RPC contracts.
package remote

import (
	"errors"
	"reflect"

	"go-micro.dev/v5/client"
)

type Registrar interface {
	RegisterRemote(handler any) error
}

type ClientProvider interface {
	RemoteClient() (client.Client, error)
}

var (
	ErrInvalidClient  = errors.New("remote client is not configured")
	ErrInvalidHandler = errors.New("remote handler or registrar is nil")
)

// IsNil also detects typed nils at registration and proxy construction time.
func IsNil(v any) bool {
	if v == nil {
		return true
	}
	value := reflect.ValueOf(v)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice, reflect.Interface:
		return value.IsNil()
	}
	return false
}
