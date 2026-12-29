package imap

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"mime/quotedprintable"
	"net/mail"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Search evaluates cheap metadata keys without opening a message. MIME
// contents are decoded only for a predicate that actually needs them.
type searchRecord struct {
	ctx      context.Context
	session  *session
	entry    Entry
	sequence uint32
	file     Content
	root     *body
	cached   *body
	batch    *headerBatch
	err      error
}

func (r *searchRecord) open() {
	if r.file == nil && r.err == nil {
		r.file, r.err = r.session.store.Open(r.ctx, r.session.selected.Box.ID, r.entry.UID)
	}
}

func (r *searchRecord) header() *body {
	if r.err != nil {
		return nil
	}
	if r.root != nil {
		return r.root
	}
	if r.cached != nil {
		return r.cached
	}
	r.cached, r.err = r.batch.lookup(r.ctx, int(r.sequence)-1, &r.entry)
	if r.cached != nil || r.err != nil {
		return r.cached
	}
	r.open()
	if r.err != nil {
		return nil
	}
	raw, fields, err := readHeader(segment{src: r.file, size: r.entry.Size})
	if err != nil {
		r.err = err
		return nil
	}
	r.cached = &body{header: raw, fields: fields}
	return r.cached
}

func (r *searchRecord) index() *body {
	if r.err != nil || r.root != nil {
		return r.root
	}
	r.open()
	if r.err != nil {
		return nil
	}
	idx := indexer{ctx: r.ctx}
	r.root, r.err = idx.parse(segment{src: r.file, size: r.entry.Size}, 0)
	return r.root
}

type predicate func(*searchRecord) bool

type query struct {
	rest      []token
	view      *View
	rev2      bool
	modSearch bool
	count     int
}

func (q *query) pop() (token, error) {
	if len(q.rest) == 0 {
		return token{}, ErrSyntax
	}
	t := q.rest[0]
	q.rest = q.rest[1:]
	return t, nil
}

func (q *query) term() (string, error) {
	t, e := q.pop()
	if e != nil {
		return "", e
	}
	v, e := t.text()
	if e != nil || !utf8.ValidString(v) {
		return "", ErrSyntax
	}
	return v, nil
}

func (q *query) and(depth int) (predicate, error) {
	var terms []predicate
	for len(q.rest) > 0 && q.rest[0].kind != right {
		p, e := q.key(depth + 1)
		if e != nil {
			return nil, e
		}
		terms = append(terms, p)
	}
	if len(terms) == 0 {
		return nil, ErrSyntax
	}
	return func(r *searchRecord) bool {
		for _, term := range terms {
			if !term(r) {
				return false
			}
		}
		return true
	}, nil
}

func (q *query) key(depth int) (predicate, error) {
	q.count++
	if depth > 32 || q.count > 256 {
		return nil, ErrLimit
	}
	arg, err := q.pop()
	if err != nil {
		return nil, err
	}
	if arg.kind == left {
		test, err := q.and(depth + 1)
		if err != nil {
			return nil, err
		}
		end, err := q.pop()
		if err != nil || end.kind != right {
			return nil, ErrSyntax
		}
		return test, nil
	}
	key := arg.upper()
	if q.rev2 && (key == "OLD" || key == "NEW" || key == "RECENT") {
		return nil, ErrSyntax
	}
	switch key {
	case "MODSEQ":
		return q.modCriterion()
	case "ALL", "OLD":
		return func(*searchRecord) bool { return true }, nil
	case "RECENT", "NEW":
		return func(*searchRecord) bool { return false }, nil
	case "NOT":
		p, e := q.key(depth + 1)
		if e != nil {
			return nil, e
		}
		return func(r *searchRecord) bool { return !p(r) }, nil
	case "OR":
		a, e := q.key(depth + 1)
		if e != nil {
			return nil, e
		}
		b, e := q.key(depth + 1)
		if e != nil {
			return nil, e
		}
		return func(r *searchRecord) bool { return a(r) || b(r) }, nil
	case "KEYWORD", "UNKEYWORD":
		value, e := q.term()
		if e != nil || !validKeyword(value) {
			return nil, ErrSyntax
		}
		return func(r *searchRecord) bool {
			present := false
			for _, k := range r.entry.Keywords {
				present = present || strings.EqualFold(value, k)
			}
			return present == (key == "KEYWORD")
		}, nil
	case "LARGER", "SMALLER":
		size, e := q.term()
		n, err := number64(size, true)
		if e != nil || err != nil {
			return nil, ErrSyntax
		}
		return func(r *searchRecord) bool {
			if key == "LARGER" {
				return r.entry.Size > n
			}
			return r.entry.Size < n
		}, nil
	case "SENTBEFORE", "SENTON", "SENTSINCE", "BEFORE", "ON", "SINCE":
		date, e := q.term()
		parsed, err := time.Parse("_2-Jan-2006", date)
		if e != nil || err != nil {
			return nil, ErrSyntax
		}
		day := calendar(parsed)
		return func(r *searchRecord) bool {
			date := r.entry.Date
			if strings.HasPrefix(key, "SENT") {
				m := r.header()
				if m == nil {
					return false
				}
				var e error
				date, e = mail.ParseDate(m.fields.Get("Date"))
				if e != nil {
					return false
				}
			}
			when := calendar(date)
			switch strings.TrimPrefix(key, "SENT") {
			case "ON":
				return when == day
			case "SINCE":
				return when >= day
			default:
				return when < day
			}
		}, nil
	case "HEADER", "BCC", "CC", "TO", "FROM", "SUBJECT", "BODY", "TEXT":
		field := key
		if key == "HEADER" {
			field, err = q.term()
			if err != nil || !validKeyword(field) || strings.Contains(field, ":") {
				return nil, ErrSyntax
			}
		}
		value, e := q.term()
		if e != nil {
			return nil, e
		}
		needle := newNeedle(value)
		return func(r *searchRecord) bool {
			if key == "TEXT" || key == "BODY" {
				m := r.index()
				return m != nil && needle.containsText(m, key == "TEXT")
			}
			if m := r.header(); m != nil {
				for _, v := range m.fields.Values(field) {
					if needle.header("", v) {
						return true
					}
				}
			}
			return false
		}, nil
	case "$":
		return matchesSaved, nil
	case "UID":
		if len(q.rest) > 0 && q.rest[0].upper() == "$" {
			q.rest = q.rest[1:]
			return matchesSaved, nil
		}
		value, e := q.term()
		if e != nil {
			return nil, e
		}
		span, err := numbers(value, q.view.lastUID(), false)
		if err != nil {
			return nil, err
		}
		return func(r *searchRecord) bool { return span.includes(r.entry.UID) }, nil
	default:
		flag, neg := strings.CutPrefix(key, "UN")
		for i, name := range permanent {
			if strings.EqualFold(name[1:], flag) {
				return func(r *searchRecord) bool { return (r.entry.Flags&(1<<i) != 0) != neg }, nil
			}
		}
		span, err := numbers(key, uint32(len(q.view.Entries)), true)
		if err != nil {
			return nil, err
		}
		return func(r *searchRecord) bool { return span.includes(r.sequence) }, nil
	}
}

