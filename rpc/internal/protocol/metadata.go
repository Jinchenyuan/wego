package protocol

import (
	"bytes"
	"encoding/binary"
	"unicode/utf8"
)

const (
	Service      = "service"
	Method       = "method"
	TraceParent  = "traceparent"
	TraceState   = "tracestate"
	Baggage      = "baggage"
	ErrorCode    = "error-code"
	ErrorMessage = "error-message"
)

// AppendUserMetadata keeps application fields out of the runtime's namespace.
func AppendUserMetadata(dst []byte, key, value string, limits Limits) ([]byte, error) {
	switch key {
	case Service, Method, TraceParent, TraceState, Baggage, ErrorCode, ErrorMessage:
		return dst, ErrInvalidMetadata
	}
	return AppendMetadata(dst, key, value, limits)
}

// AppendMetadata appends one field to a metadata-only buffer.
func AppendMetadata(dst []byte, key, value string, limits Limits) ([]byte, error) {
	if len(key) == 0 || len(key) > MaxKey || len(value) > MaxValue {
		return dst, ErrInvalidMetadata
	}
	if err := limits.check(uint64(len(dst))+uint64(3+len(key)+len(value)), 0); err != nil {
		return dst, err
	}
	out := appendField(dst, key, value)
	if _, err := scanMetadata(out, nil); err != nil {
		return dst, err
	}
	return out, nil
}

func appendField(dst []byte, key, value string) []byte {
	dst = append(dst, byte(len(key)))
	dst = binary.BigEndian.AppendUint16(dst, uint16(len(value)))
	dst = append(dst, key...)
	return append(dst, value...)
}

// AppendRoute begins a new metadata section with two distinct, fixed keys.
// The rest of dst (normally the reserved frame header) is not metadata.
func AppendRoute(dst []byte, service, method string, limits Limits) ([]byte, error) {
	if len(service) == 0 || len(service) > MaxValue || len(method) == 0 || len(method) > MaxValue ||
		!utf8.ValidString(service) || !utf8.ValidString(method) {
		return dst, ErrInvalidMetadata
	}
	n := 6 + len(Service) + len(service) + len(Method) + len(method)
	if err := limits.check(uint64(n), 0); err != nil {
		return dst, err
	}
	return appendField(appendField(dst, Service, service), Method, method), nil
}

// DecodeMetadata returns owned strings. Frame parsing only scans the fields.
func DecodeMetadata(src []byte, limits Limits) (map[string]string, error) {
	if err := limits.check(uint64(len(src)), 0); err != nil {
		return nil, err
	}
	fields := make(map[string]string)
	if _, err := scanMetadata(src, func(key, value []byte) {
		fields[string(key)] = string(value)
	}); err != nil {
		return nil, err
	}
	return fields, nil
}

// DecodeRequestMetadata returns owned strings even after the frame is reused.
// Most calls have only the two routing fields and need no map.
func DecodeRequestMetadata(src []byte, limits Limits) (service, method string, fields map[string]string, err error) {
	if err := limits.check(uint64(len(src)), 0); err != nil {
		return "", "", nil, err
	}
	set, err := scanMetadata(src, func(key, value []byte) {
		switch string(key) {
		case Service:
			service = string(value)
		case Method:
			method = string(value)
		default:
			if fields == nil {
				fields = make(map[string]string)
			}
			fields[string(key)] = string(value)
		}
	})
	if err != nil || set != hasService|hasMethod {
		return "", "", nil, ErrInvalidMetadata
	}
	return service, method, fields, nil
}

type fieldSet uint8

const (
	hasService fieldSet = 1 << iota
	hasMethod
	hasCode
	hasMessage
)

func validateMetadata(h Header, src []byte) error {
	set, err := scanMetadata(src, nil)
	if err != nil {
		return err
	}
	if h.Type == Request && set&(hasService|hasMethod) != hasService|hasMethod {
		return ErrInvalidMetadata
	}
	if h.Flags&FlagError != 0 {
		if set&hasCode == 0 {
			return ErrInvalidMetadata
		}
	} else if set&(hasCode|hasMessage) != 0 {
		return ErrInvalidMetadata
	}
	return nil
}

func scanMetadata(src []byte, visit func(key, value []byte)) (fieldSet, error) {
	// The field count is bounded. Keep borrowed keys on the stack so
	// duplicate detection needs neither a map nor allocated strings.
	var keys [MaxFields][]byte
	var set fieldSet
	for i := 0; len(src) != 0; i++ {
		if len(src) < 3 || i >= MaxFields {
			return 0, ErrInvalidMetadata
		}
		k, v := int(src[0]), int(binary.BigEndian.Uint16(src[1:]))
		src = src[3:]
		if k == 0 || v > MaxValue || k+v > len(src) {
			return 0, ErrInvalidMetadata
		}
		key, value := src[:k], src[k:k+v]
		src = src[k+v:]
		for _, c := range key {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
				return 0, ErrInvalidMetadata
			}
		}
		if !utf8.Valid(value) {
			return 0, ErrInvalidMetadata
		}
		for _, prior := range keys[:i] {
			if bytes.Equal(key, prior) {
				return 0, ErrInvalidMetadata
			}
		}
		keys[i] = key
		switch string(key) {
		case Service, Method, ErrorCode:
			if v == 0 {
				return 0, ErrInvalidMetadata
			}
			switch string(key) {
			case Service:
				set |= hasService
			case Method:
				set |= hasMethod
			case ErrorCode:
				set |= hasCode
			}
		case ErrorMessage:
			set |= hasMessage
		}
		if visit != nil {
			visit(key, value)
		}
	}
	return set, nil
}
