package imap

import (
	"context"
	"fmt"
	"strings"
)

// ModSeqStore enables CONDSTORE (RFC 7162) after authentication. Return
// positive, persistent per-folder and per-message modification sequences.
// Revisions can encode other view changes, e.g. a read-only grant, and
// must invalidate the view whenever its mod-sequences change.
//
// StoreFlagsSince compares the bound and changes flags under the same
// write lock. Return current entries for all successes, including no-ops,
// and a sorted list of UIDs whose ModSeq exceeded the inclusive bound.
// Expunged UIDs are ignored. StoreFlags must return ModSeq as well.
type ModSeqStore interface {
	Store
	StoreFlagsSince(ctx context.Context, id string, uids []uint32, op Update, bound int64) (entries []Entry, modified []uint32, err error)
}

// ResyncStore adds QRESYNC. Return removed UIDs in ascending order for
// after < ModSeq <= through. Check authorization on every call. If the
// history has expired, return complete=false. The server then computes
// missing UID ranges in the selected view, without expanding UID ranges.
type ResyncStore interface {
	ModSeqStore
	ExpungedSince(ctx context.Context, id string, after, through int64) (uids []uint32, complete bool, err error)
}

func modSeq(t token, zero bool) (int64, error) {
	if t.kind != atom {
		return 0, ErrSyntax
	}
	n, err := number64(t.value, true)
	if err != nil || n == 0 && (!zero || t.value != "0") {
		return 0, ErrSyntax
	}
	return n, nil
}

func (s *session) enableCondStore() error {
	if s.condstore {
		return nil
	}
	if _, ok := s.store.(ModSeqStore); !ok {
		return ErrSyntax
	}
	s.condstore = true
	if s.selected != nil {
		return s.highest()
	}
	return nil
}

func (s *session) highest() error {
	return s.line("* OK [HIGHESTMODSEQ %d] Highest modification sequence", s.selected.Box.HighestModSeq)
}

func (s *session) changedFlags(seq int, m Entry) error {
	flags := formatFlags(m.Flags, m.Keywords)
	if s.condstore {
		return s.line("* %d FETCH (UID %d FLAGS %s MODSEQ (%d))", seq, m.UID, flags, m.ModSeq)
	}
	return s.line("* %d FETCH (UID %d FLAGS %s)", seq, m.UID, flags)
}

// Ordinary FETCH and STORE cannot report an unrelated expunge. Never
// let the client advance its checkpoint across an unseen change. For a
// contiguous local change we can advance without reading a new view.
func (s *session) applyFlags(m *Entry, row Entry) error {
	if _, ok := s.store.(ModSeqStore); ok {
		if row.ModSeq <= 0 || row.ModSeq < m.ModSeq {
			return ErrRevoked
		}
		box := &s.selected.Box
		if row.ModSeq > box.HighestModSeq {
			if row.ModSeq == box.HighestModSeq+1 {
				box.HighestModSeq = row.ModSeq
			} else if s.condstore {
				s.delayed = true
			}
		}
		m.ModSeq = row.ModSeq
	}
	m.Flags, m.Keywords = row.Flags, row.Keywords
	return nil
}

func (s *session) modified(ids []uint32, uid bool) error {
	if len(ids) == 0 {
		return nil
	}
	if !uid {
		for i, id := range ids {
			pos, m := s.selected.position(id)
			if m == nil {
				return ErrConflict
			}
			ids[i] = uint32(pos)
		}
	}
	s.code = "[MODIFIED " + compact(ids) + "] "
	return nil
}

func (q *query) modCriterion() (predicate, error) {
	t, err := q.pop()
	if err != nil {
		return nil, err
	}
	if t.kind == quote {
		// A single version covers all shared and private flag changes.
		const prefix = "/flags/"
		if len(t.value) <= len(prefix) || !strings.EqualFold(t.value[:len(prefix)], prefix) {
			return nil, ErrSyntax
		}
		flag := t.value[len(prefix):]
		if strings.EqualFold(flag, `\Recent`) || !validKeyword(strings.TrimPrefix(flag, `\`)) {
			return nil, ErrSyntax
		}
		kind, e := q.pop()
		if e != nil || (kind.upper() != "ALL" && kind.upper() != "PRIV" && kind.upper() != "SHARED") {
			return nil, ErrSyntax
		}
		t, err = q.pop()
		if err != nil {
			return nil, err
		}
	}
	n, err := modSeq(t, true)
	if err != nil {
		return nil, err
	}
	q.modSearch = true
	return func(r *searchRecord) bool { return r.entry.ModSeq >= n }, nil
}

func (s *session) maxModSeq(opt searchOptions, ids []uint32, uid bool) int64 {
	if !s.modSearch || len(ids) == 0 {
		return 0
	}
	var n int64
	for _, id := range opt.saved(ids) {
		if uid {
			_, m := s.selected.position(id)
			if m != nil {
				n = max(n, m.ModSeq)
			}
		} else {
			n = max(n, s.selected.Entries[id-1].ModSeq)
		}
	}
	return n
}

func modSuffix(n int64) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(" (MODSEQ %d)", n)
}
