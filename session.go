package imap

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

func (s *session) dispatch(ctx context.Context, command string, args []token) error {
	// Some IMAP4rev1 clients quote search strings after explicitly
	// declaring CHARSET UTF-8. Validate that exception inside search.
	name := command
	if name == "UID" && len(args) > 0 {
		name = args[0].upper()
	}
	searchCommand := name == "SEARCH" || name == "SORT" || name == "THREAD"
	for _, t := range args {
		if t.kind == quote && (!utf8.ValidString(t.value) || !s.utf8 && !searchCommand && !ascii(t.value)) {
			return ErrSyntax
		}
	}
	if s.rev2 && (command == "CHECK" || command == "LSUB") {
		return ErrSyntax
	}
	switch command {
	case "STARTTLS":
		return ErrSyntax // This listener is already inside TLS.
	case "CAPABILITY":
		if len(args) != 0 {
			return ErrSyntax
		}
		return s.line("* CAPABILITY %s", s.capabilities())
	case "ID":
		if len(args) != 1 || args[0].upper() != "NIL" {
			pairs, rest, err := group(args)
			if err != nil || len(rest) != 0 || len(pairs)%2 != 0 || len(pairs) > 60 {
				return ErrSyntax
			}
		}
		return s.line("* ID NIL")
	case "LOGIN", "AUTHENTICATE":
		if s.store != nil {
			return ErrSyntax
		}
		return s.login(ctx, command, args)
	case "NOOP":
		if len(args) != 0 {
			return ErrSyntax
		}
		if s.store == nil {
			return nil
		}
	}
	if s.store == nil {
		return ErrDenied
	}
	if err := s.store.Check(ctx); err != nil {
		return err
	}
	switch command {
	case "NOOP":
		return s.sync(ctx)
	case "ENABLE":
		if len(args) == 0 || s.selected != nil {
			return ErrSyntax
		}
		var enabled []string
		for _, v := range args {
			if v.kind != atom || !validKeyword(v.value) {
				return ErrSyntax
			}
			switch v.upper() {
			case "CONDSTORE":
				if _, ok := s.store.(ModSeqStore); ok {
					enabled = append(enabled, "CONDSTORE")
				}
			case "QRESYNC":
				if _, ok := s.store.(ResyncStore); ok {
					enabled = append(enabled, "QRESYNC")
				}
			case "UTF8=ACCEPT":
				enabled = append(enabled, "UTF8=ACCEPT")
			case "IMAP4REV2":
				if !s.cfg.DisableRev2 {
					enabled = append(enabled, "IMAP4rev2")
				}
			}
		}
		var reply strings.Builder
		seen := map[string]bool{}
		for _, name := range enabled {
			if seen[name] {
				continue
			}
			seen[name] = true
			switch name {
			case "IMAP4rev2":
				s.rev2, s.utf8 = true, true
			case "UTF8=ACCEPT":
				s.utf8 = true
			case "CONDSTORE":
				s.condstore = true
			case "QRESYNC":
				s.qresync, s.condstore = true, true
			}
			reply.WriteString(" " + name)
		}
		return s.line("* ENABLED%s", reply.String())
	case "NAMESPACE":
		if len(args) != 0 {
			return ErrSyntax
		}
		return s.line(`* NAMESPACE (("" "/")) NIL NIL`)
	case "IDLE":
		if len(args) != 0 {
			return ErrSyntax
		}
		return s.idle(ctx)
	case "LIST", "LSUB":
		return s.list(ctx, args, command == "LSUB")
	case "STATUS":
		if len(args) < 2 {
			return ErrSyntax
		}
		box, err := s.find(ctx, args[0])
		if err != nil {
			return err
		}
		return s.status(box, args[1:])
	case "CREATE", "DELETE", "RENAME", "SUBSCRIBE", "UNSUBSCRIBE":
		return s.change(ctx, Action(command), args)
	case "SELECT", "EXAMINE":
		return s.selectBox(ctx, args, command == "EXAMINE")
	case "APPEND":
		return s.appendTo(ctx, args)
	}
	if s.selected == nil {
		return ErrSyntax
	}
	uid := command == "UID"
	if uid {
		if len(args) < 1 {
			return ErrSyntax
		}
		command, args = args[0].upper(), args[1:]
		switch command {
		case "FETCH", "SEARCH", "SORT", "THREAD", "STORE", "MOVE", "COPY", "EXPUNGE":
		default:
			return ErrSyntax
		}
		if err := s.refresh(ctx, command == "FETCH" && s.qresync, false); err != nil {
			return err
		}
	}
	switch command {
	case "CHECK":
		if len(args) != 0 {
			return ErrSyntax
		}
		return s.sync(ctx)
	case "UNSELECT", "CLOSE":
		if len(args) != 0 {
			return ErrSyntax
		}
		if command == "CLOSE" && !s.examine {
			if err := s.expunge(ctx, nil, false); err != nil {
				return err
			}
		}
		s.selected, s.saved = nil, nil
		return nil
	case "SEARCH":
		return s.search(ctx, args, uid)
	case "SORT", "THREAD":
		if s.cfg.BaseSubject == nil {
			return ErrSyntax
		}
		return s.order(ctx, command, args, uid)
	case "EXPUNGE":
		if s.examine {
			return ErrDenied
		}
		if uid && len(args) != 1 || !uid && len(args) != 0 {
			return ErrSyntax
		}
		if err := s.expunge(ctx, args, uid); err != nil {
			return err
		}
		return s.refresh(ctx, false, true)
	case "FETCH", "STORE", "COPY", "MOVE":
		if len(args) < 2 || args[0].kind != atom {
			return ErrSyntax
		}
		uids, err := s.selection(args[0].value, uid)
		if err != nil {
			return err
		}
		switch command {
		case "FETCH":
			return s.fetch(ctx, uids, args[1:], uid, args[0].value)
		case "STORE":
			return s.storeFlags(ctx, uids, args[1:], uid)
		default:
			return s.copy(ctx, uids, args[1:], command == "MOVE")
		}
	}
	return ErrSyntax
}

