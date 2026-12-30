package messaging

import (
	"maps"
	"slices"
	"strings"
)

// Message carries an opaque byte payload. MessageID identifies the logical
// message across retries. Key is an application key and need not be unique.
type Message struct {
	MessageID string
	Key       string
	Type      string
	Data      []byte
	Headers   map[string]string
}

// Validate accepts a type-only event or a nonempty payload. An empty ID
// asks Service.Publish to generate one. Caller-supplied IDs are opaque.
func (m Message) Validate() error {
	if strings.TrimSpace(m.Type) == "" && len(m.Data) == 0 {
		return ErrInvalidMessage
	}
	if m.MessageID != "" && strings.TrimSpace(m.MessageID) == "" {
		return ErrInvalidMessage
	}
	return nil
}

// Clone gives the caller independent ownership of Data and Headers.
func (m Message) Clone() Message {
	m.Data = slices.Clone(m.Data)
	m.Headers = maps.Clone(m.Headers)
	return m
}