// calendar orders dates by their own calendar day, ignoring time and zone.
func calendar(t time.Time) int {
	y, m, d := t.Date()
	return y*10000 + int(m)*100 + d
}

func containsText(part *body, needle string, header bool) bool {
	return newNeedle(needle).containsText(part, header)
}

func (needle textNeedle) containsText(part *body, header bool) bool {
	if header {
		for k, values := range part.fields {
			for _, value := range values {
				if needle.header(k+": ", value) {
					return true
				}
			}
		}
	}
	for _, child := range part.parts {
		if needle.containsText(child, true) {
			return true
		}
	}
	if part.embedded != nil {
		return needle.containsText(part.embedded, true)
	}
	if part.major != "TEXT" {
		return false
	}
	open := func() io.Reader {
		var reader io.Reader = part.payload.reader()
		switch part.cte {
		case "BASE64":
			reader = base64.NewDecoder(base64.StdEncoding, reader)
		case "QUOTED-PRINTABLE":
			reader = quotedprintable.NewReader(reader)
		}
		return reader
	}
	return needle.stream(open, part.params["charset"])
}

func matchesSaved(r *searchRecord) bool {
	_, ok := slices.BinarySearch(r.session.saved, r.entry.UID)
	return ok
}

type searchOptions struct {
	extended, all, count, minimum, maximum, save bool
	part                                         partialRange
}

func returnOptions(args []token) (searchOptions, []token, error) {
	var opt searchOptions
	if len(args) == 0 || args[0].upper() != "RETURN" {
		return opt, args, nil
	}
	list, rest, e := group(args[1:])
	if e != nil {
		return opt, nil, e
	}
	opt.extended = true
	opt.all = len(list) == 0
	for len(list) > 0 {
		v := list[0]
		list = list[1:]
		switch v.upper() {
		case "ALL":
			if opt.all || opt.part.raw != "" {
				return opt, nil, ErrSyntax
			}
			opt.all = true
		case "PARTIAL":
			if len(list) == 0 || opt.all || opt.part.raw != "" {
				return opt, nil, ErrSyntax
			}
			p, err := parsePartial(list[0])
			if err != nil {
				return opt, nil, err
			}
			list = list[1:]
			opt.part = p
		case "COUNT":
			opt.count = true
		case "MIN":
			opt.minimum = true
		case "MAX":
			opt.maximum = true
		case "SAVE":
			opt.save = true
		default:
			return opt, nil, ErrSyntax
		}
	}
	return opt, rest, nil
}

