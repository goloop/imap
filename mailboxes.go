package imap

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

func (s *session) name(t token) (string, error) {
	v, err := t.text()
	if err != nil || len(v) > 3072 {
		return "", ErrSyntax
	}
	if !s.utf8 {
		v, err = DecodeMailbox(v)
		if err != nil {
			return "", err
		}
	}
	if !validMailboxText(v) || len(v) > 1024 {
		return "", ErrSyntax
	}
	return inbox(v), nil
}

func (s *session) path(name string) string {
	if !s.utf8 {
		name = EncodeMailbox(name)
	}
	return quoted(name)
}

func (s *session) find(ctx context.Context, t token) (Mailbox, error) {
	b, _, e := s.lookup(ctx, t)
	return b, e
}

func (s *session) lookup(ctx context.Context, t token) (Mailbox, bool, error) {
	name, err := s.name(t)
	if err != nil || !validName(name) {
		return Mailbox{}, false, ErrSyntax
	}
	boxes, err := s.store.Mailboxes(ctx)
	if err != nil {
		return Mailbox{}, false, err
	}
	var found Mailbox
	children := false
	for _, b := range boxes {
		if inbox(b.Name) == name && b.ID != "" {
			found = b
		}
		if strings.HasPrefix(b.Name, name+"/") {
			children = true
		}
	}
	if found.ID == "" {
		return found, false, ErrMissing
	}
	return found, children, nil
}

func (s *session) change(ctx context.Context, action Action, args []token) error {
	if action == Rename && len(args) != 2 || action != Rename && len(args) != 1 {
		return ErrSyntax
	}
	name, err := s.name(args[0])
	if err != nil || !validName(name) {
		return ErrSyntax
	}
	v := Change{Action: action, Name: strings.TrimSuffix(name, "/")}
	if action == Rename {
		v.NewName, err = s.name(args[1])
		if err != nil || !validName(v.NewName) {
			return ErrSyntax
		}
		v.NewName = strings.TrimSuffix(v.NewName, "/")
	}
	if action == Delete && s.selected != nil && s.selected.Box.Name == name {
		return ErrDenied
	}
	return s.store.Change(ctx, v)
}

func (s *session) status(box Mailbox, args []token) error {
	v, err := s.statusValues(box, args)
	if err != nil {
		return err
	}
	return s.line("* STATUS %s (%s)", s.path(box.Name), v)
}

func (s *session) statusValues(box Mailbox, args []token) (string, error) {
	fields, rest, err := group(args)
	if err != nil || len(rest) != 0 || len(fields) == 0 || len(fields) > 32 {
		return "", ErrSyntax
	}
	values := []string{}
	for _, t := range fields {
		var n int64
		switch t.upper() {
		case "MESSAGES":
			n = int64(box.Messages)
		case "RECENT":
			if s.rev2 {
				return "", ErrSyntax
			}
			n = 0
		case "UIDNEXT":
			n = int64(box.UIDNext)
		case "HIGHESTMODSEQ":
			if err := s.enableCondStore(); err != nil {
				return "", err
			}
			n = box.HighestModSeq
		case "UIDVALIDITY":
			n = int64(box.UIDValidity)
		case "UNSEEN":
			n = int64(box.Unseen)
		case "DELETED":
			n = int64(box.Deleted)
		case "SIZE":
			n = box.Size
		case "APPENDLIMIT":
			n = s.cfg.MaxAppend
		default:
			return "", ErrSyntax
		}
		values = append(values, t.upper(), strconv.FormatInt(n, 10))
	}
	return strings.Join(values, " "), nil
}

