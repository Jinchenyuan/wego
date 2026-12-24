package protocol

import (
	"io"
	"math"
	"slices"
)

// Frame borrows its metadata and payload. Writers compute lengths from the
// slices, ignoring any previous lengths in Header.
type Frame struct {
	Header   Header
	Metadata []byte
	Body     []byte
}

func (f Frame) checkedHeader(limits Limits) (Header, error) {
	if err := limits.check(uint64(len(f.Metadata)), uint64(len(f.Body))); err != nil {
		return Header{}, err
	}
	h := f.Header
	h.MetadataLen, h.BodyLen = uint16(len(f.Metadata)), uint32(len(f.Body))
	if err := ValidateHeader(h, limits); err != nil {
		return Header{}, err
	}
	if err := validateMetadata(h, f.Metadata); err != nil {
		return Header{}, err
	}
	return h, nil
}

// AppendFrame appends a validated frame. The append area must not overlap
// the input slices.
func AppendFrame(dst []byte, f Frame, limits Limits) ([]byte, error) {
	h, err := f.checkedHeader(limits)
	if err != nil {
		return dst, err
	}
	n := HeaderSize + len(f.Metadata) + len(f.Body)
	if n > math.MaxInt-len(dst) {
		return dst, ErrFrameTooLarge
	}
	dst = slices.Grow(dst, n)
	start := len(dst)
	dst = dst[:start+HeaderSize]
	putHeader(dst[start:], h)
	dst = append(dst, f.Metadata...)
	return append(dst, f.Body...), nil
}

// ParseFrame consumes one complete frame. On failure no bytes are consumed.
func ParseFrame(src []byte, limits Limits) (Frame, int, error) {
	h, err := DecodeHeader(src, limits)
	if err != nil {
		return Frame{}, 0, err
	}
	end := HeaderSize + int(h.MetadataLen)
	n := end + int(h.BodyLen)
	if len(src) < n {
		return Frame{}, 0, ErrIncompleteFrame
	}
	md := src[HeaderSize:end:end]
	if err := validateMetadata(h, md); err != nil {
		return Frame{}, 0, err
	}
	return Frame{h, md, src[end:n:n]}, n, nil
}

// ReadFrame borrows scratch for metadata and body when it fits. Keep it
// untouched until the consumer finishes. A malformed frame is connection-fatal.
func ReadFrame(r io.Reader, scratch []byte, limits Limits) (Frame, error) {
	// Reuse the same space for the header and payload. The decoded
	// header holds only values, so no reference survives this read.
	if cap(scratch) < HeaderSize {
		scratch = make([]byte, HeaderSize)
	}
	header := scratch[:HeaderSize]
	if _, err := io.ReadFull(r, header); err != nil {
		return Frame{}, err
	}
	h, err := DecodeHeader(header, limits)
	if err != nil {
		return Frame{}, err
	}
	m := int(h.MetadataLen)
	n := m + int(h.BodyLen)
	if cap(scratch) < n {
		scratch = make([]byte, n)
	}
	md, body := scratch[:m:m], scratch[m:n:n]
	if err := readPart(r, md); err != nil {
		return Frame{}, err
	}
	if err := validateMetadata(h, md); err != nil {
		return Frame{}, err
	}
	if err := readPart(r, body); err != nil {
		return Frame{}, err
	}
	return Frame{h, md, body}, nil
}

func readPart(r io.Reader, b []byte) error {
	_, err := io.ReadFull(r, b)
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// WriteFrame validates the entire frame before writing any bytes. The
// caller serializes writes and discards the connection on an I/O error.
func WriteFrame(w io.Writer, f Frame, limits Limits) error {
	h, err := f.checkedHeader(limits)
	if err != nil {
		return err
	}
	var header [HeaderSize]byte
	putHeader(header[:], h)
	for _, b := range [][]byte{header[:], f.Metadata, f.Body} {
		for len(b) != 0 {
			n, err := w.Write(b)
			if err != nil {
				return err
			}
			if n <= 0 || n > len(b) {
				return io.ErrShortWrite
			}
			b = b[n:]
		}
	}
	return nil
}

// SealFrame fills a reserved header after appending metadata and body in
// place. bodyStart is the absolute offset of the body in buf.
func SealFrame(buf []byte, bodyStart int, h Header, limits Limits) error {
	if bodyStart < HeaderSize || bodyStart > len(buf) {
		return ErrIncompleteFrame
	}
	f := Frame{h, buf[HeaderSize:bodyStart], buf[bodyStart:]}
	checked, err := f.checkedHeader(limits)
	if err != nil {
		return err
	}
	putHeader(buf, checked)
	return nil
}
