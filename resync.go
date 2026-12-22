package imap

import (
	"context"
	"strings"
)

type resync struct {
	validity               uint32
	after                  int64
	known, positions, uids intervals
}

func (s *session) selectOptions(args []token) (resync, error) {
	var r resync
	if len(args) == 0 {
		return r, nil
	}
	list, rest, err := group(args)
	if err != nil || len(rest) > 0 || len(list) == 0 {
		return r, ErrSyntax
	}
	cond := false
	for len(list) > 0 {
		switch list[0].upper() {
		case "CONDSTORE":
			if cond {
				return r, ErrSyntax
			}
			cond = true
			list = list[1:]
		case "QRESYNC":
			if !s.qresync || r.validity != 0 {
				return r, ErrSyntax
			}
			var data []token
			data, list, err = group(list[1:])
			if err != nil || len(data) < 2 || data[0].kind != atom {
				return r, ErrSyntax
			}
			r.validity, err = decimal(data[0].value, false)
			if err != nil {
				return r, err
			}
			r.after, err = modSeq(data[1], false)
			if err != nil {
				return r, err
			}
			data = data[2:]
			if len(data) > 0 && data[0].kind == atom {
				if strings.Contains(data[0].value, "*") {
					return r, ErrSyntax
				}
				r.known, err = numbers(data[0].value, 0, false)
				if err != nil {
					return r, err
				}
				data = data[1:]
			}
			if len(data) > 0 {
				pair, tail, e := group(data)
				if e != nil || len(tail) > 0 || len(pair) != 2 {
					return r, ErrSyntax
				}
				var n, m uint64
				r.positions, n, e = ascending(pair[0])
				if e != nil {
					return r, e
				}
				r.uids, m, e = ascending(pair[1])
				if e != nil || n != m {
					return r, ErrSyntax
				}
			}
		default:
			return r, ErrSyntax
		}
	}
	if cond {
		err = s.enableCondStore()
	}
	return r, err
}

// The match data is two strictly increasing sets of the same cardinality.
// Keep intervals compressed even when a peer supplies 1:4294967295.
func ascending(t token) (intervals, uint64, error) {
	if t.kind != atom {
		return nil, 0, ErrSyntax
	}
	var spans intervals
	var count uint64
	var last uint32
	for part := range strings.SplitSeq(t.value, ",") {
		a, b, ranged := strings.Cut(part, ":")
		lo, err := decimal(a, false)
		if err != nil || lo <= last {
			return nil, 0, ErrSyntax
		}
		hi := lo
		if ranged {
			hi, err = decimal(b, false)
			if err != nil || hi < lo {
				return nil, 0, ErrSyntax
			}
		}
		count += uint64(hi-lo) + 1
		spans = append(spans, interval{lo, hi})
		last = hi
	}
	return spans, count, nil
}

// matchingUID stops at the first divergence, or at the end of the current
// mailbox. Its work is bounded by the view, not the last requested position.
func (r resync) matchingUID(v *View) uint32 {
	var match uint32
	var u interval
	for _, seq := range r.positions {
		for n := seq.lo; n <= seq.hi && uint64(n) <= uint64(len(v.Entries)); n++ {
			if u.lo == 0 {
				u = r.uids[0]
				r.uids = r.uids[1:]
			}
			if v.Entries[n-1].UID != u.lo {
				return match
			}
			match = u.lo
			if u.lo == u.hi {
				u.lo = 0
			} else {
				u.lo++
			}
		}
	}
	return match
}

// gaps intersects the requested UID intervals with the complement of
// active UIDs. Skip all IDs at or above UIDNEXT, including future mail.
func (v *View) gaps(known intervals, matched uint32) string {
	var out strings.Builder
	write := func(lo, hi uint32) {
		if lo > hi {
			return
		}
		if out.Len() > 0 {
			out.WriteByte(',')
		}
		out.WriteString(num(lo))
		if lo < hi {
			out.WriteByte(':')
			out.WriteString(num(hi))
		}
	}
	var i int
	for _, span := range known {
		lo, hi := max(matched+1, span.lo), min(v.Box.UIDNext-1, span.hi)
		if lo > hi {
			continue
		}
		for i < len(v.Entries) && v.Entries[i].UID <= hi {
			if id := v.Entries[i].UID; id >= lo {
				write(lo, id-1)
				lo = id + 1
			}
			i++
		}
		write(lo, hi)
	}
	return out.String()
}

func (s *session) earlier(ctx context.Context, r resync) error {
	v := s.selected
	if r.after >= v.Box.HighestModSeq || v.Box.UIDNext <= 1 {
		return nil
	}
	if r.known == nil {
		r.known = intervals{{1, v.Box.UIDNext - 1}}
	}
	matched := r.matchingUID(v)
	store, ok := s.store.(ResyncStore)
	if !ok {
		return ErrSyntax
	}
	gone, complete, err := store.ExpungedSince(ctx, v.Box.ID, r.after, v.Box.HighestModSeq)
	if err != nil {
		return err
	}
	var ids string
	if complete {
		filtered := gone[:0]
		var last uint32
		for _, id := range gone {
			if id <= last || id >= v.Box.UIDNext {
				return ErrConflict
			}
			if _, m := v.position(id); m != nil {
				return ErrConflict
			}
			last = id
			if id > matched && r.known.includes(id) {
				filtered = append(filtered, id)
			}
		}
		ids = compact(filtered)
	} else {
		ids = v.gaps(r.known, matched)
	}
	if ids == "" {
		return nil
	}
	return s.line("* VANISHED (EARLIER) %s", ids)
}

func (s *session) reconcile(ctx context.Context, r resync) error {
	if !s.condstore {
		return nil
	}
	if err := s.highest(); err != nil {
		return err
	}
	v := s.selected
	if r.validity != v.Box.UIDValidity || r.after >= v.Box.HighestModSeq {
		return nil
	}
	if err := s.earlier(ctx, r); err != nil {
		return err
	}
	for i, m := range v.Entries {
		if m.ModSeq > r.after && (r.known == nil || r.known.includes(m.UID)) {
			if err := s.changedFlags(i+1, m); err != nil {
				return err
			}
		}
	}
	return nil
}
