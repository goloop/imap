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
