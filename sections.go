package imap

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/textproto"
	"strings"
	"sync"
)

// segment indexes the original wire representation. Fetching an attachment
// must preserve its transfer encoding, original field order and folding.
type segment struct {
	src         io.ReaderAt
	start, size int64
}

func (b segment) reader() *io.SectionReader { return io.NewSectionReader(b.src, b.start, b.size) }
func (b segment) sub(start, end int64) segment {
	start = min(max(start, 0), b.size)
	end = min(max(start, end), b.size)
	return segment{b.src, b.start + start, end - start}
}
func data(b []byte) segment { return segment{bytes.NewReader(b), 0, int64(len(b))} }

type body struct {
	header            []byte
	fields            textproto.MIMEHeader
	payload           segment
	major, minor, cte string
	params            map[string]string
	parts             []*body
	embedded          *body
	lines             int64
}

type indexer struct {
	ctx          context.Context
	count, bytes int
}

// Header and line scans run once per message or part. Their buffers are
// far larger than a typical header, so share them between commands.
var (
	headerReaders = sync.Pool{New: func() any { return bufio.NewReaderSize(nil, 8192) }}
	scanReaders   = sync.Pool{New: func() any { return bufio.NewReaderSize(nil, 32*1024) }}
)

func borrow(pool *sync.Pool, src io.Reader) (*bufio.Reader, func()) {
	r := pool.Get().(*bufio.Reader)
	r.Reset(src)
	return r, func() {
		r.Reset(nil)
		pool.Put(r)
	}
}

// readHeader returns the exact header including the separating blank line.
func readHeader(b segment) ([]byte, textproto.MIMEHeader, error) {
	r, done := borrow(&headerReaders, b.reader())
	defer done()
	var bytesRead []byte
	for {
		part, err := r.ReadSlice('\n')
		bytesRead = append(bytesRead, part...)
		if len(bytesRead) > 256*1024 {
			return nil, nil, ErrLimit
		}
		if err != nil && err != bufio.ErrBufferFull {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, nil, err
		}
		if bytes.HasSuffix(bytesRead, []byte("\r\n\r\n")) || bytes.HasSuffix(bytesRead, []byte("\n\n")) ||
			len(bytesRead) <= 2 && (string(bytesRead) == "\n" || string(bytesRead) == "\r\n") {
			break
		}
	}
	r.Reset(bytes.NewReader(bytesRead))
	fields, err := textproto.NewReader(r).ReadMIMEHeader()
	if err != nil {
		r.Reset(bytes.NewReader(wellFormed(bytesRead)))
		fields, err = textproto.NewReader(r).ReadMIMEHeader()
		if err != nil {
			fields = make(textproto.MIMEHeader)
		}
	}
	return bytesRead, fields, nil
}

// wellFormed keeps the fields of a damaged header that can be read: a line
// that is not a field, with the lines that continue it, is left out, and the
// blank line at the end is added when it is missing. One bad line must not
// hide the sender, the subject and the structure of a message.
func wellFormed(header []byte) []byte {
	out := make([]byte, 0, len(header)+4)
	keep := false
	for line := range bytes.SplitAfterSeq(header, []byte("\n")) {
		line = bytes.TrimRight(line, "\r\n")
		if len(line) == 0 {
			break
		}
		if line[0] != ' ' && line[0] != '\t' {
			name, value, ok := bytes.Cut(line, []byte(":"))
			name = bytes.TrimRight(name, " \t")
			keep = ok && validKeyword(string(name))
			line = append(append(append([]byte{}, name...), ':'), value...)
		}
		if keep {
			out = append(append(out, line...), "\r\n"...)
		}
	}
	return append(out, "\r\n"...)
}

func (idx *indexer) parse(raw segment, depth int) (*body, error) {
	if err := idx.ctx.Err(); err != nil {
		return nil, err
	}
	idx.count++
	if depth > 24 || idx.count > maxParts {
		return nil, ErrLimit
	}
	header, h, e := readHeader(raw)
	if e != nil {
		return nil, e
	}
	idx.bytes += len(header)
	if idx.bytes > 4*1024*1024 {
		return nil, ErrLimit
	}
	value := h.Get("Content-Type")
	if value == "" {
		value = "text/plain; charset=us-ascii"
	}
	typ, params, err := mime.ParseMediaType(value)
	major, minor, ok := strings.Cut(strings.ToUpper(typ), "/")
	if err != nil || !ok || major == "" || minor == "" {
		major, minor, params = "APPLICATION", "OCTET-STREAM", nil
	}
	p := &body{header: header, fields: h, major: major, minor: minor, params: params,
		payload: raw.sub(int64(len(header)), raw.size), cte: strings.ToUpper(strings.TrimSpace(h.Get("Content-Transfer-Encoding")))}
	if p.cte == "" {
		p.cte = "7BIT"
	}
	nested := major == "MESSAGE" && (minor == "RFC822" || minor == "GLOBAL")
	if nested && (p.cte == "BASE64" || p.cte == "QUOTED-PRINTABLE") {
		p.major, p.minor = "APPLICATION", "OCTET-STREAM"
		return p, nil
	}
	if major == "MULTIPART" {
		boundary := params["boundary"]
		if len(boundary) > 0 && len(boundary) <= 70 && !strings.ContainsAny(boundary, "\r\n") {
			_, parts, err := idx.scan(p.payload, []byte("--"+boundary))
			if err != nil {
				return nil, err
			}
			for _, piece := range parts {
				child, err := idx.parse(piece, depth+1)
				if err != nil {
					return nil, err
				}
				p.parts = append(p.parts, child)
			}
		}
		if len(p.parts) == 0 {
			p.major, p.minor = "APPLICATION", "OCTET-STREAM"
		}
	} else if major == "TEXT" || nested {
		p.lines, _, err = idx.scan(p.payload, nil)
		if err != nil {
			return nil, err
		}
		if nested {
			p.embedded, err = idx.parse(p.payload, depth+1)
			if err != nil {
				return nil, err
			}
		}
	}
	return p, nil
}

