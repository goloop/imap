package imap

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"mime/quotedprintable"
	"os"
)

// A message has at most one decoded spool. Repeated partials share the
// same disk range. A size-only request never needs to create a file.
type binaryBatch struct {
	file   *os.File
	offset int64
	parts  map[binaryKey]decodedPart
}
type binaryKey struct {
	node  *body
	whole bool
}
type decodedPart struct {
	span segment
	nul  bool
}

func (b *binaryBatch) close() {
	if b.file != nil {
		name := b.file.Name()
		_ = b.file.Close()
		_ = os.Remove(name)
	}
}

func (b *binaryBatch) get(root *body, a attribute) (decodedPart, bool) {
	p, _ := a.section.node(root)
	d, ok := b.parts[binaryKey{p, len(a.section.indexes) == 0}]
	return d, ok
}

func (b *binaryBatch) add(ctx context.Context, dir string, root *body, a attribute) error {
	p, ok := a.section.node(root)
	if !ok || len(p.parts) > 0 || p.embedded != nil {
		if a.sizeOnly {
			return ErrMessage
		}
		return nil
	}
	key := binaryKey{p, len(a.section.indexes) == 0}
	if d, ok := b.parts[key]; ok && (d.span.src != nil || a.sizeOnly) {
		return nil
	}
	if b.parts == nil {
		b.parts = make(map[binaryKey]decodedPart)
	}
	var src io.Reader = p.payload.reader()
	switch p.cte {
	case "QUOTED-PRINTABLE":
		src = quotedprintable.NewReader(src)
	case "BASE64":
		src = base64.NewDecoder(base64.StdEncoding, src)
	case "7BIT", "8BIT", "BINARY":
	default:
		return errCTE
	}
	// An empty section includes the message header. MIME encoded words in
	// those fields are outside Content-Transfer-Encoding and are kept.
	if key.whole {
		src = io.MultiReader(bytes.NewReader(p.header), src)
	}
	d := decodedPart{}
	out := io.Discard
	if !a.sizeOnly {
		if b.file == nil {
			f, e := os.CreateTemp(dir, ".imap-decoded-")
			if e != nil {
				return e
			}
			b.file = f
		}
		out = b.file
		d.span.src, d.span.start = b.file, b.offset
	}
	var err error
	d.span.size, d.nul, err = decodeTo(ctx, out, src, p.major == "TEXT")
	if err != nil {
		return err
	}
	if !a.sizeOnly {
		b.offset += d.span.size
	}
	b.parts[key] = d
	return nil
}

// Text uses canonical CRLF, even for base64 text authored with LF only.
// Keep at most one input block and one normalized block regardless of
// the message size or the length of a single line.
func decodeTo(ctx context.Context, w io.Writer, r io.Reader, text bool) (int64, bool, error) {
	buf := make([]byte, 32<<10)
	var normalized []byte
	if text {
		normalized = make([]byte, 0, len(buf)*2+2)
	}
	var size int64
	var nul, pendingCR bool
	for {
		if e := ctx.Err(); e != nil {
			return 0, false, e
		}
		n, e := r.Read(buf)
		if e != nil && e != io.EOF {
			return 0, false, ErrMessage
		}
		block := buf[:n]
		nul = nul || bytes.IndexByte(block, 0) >= 0
		if text {
			normalized = normalized[:0]
			for _, c := range block {
				if pendingCR {
					normalized = append(normalized, '\r', '\n')
					pendingCR = false
					if c == '\n' {
						continue
					}
				}
				switch c {
				case '\r':
					pendingCR = true
				case '\n':
					normalized = append(normalized, '\r', '\n')
				default:
					normalized = append(normalized, c)
				}
			}
			if pendingCR && e == io.EOF {
				normalized = append(normalized, '\r', '\n')
			}
			block = normalized
		}
		if len(block) > 0 {
			wrote, err := w.Write(block)
			if err != nil {
				return 0, false, err
			}
			if wrote != len(block) {
				return 0, false, io.ErrShortWrite
			}
			size += int64(wrote)
		}
		if e == io.EOF {
			return size, nul, nil
		}
	}
}