// IDLE is the only state in which the server sends unsolicited changes
// outside an ordinary command. One reader waits for exactly one DONE line.
func (s *session) idle(ctx context.Context) error {
	if err := s.sync(ctx); err != nil {
		return err
	}
	if s.write("+ idling\r\n") != nil || s.flush() != nil {
		return ErrClosed
	}
	done := make(chan bool, 1)
	go func() {
		line, err := wireLine(s.r)
		done <- err == nil && strings.EqualFold(line, "DONE")
	}()
	tick := time.NewTicker(s.cfg.PollInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ErrClosed
		case ok := <-done:
			if !ok {
				return ErrClosed
			}
			return nil
		case <-tick.C:
			check, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := s.store.Check(check)
			if err == nil {
				err = s.sync(check)
			}
			cancel()
			if err != nil || s.flush() != nil {
				return ErrClosed
			}
		}
	}
}

func (s *session) validView(v View) error {
	if v.Box.UIDValidity == 0 || v.Box.UIDNext == 0 || len(v.Entries) > s.cfg.MaxEntries {
		return ErrLimit
	}
	_, versioned := s.store.(ModSeqStore)
	if versioned && v.Box.HighestModSeq <= 0 {
		return ErrConflict
	}
	var last uint32
	for _, m := range v.Entries {
		if versioned && (m.ModSeq <= 0 || m.ModSeq > v.Box.HighestModSeq) {
			return ErrConflict
		}
		if m.UID <= last || m.UID >= v.Box.UIDNext || m.Size < 0 || m.Size > s.cfg.MaxBytes || len(m.Keywords) > 64 {
			return ErrMessage
		}
		last = m.UID
	}
	return nil
}