func (opt searchOptions) saved(ids []uint32) []uint32 {
	if len(ids) == 0 || opt.all || opt.count {
		return ids
	}
	if opt.part.raw != "" {
		start, end := opt.part.bounds(len(ids))
		selected := make([]uint32, 0, end-start+2)
		if opt.minimum && (start > 0 || start == end) {
			selected = append(selected, ids[0])
		}
		selected = append(selected, ids[start:end]...)
		if opt.maximum && (end < len(ids) || start == end) && (len(selected) == 0 || selected[len(selected)-1] != ids[len(ids)-1]) {
			selected = append(selected, ids[len(ids)-1])
		}
		return selected
	}
	if !opt.minimum && !opt.maximum {
		return ids
	}
	if opt.maximum && opt.minimum && len(ids) > 1 {
		return []uint32{ids[0], ids[len(ids)-1]}
	}
	if opt.minimum {
		return []uint32{ids[0]}
	}
	return []uint32{ids[len(ids)-1]}
}

func (s *session) result(opt searchOptions, uid bool, ids []uint32) error {
	mod := s.maxModSeq(opt, ids, uid)
	if !opt.extended {
		var found strings.Builder
		for _, n := range ids {
			found.WriteByte(' ')
			found.WriteString(num(n))
		}
		return s.line("* SEARCH%s%s", found.String(), modSuffix(mod))
	}
	if !opt.all && !opt.count && !opt.minimum && !opt.maximum && opt.part.raw == "" {
		return nil
	}
	parts := []string{"* ESEARCH (TAG " + quoted(s.tag) + ")"}
	if uid {
		parts = append(parts, "UID")
	}
	if len(ids) != 0 {
		if opt.minimum {
			parts = append(parts, "MIN", num(ids[0]))
		}
		if opt.maximum {
			parts = append(parts, "MAX", num(ids[len(ids)-1]))
		}
		if opt.all {
			parts = append(parts, "ALL", compact(ids))
		}
	}
	if opt.part.raw != "" {
		parts = append(parts, "PARTIAL", opt.part.response(ids))
	}
	if opt.count {
		parts = append(parts, "COUNT", strconv.Itoa(len(ids)))
	}
	if mod != 0 {
		parts = append(parts, "MODSEQ", strconv.FormatInt(mod, 10))
	}
	return s.line("%s", strings.Join(parts, " "))
}

func (s *session) search(ctx context.Context, args []token, uid bool) (failure error) {
	opt, args, err := returnOptions(args)
	if err != nil {
		return err
	}
	if s.rev2 && !opt.extended {
		opt.extended, opt.all = true, true
	}
	// BAD preserves the prior result. NO for a SAVE request clears it.
	if opt.save {
		defer func() {
			if failure != nil && !errors.Is(failure, ErrSyntax) {
				s.saved = nil
			}
		}()
	}

	unicodeTerms := s.utf8
	if len(args) >= 2 && args[0].upper() == "CHARSET" {
		if s.utf8 && !s.rev2 {
			return ErrSyntax
		}
		if !strings.EqualFold(args[1].value, "UTF-8") && !strings.EqualFold(args[1].value, "US-ASCII") {
			return errCharset
		}
		unicodeTerms = strings.EqualFold(args[1].value, "UTF-8")
		args = args[2:]
	}
	var found, saved []uint32
	early := opt.part.raw != "" && !opt.part.last && !opt.count && !opt.maximum
	err = s.visit(ctx, args, unicodeTerms, func(r *searchRecord) error {
		found = append(found, r.number(uid))
		if opt.save {
			saved = append(saved, r.entry.UID)
		}
		if early && uint32(len(found)) >= opt.part.high {
			return errWindowComplete
		}
		return nil
	})
	if err != nil && !errors.Is(err, errWindowComplete) {
		return err
	}
	if opt.save {
		s.saved = opt.saved(saved)
	}
	return s.result(opt, uid, found)
}

func (r *searchRecord) number(uid bool) uint32 {
	if uid {
		return r.entry.UID
	}
	return r.sequence
}

// visit runs the shared SEARCH grammar on the selected snapshot. The
// callback may use a header or an already parsed body while the immutable
// file is open. The selection never advances during a non-UID traversal.
func (s *session) visit(ctx context.Context, args []token, unicodeTerms bool, fn func(*searchRecord) error) error {
	if !unicodeTerms && slices.ContainsFunc(args, func(t token) bool { return (t.kind == quote || t.kind == literal) && !ascii(t.value) }) {
		return ErrSyntax
	}
	q := query{rest: args, view: s.selected, rev2: s.rev2}
	test, err := q.and(0)
	if err != nil || len(q.rest) > 0 {
		return ErrSyntax
	}
	s.modSearch = q.modSearch
	if q.modSearch {
		if err = s.enableCondStore(); err != nil {
			return err
		}
	}
	batch := s.headers(nil)
	// The current record is borrowed only during this iteration.
	r := new(searchRecord)
	for i, m := range s.selected.Entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		*r = searchRecord{ctx: ctx, session: s, entry: m, batch: batch, sequence: uint32(i + 1)}
		var visitErr error
		if test(r) && r.err == nil {
			visitErr = fn(r)
		}
		if r.file != nil {
			r.file.Close()
		}
		if errors.Is(r.err, ErrMissing) {
			continue
		}
		if r.err != nil {
			return r.err
		}
		if visitErr != nil {
			return visitErr
		}
	}
	return nil
}