func listAttrs(box Mailbox, children, subscription bool) []string {
	var attrs []string
	if children {
		attrs = append(attrs, `\HasChildren`)
	} else {
		attrs = append(attrs, `\HasNoChildren`)
	}
	if subscription && box.Subscribed {
		attrs = append(attrs, `\Subscribed`)
	}
	switch box.Use {
	case "Archive", "Drafts", "Junk", "Sent", "Trash", "All", "Flagged":
		attrs = append(attrs, `\`+box.Use)
	}
	return attrs
}

func (s *session) list(ctx context.Context, args []token, lsub bool) error {
	response := "LIST"
	if lsub {
		response = "LSUB"
	}
	subscribed, onlySpecial, subscription, recursive := lsub, false, false, false
	if len(args) != 0 && args[0].kind == left && !lsub {
		options, rest, err := group(args)
		if err != nil {
			return err
		}
		for _, opt := range options {
			switch opt.upper() {
			case "SUBSCRIBED":
				subscribed, subscription = true, true
			case "SPECIAL-USE":
				onlySpecial = true
			case "RECURSIVEMATCH":
				recursive = true
			case "REMOTE":
			default:
				return ErrSyntax
			}
		}
		if recursive && !subscribed && !onlySpecial {
			return ErrSyntax
		}
		args = rest
	}
	if len(args) < 2 {
		return ErrSyntax
	}
	reference, err := s.name(args[0])
	if err != nil {
		return err
	}
	args = args[1:]
	list := args[:1]
	if args[0].kind == left && !lsub {
		list, args, err = group(args)
		if err != nil || len(list) == 0 || len(list) > 20 {
			return ErrSyntax
		}
	} else {
		args = args[1:]
	}
	var patterns []string
	for _, tok := range list {
		pattern, e := s.name(tok)
		if e != nil {
			return e
		}
		if len(pattern) > 512 || strings.Count(pattern, "*")+strings.Count(pattern, "%") > 64 {
			return ErrLimit
		}
		if pattern == "" && len(list) == 1 && len(args) == 0 {
			return s.line(`* %s (\Noselect) "/" ""`, response)
		}
		if reference != "" && !strings.HasPrefix(pattern, "/") {
			if n := strings.LastIndexByte(reference, '/'); n >= 0 {
				pattern = reference[:n+1] + pattern
			}
		}
		patterns = append(patterns, strings.TrimPrefix(pattern, "/"))
	}
	var status []token
	if len(args) > 0 {
		if lsub || args[0].upper() != "RETURN" {
			return ErrSyntax
		}
		options, rest, e := group(args[1:])
		if e != nil || len(rest) > 0 {
			return ErrSyntax
		}
		for len(options) > 0 {
			opt := options[0].upper()
			options = options[1:]
			switch opt {
			case "SPECIAL-USE", "CHILDREN":
			case "SUBSCRIBED":
				subscription = true
			case "STATUS":
				if status != nil {
					return ErrSyntax
				}
				_, tail, err := group(options)
				if err != nil {
					return err
				}
				status = options[:len(options)-len(tail)]
				if _, err := s.statusValues(Mailbox{}, status); err != nil {
					return err
				}
				options = tail
			default:
				return ErrSyntax
			}
		}
	}
	boxes, e := s.store.Mailboxes(ctx)
	if e != nil {
		return e
	}
	tree := make(map[string]Mailbox)
	children := make(map[string]bool)
	for _, b := range boxes {
		if !ValidMailboxName(b.Name) {
			return ErrMessage
		}
		tree[b.Name] = b
		for name := b.Name; ; {
			i := strings.LastIndexByte(name, '/')
			if i < 0 {
				break
			}
			name = name[:i]
			children[name] = true
			if _, ok := tree[name]; !ok {
				tree[name] = Mailbox{Name: name}
			}
		}
	}
	// Index matching descendants once. A parent needs CHILDINFO only if
	// there is a descendant the pattern would not otherwise return.
	matches := func(name string) bool {
		return slices.ContainsFunc(patterns, func(p string) bool { return matchPath(p, name) })
	}
	selected := func(box Mailbox) bool { return (!subscribed || box.Subscribed) && (!onlySpecial || box.Use != "") }
	childInfo := make(map[string]bool)
	if recursive || lsub {
		for name, b := range tree {
			if err = ctx.Err(); err != nil {
				return err
			}
			if b.ID == "" || !selected(b) || matches(name) {
				continue
			}
			for {
				i := strings.LastIndexByte(name, '/')
				if i < 0 {
					break
				}
				name = name[:i]
				childInfo[name] = true
			}
		}
	}
	childLabels := []string{}
	if subscribed {
		childLabels = append(childLabels, `"SUBSCRIBED"`)
	}
	if onlySpecial {
		childLabels = append(childLabels, `"SPECIAL-USE"`)
	}
	names := make([]string, 0, len(tree))
	for name := range tree {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if err = ctx.Err(); err != nil {
			return err
		}
		if !matches(name) {
			continue
		}
		box := tree[name]
		direct := selected(box)
		if !direct && !childInfo[name] {
			continue
		}
		extra := ""
		if recursive && childInfo[name] {
			extra = " (CHILDINFO (" + strings.Join(childLabels, " ") + "))"
		}
		attrs := []string{}
		if box.ID == "" && recursive {
			attrs = append(attrs, `\NonExistent`)
		} else if box.ID == "" || (lsub && !direct) {
			attrs = append(attrs, `\Noselect`)
		}
		attrs = append(attrs, listAttrs(box, children[name], subscription)...)
		if e = s.line(`* %s (%s) "/" %s%s`, response, strings.Join(attrs, " "), s.path(name), extra); e != nil {
			return e
		}
		if status != nil && box.ID != "" {
			if e = s.status(box, status); e != nil {
				return e
			}
		}
	}
	return nil
}

func (s *session) destination(ctx context.Context, arg token) (Mailbox, error) {
	b, err := s.find(ctx, arg)
	if errors.Is(err, ErrMissing) {
		return b, errCreate
	}
	if err == nil && b.ReadOnly {
		return b, ErrDenied
	}
	return b, err
}

func (s *session) appendTo(ctx context.Context, args []token) error {
	if len(args) < 2 {
		return ErrSyntax
	}
	box, err := s.destination(ctx, args[0])
	if err != nil {
		return err
	}
	args = args[1:]
	delivery := Delivery{Date: time.Now()}
	if args[0].kind == left {
		list, rest, e := group(args)
		if e != nil {
			return e
		}
		delivery.Flags, delivery.Keywords, e = parseFlags(list)
		if e != nil {
			return e
		}
		args = rest
	}
	if len(args) > 0 && args[0].kind == quote {
		delivery.Date, err = time.Parse("_2-Jan-2006 15:04:05 -0700", args[0].value)
		if err != nil {
			return ErrSyntax
		}
		args = args[1:]
	}
	if s.utf8 && len(args) == 5 && args[0].upper() == "UTF8" && args[1].kind == left && args[2].upper() == "~" && args[4].kind == right {
		args = args[3:4]
	}
	if len(args) != 1 || args[0].file == nil {
		return ErrSyntax
	}
	if args[0].size <= 0 {
		return ErrMessage
	}
	if e := validateAppend(ctx, args[0].file, args[0].size, s.utf8); e != nil {
		return e
	}
	delivery.Size, delivery.Body = args[0].size, args[0].file
	id, e := s.store.Append(ctx, box.ID, delivery)
	if e != nil {
		return e
	}
	if id == 0 {
		return ErrConflict
	}
	s.code = fmt.Sprintf("[APPENDUID %d %d] ", box.UIDValidity, id)
	return s.sync(ctx)
}

func (s *session) copy(ctx context.Context, uids []uint32, args []token, move bool) error {
	if len(args) != 1 {
		return ErrSyntax
	}
	if move && s.examine {
		return ErrDenied
	}
	dest, err := s.destination(ctx, args[0])
	if err != nil || len(uids) == 0 {
		return err
	}
	mapping, err := s.store.Copy(ctx, s.selected.Box.ID, dest.ID, uids, move)
	if err != nil {
		return err
	}
	if len(mapping) > 0 {
		from, to := make([]uint32, len(mapping)), make([]uint32, len(mapping))
		for i, m := range mapping {
			from[i], to[i] = m.Source, m.Destination
		}
		code := fmt.Sprintf("[COPYUID %d %s %s]", dest.UIDValidity, compact(from), compact(to))
		if move {
			if err = s.line("* OK %s Moved", code); err != nil {
				return err
			}
		} else {
			s.code = code + " "
		}
	}
	return s.sync(ctx)
}
