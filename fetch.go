package imap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

type attribute struct {
	label         string
	literal, peek bool
	partial       bool
	offset, count uint32
	section       section
}

func parseAttribute(v string) (attribute, error) {
	a := attribute{label: v, peek: true}
	switch v {
	case "FLAGS", "UID", "INTERNALDATE", "ENVELOPE", "BODYSTRUCTURE", "BODY", "RFC822.SIZE":
		return a, nil
	case "RFC822", "RFC822.HEADER", "RFC822.TEXT":
		a.peek = v == "RFC822.HEADER"
		if v != "RFC822" {
			a.section.kind = strings.TrimPrefix(v, "RFC822.")
		}
		a.literal = true
		return a, nil
	}
	prefix, spec, ok := strings.Cut(v, "[")
	if !ok || prefix != "BODY" && prefix != "BODY.PEEK" {
		return a, ErrSyntax
	}
	section, part, ok := strings.Cut(spec, "]")
	if !ok {
		return a, ErrSyntax
	}
	var err error
	a.section, err = parseSection(section)
	if err != nil {
		return a, err
	}
	a.peek, a.literal = prefix == "BODY.PEEK", true
	a.label = "BODY[" + section + "]"
	if part != "" {
		if !strings.HasPrefix(part, "<") || !strings.HasSuffix(part, ">") {
			return a, ErrSyntax
		}
		pos, count, ok := strings.Cut(part[1:len(part)-1], ".")
		if !ok {
			return a, ErrSyntax
		}
		a.offset, err = decimal(pos, true)
		if err != nil {
			return a, err
		}
		a.count, err = decimal(count, false)
		if err != nil {
			return a, err
		}
		a.partial = true
		a.label += "<" + num(a.offset) + ">"
	}
	return a, nil
}

func attributes(args []token, uid bool) ([]attribute, error) {
	var names []string
	if len(args) == 1 {
		switch args[0].upper() {
		case "ALL":
			names = []string{"FLAGS", "INTERNALDATE", "RFC822.SIZE", "ENVELOPE"}
		case "FULL":
			names = []string{"FLAGS", "INTERNALDATE", "RFC822.SIZE", "ENVELOPE", "BODY"}
		case "FAST":
			names = []string{"FLAGS", "INTERNALDATE", "RFC822.SIZE"}
		default:
			names = []string{args[0].upper()}
		}
	} else {
		list, tail, err := group(args)
		if err != nil || len(tail) != 0 || len(list) == 0 || len(list) > 100 {
			return nil, ErrSyntax
		}
		for _, v := range list {
			names = append(names, v.upper())
		}
	}
	var parsed []attribute
	included := map[string]bool{}
	if uid {
		parsed = append(parsed, attribute{label: "UID", peek: true})
		included["UID"] = true
	}
	for _, v := range names {
		if included[v] {
			continue
		}
		a, e := parseAttribute(v)
		if e != nil {
			return nil, e
		}
		parsed = append(parsed, a)
		included[v] = true
	}
	return parsed, nil
}

func (s *session) fetch(ctx context.Context, uids []uint32, args []token, uid bool) error {
	fields, e := attributes(args, uid)
	if e != nil {
		return e
	}
	for _, id := range uids {
		if err := ctx.Err(); err != nil {
			return err
		}
		seq, m := s.selected.position(id)
		if m == nil {
			continue
		}
		if err := s.fetchOne(ctx, seq, m, fields); err != nil && !errors.Is(err, ErrMissing) {
			return err
		}
	}
	return nil
}

func (s *session) fetchOne(ctx context.Context, seq int, m *Entry, fields []attribute) error {
	wantContent, needTree, needHeader, mark, flags := false, false, false, false, false
	for _, a := range fields {
		switch a.label {
		case "FLAGS":
			flags = true
		case "ENVELOPE":
			needHeader = true
		case "BODY", "BODYSTRUCTURE":
			needTree = true
		}
		if a.literal {
			wantContent = true
			if !a.peek {
				mark = true
			}
			if len(a.section.indexes) > 0 {
				needTree = true
			}
			if a.section.kind != "" {
				needHeader = true
			}
		}
	}
	var raw segment
	var root *body
	if wantContent || needHeader || needTree {
		content, err := s.store.Open(ctx, s.selected.Box.ID, m.UID)
		if err != nil {
			return err
		}
		defer content.Close()
		raw = segment{src: content, size: m.Size}
		if needTree {
			idx := indexer{ctx: ctx}
			root, err = idx.parse(raw, 0)
			if err != nil {
				return err
			}
		} else if needHeader {
			h, fields, e := readHeader(raw)
			if e != nil {
				return e
			}
			root = &body{header: h, fields: fields, payload: raw.sub(int64(len(h)), raw.size)}
		}
	}
	if mark && !s.examine && m.Flags&Seen == 0 {
		updated, e := s.store.StoreFlags(ctx, s.selected.Box.ID, []uint32{m.UID}, Update{Mode: Add, Flags: Seen})
		if e != nil {
			return e
		}
		if len(updated) != 1 || updated[0].UID != m.UID {
			return ErrMissing
		}
		m.Flags, m.Keywords = updated[0].Flags, updated[0].Keywords
		if !flags {
			fields = append(fields, attribute{label: "FLAGS"})
		}
	}
	if _, err := fmt.Fprintf(s.w, "* %d FETCH (", seq); err != nil {
		return ErrClosed
	}
	for i, a := range fields {
		if i != 0 {
			_ = s.w.WriteByte(' ')
		}
		if s.write(a.label+" ") != nil {
			return ErrClosed
		}
		if a.literal {
			span := raw
			if len(a.section.indexes) > 0 || a.section.kind != "" {
				var ok bool
				span, ok = a.section.resolve(root)
				if !ok {
					if s.write("NIL") != nil {
						return ErrClosed
					}
					continue
				}
			}
			if a.partial {
				span = span.sub(int64(a.offset), int64(a.offset)+int64(a.count))
			}
			if s.line("{%d}", span.size) != nil {
				return ErrClosed
			}
			if _, err := io.CopyN(s.w, span.reader(), span.size); err != nil {
				return ErrClosed
			}
			continue
		}
		var value string
		switch a.label {
		case "FLAGS":
			value = formatFlags(m.Flags, m.Keywords)
		case "UID":
			value = num(m.UID)
		case "INTERNALDATE":
			value = quoted(m.Date.Format("02-Jan-2006 15:04:05 -0700"))
		case "ENVELOPE":
			value = envelope(root.fields, s.utf8)
		case "BODYSTRUCTURE", "BODY":
			value = root.structure(a.label == "BODYSTRUCTURE", s.utf8)
		case "RFC822.SIZE":
			value = fmt.Sprint(m.Size)
		default:
			return ErrClosed
		}
		if s.write(value) != nil {
			return ErrClosed
		}
	}
	return s.write(")\r\n")
}