func (s *session) selectBox(ctx context.Context, args []token, readonly bool) error {
	if len(args) < 1 {
		return ErrSyntax
	}
	_, versioned := s.store.(ModSeqStore)
	if (s.rev2 || versioned) && s.selected != nil {
		if e := s.line("* OK [CLOSED] Previous mailbox closed"); e != nil {
			return e
		}
	}
	s.selected, s.saved = nil, nil
	opt, err := s.selectOptions(args[1:])
	if err != nil {
		return err
	}
	b, hasChildren, err := s.lookup(ctx, args[0])
	if err != nil {
		return err
	}
	v, err := s.store.View(ctx, b.ID, 0)
	if err != nil {
		return err
	}
	if v.Box.ID != b.ID || v.Unchanged {
		return ErrConflict
	}
	if err = s.validView(v); err != nil {
		return err
	}
	s.selected = &v
	s.examine = readonly || v.Box.ReadOnly
	flags := strings.Join(permanent, " ")
	supported := flags + ` \*`
	s.code = "[READ-WRITE] "
	if s.examine {
		supported = ""
		s.code = "[READ-ONLY] "
	}
	s.line("* FLAGS (%s)", flags)
	s.line("* OK [PERMANENTFLAGS (%s)] Permanent flags", supported)
	s.line("* %d EXISTS", len(v.Entries))
	if s.rev2 {
		attrs := listAttrs(b, hasChildren, true)
		old := ""
		if args[0].value != b.Name {
			old = " (OLDNAME (" + s.path(args[0].value) + "))"
		}
		if e := s.line(`* LIST (%s) "/" %s%s`, strings.Join(attrs, " "), s.path(b.Name), old); e != nil {
			return e
		}
	} else {
		s.line("* 0 RECENT")
		for i, m := range v.Entries {
			if m.Flags&Seen == 0 {
				s.line("* OK [UNSEEN %d] First unseen", i+1)
				break
			}
		}
	}
	s.line("* OK [UIDVALIDITY %d] UID validity", v.Box.UIDValidity)
	if err = s.line("* OK [UIDNEXT %d] Next UID", v.Box.UIDNext); err != nil {
		return err
	}
	if err = s.reconcile(ctx, opt); err != nil {
		s.selected = nil
		return err
	}
	return nil
}

// Compare stable UIDs in one pass. EXPUNGE renumbers later entries, so
// deletions are reported in descending order before any new sequence IDs.
func (s *session) sync(ctx context.Context) error { return s.refresh(ctx, false, false) }

func (s *session) refresh(ctx context.Context, deferFlags, expunging bool) error {
	prior := s.selected
	if prior == nil {
		return nil
	}
	next, err := s.store.View(ctx, prior.Box.ID, prior.Revision)
	if errors.Is(err, ErrMissing) || errors.Is(err, ErrDenied) {
		return ErrRevoked
	}
	if err != nil || next.Unchanged {
		return err
	}
	if err = s.validView(next); err != nil {
		return err
	}
	if next.Box.ID != prior.Box.ID || next.Box.UIDValidity != prior.Box.UIDValidity ||
		next.Box.UIDNext < prior.Box.UIDNext || next.Box.HighestModSeq < prior.Box.HighestModSeq || !s.examine && next.Box.ReadOnly {
		return ErrRevoked
	}
	var removed, changed []int
	i, j := 0, 0
	for i < len(prior.Entries) {
		before := prior.Entries[i]
		switch {
		case j == len(next.Entries) || before.UID < next.Entries[j].UID:
			removed = append(removed, i+1)
		case before.UID > next.Entries[j].UID:
			return ErrRevoked
		default:
			after := next.Entries[j]
			if before.Size != after.Size || after.ModSeq < before.ModSeq {
				return ErrRevoked
			}
			if s.condstore && before.ModSeq != after.ModSeq || before.Flags != after.Flags || !slices.Equal(before.Keywords, after.Keywords) {
				changed = append(changed, j+1)
			}
			j++
		}
		i++
	}
	if j < len(next.Entries) && next.Entries[j].UID < prior.Box.UIDNext {
		return ErrRevoked
	}
	if s.qresync && len(removed) > 0 {
		if expunging {
			s.code = fmt.Sprintf("[HIGHESTMODSEQ %d] ", next.Box.HighestModSeq)
		}
		ids := make([]uint32, len(removed))
		for i, n := range removed {
			ids[i] = prior.Entries[n-1].UID
		}
		if err = s.line("* VANISHED %s", compact(ids)); err != nil {
			return err
		}
	} else {
		for _, n := range slices.Backward(removed) {
			if err = s.line("* %d EXPUNGE", n); err != nil {
				return err
			}
		}
	}
	if j < len(next.Entries) {
		if err = s.line("* %d EXISTS", len(next.Entries)); err != nil {
			return err
		}
	}
	if len(removed) > 0 && len(s.saved) > 0 {
		// Intersect ordered IDs without allocating a map or retaining expunges.
		keep := s.saved[:0]
		pos := 0
		for _, id := range s.saved {
			for pos < len(next.Entries) && next.Entries[pos].UID < id {
				pos++
			}
			if pos < len(next.Entries) && next.Entries[pos].UID == id {
				keep = append(keep, id)
			}
		}
		s.saved = keep
	}
	s.selected = &next
	s.pendingFlags = changed
	if deferFlags {
		return nil
	}
	return s.flushFlags()
}

