package imap

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
)

type attribute struct {
	label            string
	literal, peek    bool
	partial          bool
	offset, count    int64
	binary, sizeOnly bool
	section          section
}

func parseAttribute(v string) (attribute, error) {
	a := attribute{label: v, peek: true}
	switch v {
	case "FLAGS", "UID", "MODSEQ", "INTERNALDATE", "ENVELOPE", "BODYSTRUCTURE", "BODY", "RFC822.SIZE":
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
	a.binary = prefix == "BINARY" || prefix == "BINARY.PEEK" || prefix == "BINARY.SIZE"
	a.sizeOnly = prefix == "BINARY.SIZE"
	if !ok || !a.binary && prefix != "BODY" && prefix != "BODY.PEEK" {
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
	if a.binary && a.section.kind != "" || a.sizeOnly && part != "" {
		return a, ErrSyntax
	}
	a.peek, a.literal = strings.HasSuffix(prefix, ".PEEK") || a.sizeOnly, true
	a.label = strings.TrimSuffix(prefix, ".PEEK") + "[" + section + "]"
	if part != "" {
		if !strings.HasPrefix(part, "<") || !strings.HasSuffix(part, ">") {
			return a, ErrSyntax
		}
		pos, count, ok := strings.Cut(part[1:len(part)-1], ".")
		if !ok {
			return a, ErrSyntax
		}
		a.offset, err = number64(pos, true)
		if err != nil {
			return a, err
		}
		a.count, err = number64(count, false)
		if err != nil {
			return a, err
		}
		a.partial = true
		a.label += "<" + strconv.FormatInt(a.offset, 10) + ">"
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

type fetchFilter struct {
	partial  partialRange
	since    int64
	vanished bool
}

func (s *session) filter(args []token, uid bool) (fetchFilter, error) {
	var out fetchFilter
	for len(args) > 0 {
		name := args[0].upper()
		args = args[1:]
		switch name {
		case "PARTIAL":
			if len(args) == 0 || !uid || out.partial.raw != "" {
				return out, ErrSyntax
			}
			part, err := parsePartial(args[0])
			if err != nil {
				return out, err
			}
			out.partial = part
			args = args[1:]
		case "CHANGEDSINCE":
			if len(args) == 0 || out.since != 0 {
				return out, ErrSyntax
			}
			n, err := modSeq(args[0], false)
			if err != nil {
				return out, err
			}
			out.since = n
			args = args[1:]
		case "VANISHED":
			if !s.qresync || !uid || out.vanished {
				return out, ErrSyntax
			}
			out.vanished = true
		default:
			return out, ErrSyntax
		}
	}
	if out.vanished && out.since == 0 {
		return out, ErrSyntax
	}
	return out, nil
}

func include(fields []attribute, name string) []attribute {
	for _, a := range fields {
		if a.label == name {
			return fields
		}
	}
	return append(fields, attribute{label: name, peek: true})
}

func (s *session) fetch(ctx context.Context, uids []uint32, args []token, uid bool, set string) error {
	args, modifiers, e := fetchOptions(args)
	if e != nil {
		return e
	}
	opt, e := s.filter(modifiers, uid)
	if e != nil {
		return e
	}
	// RFC 9394: choose the requested page before filtering changes.
	if opt.partial.raw != "" {
		uids = opt.partial.selectIDs(uids)
	}
	fields, e := attributes(args, uid)
	if e != nil {
		return e
	}
	if s.rev2 {
		for _, a := range fields {
			if a.label == "RFC822" || a.label == "RFC822.HEADER" || a.label == "RFC822.TEXT" {
				return ErrSyntax
			}
		}
	}
	if opt.since > 0 {
		fields = include(fields, "MODSEQ")
	}
	for _, a := range fields {
		if a.label == "MODSEQ" {
			if e = s.enableCondStore(); e != nil {
				return e
			}
			break
		}
	}
	if opt.vanished && set != "$" {
		known, err := numbers(set, s.selected.Box.UIDNext-1, false)
		if err != nil {
			return err
		}
		if err = s.earlier(ctx, resync{known: known, after: opt.since}); err != nil {
			return err
		}
	}
	if e = s.flushFlags(); e != nil {
		return e
	}
	if opt.since > 0 {
		filtered := uids[:0]
		for _, id := range uids {
			_, m := s.selected.position(id)
			if m != nil && m.ModSeq > opt.since {
				filtered = append(filtered, id)
			}
		}
		uids = filtered
	}
	batch := s.headers(uids)
	for i, id := range uids {
		if err := ctx.Err(); err != nil {
			return err
		}
		seq, m := s.selected.position(id)
		if m == nil {
			continue
		}
		if err := s.fetchOne(ctx, seq, m, fields, batch, i); err != nil && !errors.Is(err, ErrMissing) {
			return err
		}
	}
	return nil
}

func (s *session) fetchOne(ctx context.Context, seq int, m *Entry, fields []attribute, batch *headerBatch, i int) error {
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
			if !strings.HasPrefix(a.section.kind, "HEADER") {
				wantContent = true
			}
			if !a.peek && !a.binary && len(a.section.indexes) == 0 {
				mark = true
			}
			if len(a.section.indexes) > 0 || a.binary {
				needTree = true
			}
			if a.section.kind != "" {
				needHeader = true
			}
		}
	}
	var raw segment
	var root *body
	if needHeader && !wantContent && !needTree {
		var err error
		root, err = batch.lookup(ctx, i, m)
		if err != nil {
			return err
		}
	}
	if wantContent || needTree || needHeader && root == nil {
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
	// Decode before any implicit Seen update or untagged FETCH prefix.
	// An error must leave both the mailbox and the wire framing intact.
	var decoded binaryBatch
	defer decoded.close()
	if needTree {
		for _, a := range fields {
			if a.binary {
				if err := decoded.add(ctx, s.cfg.TempDir, root, a); err != nil {
					return err
				}
				if _, ok := decoded.get(root, a); ok && !a.peek {
					mark = true
				}
			} else if a.literal && !a.peek && len(a.section.indexes) > 0 {
				if _, ok := a.section.resolve(root); ok {
					mark = true
				}
			}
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
		if e = s.applyFlags(m, updated[0]); e != nil {
			return e
		}
		if s.condstore {
			fields = include(include(fields, "UID"), "MODSEQ")
		}
		if !flags {
			fields = append(fields, attribute{label: "FLAGS"})
		}
	}
	// Metadata rows dominate a mailbox synchronization. Format them in
	// one reused buffer instead of allocating per attribute.
	out := append(s.scratch[:0], "* "...)
	out = strconv.AppendInt(out, int64(seq), 10)
	out = append(out, " FETCH ("...)
	for i, a := range fields {
		if i != 0 {
			out = append(out, ' ')
		}
		out = append(out, a.label...)
		out = append(out, ' ')
		if !a.literal {
			switch a.label {
			case "FLAGS":
				out = appendFlags(out, m.Flags, m.Keywords)
				continue
			case "UID":
				out = strconv.AppendUint(out, uint64(m.UID), 10)
				continue
			case "MODSEQ":
				out = append(out, '(')
				out = strconv.AppendInt(out, m.ModSeq, 10)
				out = append(out, ')')
				continue
			case "INTERNALDATE":
				out = append(out, '"')
				out = m.Date.AppendFormat(out, "02-Jan-2006 15:04:05 -0700")
				out = append(out, '"')
				continue
			case "RFC822.SIZE":
				out = strconv.AppendInt(out, m.Size, 10)
				continue
			}
		}
		_, err := s.w.Write(out)
		out = out[:0]
		if err != nil {
			return ErrClosed
		}
		if a.literal {
			span := raw
			prefix := ""
			if a.binary {
				part, ok := decoded.get(root, a)
				if !ok {
					if s.write("NIL") != nil {
						return ErrClosed
					}
					continue
				}
				if a.sizeOnly {
					if s.write(strconv.FormatInt(part.span.size, 10)) != nil {
						return ErrClosed
					}
					continue
				}
				span = part.span
				if part.nul {
					prefix = "~"
				}
			} else if len(a.section.indexes) > 0 || a.section.kind != "" {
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
				begin := min(a.offset, span.size)
				span = span.sub(begin, begin+min(a.count, span.size-begin))
			}
			if s.line("%s{%d}", prefix, span.size) != nil {
				return ErrClosed
			}
			if _, err := io.CopyN(s.w, span.reader(), span.size); err != nil {
				return ErrClosed
			}
			continue
		}
		var value string
		switch a.label {
		case "ENVELOPE":
			value = envelope(root.fields, s.utf8)
		case "BODYSTRUCTURE", "BODY":
			value = root.structure(a.label == "BODYSTRUCTURE", s.utf8)
		default:
			return ErrClosed
		}
		if s.write(value) != nil {
			return ErrClosed
		}
	}
	out = append(out, ")\r\n"...)
	_, err := s.w.Write(out)
	s.scratch = out[:0]
	return err
}
