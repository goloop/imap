package imap

import (
	"context"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/unicode/norm"
)

func ascii(v string) bool {
	for i := 0; i < len(v); i++ {
		if v[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// ValidMailboxName reports whether a UTF-8 path can be served as one
// mailbox. Stores may set stricter limits. Names must already use NFC,
// so that SELECT, RENAME and CREATE agree on the same path.
func ValidMailboxName(v string) bool {
	return validName(v) && validMailboxText(v)
}

func validMailboxText(v string) bool {
	if !safe(v) || strings.HasPrefix(v, "\uFEFF") || !norm.NFC.IsNormalString(v) {
		return false
	}
	for _, r := range v {
		if r >= 128 && !unicode.IsGraphic(r) && !unicode.In(r, unicode.Co, unicode.Cf) {
			return false
		}
	}
	return true
}

func charsetReader(label string, in io.Reader) (io.Reader, error) {
	if label == "" || strings.EqualFold(label, "utf-8") || strings.EqualFold(label, "us-ascii") {
		return in, nil
	}
	enc, e := ianaindex.MIME.Encoding(label)
	if e != nil || enc == nil {
		return nil, errCharset
	}
	return enc.NewDecoder().Reader(in), nil
}

func validateAppend(ctx context.Context, file io.ReaderAt, size int64, international bool) error {
	root, err := (&indexer{ctx: ctx}).parse(segment{src: file, size: size}, 0)
	if err != nil {
		return err
	}
	var check func(*body) error
	check = func(p *body) error {
		if !utf8.Valid(p.header) || !international && !ascii(string(p.header)) {
			return ErrMessage
		}
		for _, child := range p.parts {
			if err := check(child); err != nil {
				return err
			}
		}
		if p.embedded != nil {
			return check(p.embedded)
		}
		return nil
	}
	return check(root)
}

// UnicodeCasemap builds an i;unicode-casemap comparison key from UTF-8
// (RFC 5051 section 2). Compare keys in byte order. Invalid UTF-8 falls
// back to the original octets. Decode other character sets first.
func UnicodeCasemap(s string) string {
	if ascii(s) {
		return strings.ToUpper(s)
	}
	if !utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		r = unicode.ToTitle(r)
		if r < utf8.RuneSelf {
			b.WriteByte(byte(r))
		} else {
			// Decompose each titlecased code point on its own. Applying
			// normalization to the whole string would reorder marks across
			// boundaries or insert a stream-safe combining grapheme joiner.
			b.WriteString(norm.NFKD.String(string(r)))
		}
	}
	return b.String()
}