// scan bounds memory for an arbitrarily long body line. A multipart
// boundary owns the CRLF before its first dash (RFC 2046 section 5.1.1).
func (idx *indexer) scan(b segment, boundary []byte) (int64, []segment, error) {
	r, done := borrow(&scanReaders, b.reader())
	defer done()
	var lines, pos, previousBreak int64
	start := int64(-1)
	var parts []segment
	split := false
	for {
		if err := idx.ctx.Err(); err != nil {
			return 0, nil, err
		}
		line, err := r.ReadSlice('\n')
		offset := pos
		pos += int64(len(line))
		if err != nil && err != bufio.ErrBufferFull && !errors.Is(err, io.EOF) {
			return 0, nil, err
		}
		if len(line) > 0 && line[len(line)-1] == '\n' {
			lines++
		}
		if len(boundary) > 0 && !split && bytes.HasPrefix(line, boundary) {
			tail := bytes.TrimRight(line[len(boundary):], " \t\r\n")
			if len(tail) == 0 || bytes.Equal(tail, []byte("--")) {
				if start >= 0 {
					if len(parts) >= maxParts {
						return 0, nil, ErrLimit
					}
					parts = append(parts, b.sub(start, offset-previousBreak))
				}
				if len(tail) > 0 {
					return lines, parts, nil
				}
				start = pos
			}
		}
		split = err == bufio.ErrBufferFull
		if bytes.HasSuffix(line, []byte("\r\n")) {
			previousBreak = 2
		} else {
			previousBreak = 1
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	if start >= 0 && start < pos {
		parts = append(parts, b.sub(start, pos))
	}
	return lines, parts, nil
}

func subset(header []byte, names []string, invert bool) segment {
	want := make(map[string]bool, len(names))
	for _, v := range names {
		want[strings.ToUpper(v)] = true
	}
	var out bytes.Buffer
	include := false
	for line := range bytes.SplitAfterSeq(header, []byte("\n")) {
		if len(line) == 0 || string(line) == "\r\n" || string(line) == "\n" {
			break
		}
		if line[0] != ' ' && line[0] != '\t' {
			field, _, ok := bytes.Cut(line, []byte(":"))
			include = ok && want[strings.ToUpper(string(field))] != invert
		}
		if include {
			out.Write(line)
		}
	}
	out.WriteString("\r\n")
	return data(out.Bytes())
}

type section struct {
	indexes []uint32
	kind    string
	fields  []string
}

func parseSection(v string) (section, error) {
	var result section
	for len(v) > 0 && v[0] >= '0' && v[0] <= '9' {
		part, tail, more := strings.Cut(v, ".")
		n, err := decimal(part, false)
		if err != nil || len(result.indexes) >= 24 || more && tail == "" {
			return result, ErrSyntax
		}
		result.indexes = append(result.indexes, n)
		v = tail
	}
	kind, fields, has := strings.Cut(v, " ")
	result.kind = kind
	switch kind {
	case "", "TEXT", "HEADER", "MIME":
		if has || kind == "MIME" && len(result.indexes) == 0 {
			return result, ErrSyntax
		}
	case "HEADER.FIELDS", "HEADER.FIELDS.NOT":
		fields = strings.TrimSpace(fields)
		if !has || !strings.HasPrefix(fields, "(") || !strings.HasSuffix(fields, ")") {
			return result, ErrSyntax
		}
		result.fields = strings.Fields(fields[1 : len(fields)-1])
		if len(result.fields) == 0 || len(result.fields) > 256 {
			return result, ErrSyntax
		}
		for _, f := range result.fields {
			if !validKeyword(f) || strings.Contains(f, ":") {
				return result, ErrSyntax
			}
		}
	default:
		return result, ErrSyntax
	}
	return result, nil
}

func (sec section) node(root *body) (*body, bool) {
	p := root
	for i, n := range sec.indexes {
		top := i == 0
		if i > 0 && p.embedded != nil {
			p = p.embedded
			top = true
		}
		if len(p.parts) == 0 {
			if !top || n != 1 {
				return nil, false
			}
		} else if n > uint32(len(p.parts)) {
			return nil, false
		} else {
			p = p.parts[n-1]
		}
	}
	return p, true
}

func (sec section) resolve(root *body) (segment, bool) {
	p, ok := sec.node(root)
	if !ok {
		return segment{}, false
	}
	if len(sec.indexes) > 0 {
		switch sec.kind {
		case "":
			return p.payload, true
		case "MIME":
			return data(p.header), true
		default:
			if p.embedded == nil {
				return segment{}, false
			}
			p = p.embedded
		}
	}
	switch sec.kind {
	case "TEXT":
		return p.payload, true
	case "HEADER":
		return data(p.header), true
	case "HEADER.FIELDS", "HEADER.FIELDS.NOT":
		return subset(p.header, sec.fields, sec.kind == "HEADER.FIELDS.NOT"), true
	}
	return segment{}, false
}
