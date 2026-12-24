package fastjson

import (
	"bytes"
	"strconv"
	"unicode/utf8"
)

// JSONWriter is the scratch space used by wego-gen's optional JSON methods.
// Raw receives only literals selected by the generator.
type JSONWriter []byte

func (w *JSONWriter) Raw(s string) { *w = append(*w, s...) }
func (w *JSONWriter) Int(i int)    { *w = strconv.AppendInt(*w, int64(i), 10) }
func (w *JSONWriter) Bool(b bool)  { *w = strconv.AppendBool(*w, b) }

// String leaves escaping, HTML safety and UTF-8 repair to encoding/json.
func (w *JSONWriter) String(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= utf8.RuneSelf {
			r, n := utf8.DecodeRuneInString(s[i:])
			if n == 1 || r == '\u2028' || r == '\u2029' {
				return false
			}
			i += n - 1
			continue
		}
		if c < 0x20 || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			return false
		}
	}
	*w = append(*w, '"')
	*w = append(*w, s...)
	*w = append(*w, '"')
	return true
}

// JSONReader accepts only the compact layout emitted by the generated
// writer. A failed match discards this cursor and the temporary result.
// The original frame remains available to the standard decoder.
type JSONReader []byte

func (r *JSONReader) Match(s string) bool {
	if len(*r) < len(s) || string((*r)[:len(s)]) != s {
		return false
	}
	*r = (*r)[len(s):]
	return true
}

func (r *JSONReader) String(dst *string) bool {
	if !r.Match(`"`) {
		return false
	}
	for i := 0; i < len(*r); i++ {
		c := (*r)[i]
		if c == '"' {
			// Adjacent rows often share field values. Reuse the previous
			// immutable string, never a view into the incoming bytes.
			if *dst != string((*r)[:i]) {
				*dst = string((*r)[:i])
			}
			*r = (*r)[i+1:]
			return true
		}
		if c >= utf8.RuneSelf {
			_, n := utf8.DecodeRune((*r)[i:])
			if n == 1 {
				return false
			}
			i += n - 1
			continue
		}
		if c < 0x20 || c == '\\' {
			return false
		}
	}
	return false
}

func (r *JSONReader) Bool(dst *bool) bool {
	if r.Match("true") {
		*dst = true
		return true
	}
	if r.Match("false") {
		*dst = false
		return true
	}
	return false
}

func (r *JSONReader) Int(dst *int) bool {
	b := *r
	i := 0
	if len(b) > 0 && b[0] == '-' {
		i++
	}
	start := i
	for i < len(b) && b[i] >= '0' && b[i] <= '9' {
		i++
	}
	if i == start || (i-start > 1 && b[start] == '0') {
		return false
	}
	n, err := strconv.Atoi(string(b[:i]))
	if err != nil {
		return false
	}
	*dst = n
	*r = b[i:]
	return true
}

// RecordCapacity is a bounded hint only. Delimiters may also occur in
// string values, and only the parser determines the end of the array.
func (r JSONReader) RecordCapacity() int {
	rows, _, _ := bytes.Cut(r, []byte("]"))
	return min(1024, 1+bytes.Count(rows, []byte("},{")))
}
