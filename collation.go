package imap

import (
	"bytes"
	"io"
	"mime"
	"strings"
	"unicode/utf8"
)

// Search, ordering and grouping share the same MIME and collation rules.
// Keep decoded octets when the header declares an unknown character set.
func decodedField(value string) (string, bool) {
	if !strings.Contains(value, "=?") {
		return value, utf8.ValidString(value)
	}
	decoded, err := (&mime.WordDecoder{CharsetReader: charsetReader}).DecodeHeader(value)
	if err == nil {
		return decoded, utf8.ValidString(decoded)
	}
	decoded, err = (&mime.WordDecoder{CharsetReader: func(_ string, r io.Reader) (io.Reader, error) { return r, nil }}).DecodeHeader(value)
	if err != nil {
		return value, false
	}
	return decoded, false
}

// No valid UTF-8 text starts with FF. RFC 5255 sorts unconvertible fields
// in byte order after successfully decoded fields.
func collationKey(value string, valid bool) string {
	if !valid || !utf8.ValidString(value) {
		return "\xff" + value
	}
	return UnicodeCasemap(value)
}

type textNeedle struct{ raw, key string }

func newNeedle(s string) textNeedle { return textNeedle{s, UnicodeCasemap(s)} }

func (n textNeedle) header(prefix, value string) bool {
	v, ok := decodedField(value)
	if !ok {
		return strings.Contains(prefix+v, n.raw)
	}
	return strings.Contains(UnicodeCasemap(prefix+v), n.key)
}

// Scan decoded text without retaining a large attachment. Validate to the
// end even after a match: a later malformed rune requires octet comparison
// of the entire transfer-decoded part, not a case fold of its valid prefix.
func (n textNeedle) stream(open func() io.Reader, label string) bool {
	reader, err := charsetReader(label, open())
	if err == nil {
		if found, valid := findStream(reader, n.key, true); valid {
			return found
		}
	}
	found, _ := findStream(open(), n.raw, false)
	return found
}

func findStream(r io.Reader, needle string, fold bool) (bool, bool) {
	if needle == "" {
		return true, true
	}
	var match bool
	buf := make([]byte, 32<<10+utf8.UTFMax)
	var tail string
	carry := 0
	for {
		n, err := r.Read(buf[carry:])
		block := buf[:carry+n]
		carry = 0
		if fold {
			// Retain only an incomplete final code point. An invalid
			// continuation byte anywhere else invalidates this part.
			if err == nil && len(block) > 0 && block[len(block)-1] >= utf8.RuneSelf {
				i := len(block) - 1
				for i > 0 && len(block)-i < utf8.UTFMax && !utf8.RuneStart(block[i]) {
					i--
				}
				if !utf8.FullRune(block[i:]) {
					carry = len(block) - i
					block = block[:i]
				}
			}
			if !utf8.Valid(block) {
				return false, false
			}
		}
		if !match && len(block) > 0 {
			var window string
			if fold {
				window = tail + UnicodeCasemap(string(block))
			} else if len(tail) == 0 && bytes.Contains(block, []byte(needle)) {
				return true, true
			} else {
				window = tail + string(block)
			}
			if strings.Contains(window, needle) {
				if !fold {
					return true, true
				}
				match = true
			}
			tail = window[max(0, len(window)-len(needle)+1):]
		}
		if err != nil {
			return match, err == io.EOF
		}
		if carry > 0 {
			copy(buf, buf[len(block):len(block)+carry])
		}
	}
}