func (s *session) flushFlags() error {
	pending := s.pendingFlags
	s.pendingFlags = nil
	for _, n := range pending {
		if err := s.changedFlags(n, s.selected.Entries[n-1]); err != nil {
			return err
		}
	}
	return nil
}

func (s *session) selection(set string, uid bool) ([]uint32, error) {
	if set == "$" {
		return slices.Clone(s.saved), nil
	}
	return s.selected.selection(set, uid)
}

func (s *session) expunge(ctx context.Context, args []token, uid bool) error {
	var ids []uint32
	if uid {
		var err error
		ids, err = s.selection(args[0].value, true)
		if err != nil {
			return err
		}
	} else {
		for _, m := range s.selected.Entries {
			ids = append(ids, m.UID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return s.store.Expunge(ctx, s.selected.Box.ID, ids)
}

func (s *session) storeFlags(ctx context.Context, uids []uint32, args []token, uid bool) error {
	if s.examine {
		return ErrDenied
	}
	if len(args) < 2 {
		return ErrSyntax
	}
	var bound int64
	conditional := args[0].kind == left
	if conditional {
		mods, rest, err := group(args)
		if err != nil || len(mods) != 2 || mods[0].upper() != "UNCHANGEDSINCE" || len(rest) < 2 {
			return ErrSyntax
		}
		bound, err = modSeq(mods[1], true)
		if err != nil {
			return err
		}
		args = rest
	}
	op := args[0].upper()
	fields := args[1:]
	if fields[0].kind == left {
		list, rest, err := group(fields)
		if err != nil || len(rest) != 0 {
			return ErrSyntax
		}
		fields = list
	}
	var update Update
	command, silent := strings.CutSuffix(op, ".SILENT")
	switch command {
	case "FLAGS":
		update.Mode = Replace
	case "+FLAGS":
		update.Mode = Add
	case "-FLAGS":
		update.Mode = Remove
	default:
		return ErrSyntax
	}
	var err error
	update.Flags, update.Keywords, err = parseFlags(fields)
	if err != nil {
		return err
	}
	if conditional {
		if err = s.enableCondStore(); err != nil {
			return err
		}
	}
	if len(uids) == 0 {
		return nil
	}
	var rows []Entry
	var modified []uint32
	if conditional {
		rows, modified, err = s.store.(ModSeqStore).StoreFlagsSince(ctx, s.selected.Box.ID, uids, update, bound)
	} else {
		rows, err = s.store.StoreFlags(ctx, s.selected.Box.ID, uids, update)
	}
	if err != nil {
		return err
	}
	for _, row := range rows {
		seq, m := s.selected.position(row.UID)
		if m == nil {
			return ErrConflict
		}
		if err = s.applyFlags(m, row); err != nil {
			return err
		}
		if s.condstore {
			if silent {
				err = s.line("* %d FETCH (UID %d MODSEQ (%d))", seq, row.UID, row.ModSeq)
			} else {
				err = s.changedFlags(seq, row)
			}
			if err != nil {
				return err
			}
		} else if !silent {
			id := ""
			if uid {
				id = fmt.Sprintf("UID %d ", row.UID)
			}
			if err = s.line("* %d FETCH (%sFLAGS %s)", seq, id, formatFlags(row.Flags, row.Keywords)); err != nil {
				return err
			}
		}
	}
	return s.modified(modified, uid)
}
