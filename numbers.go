package imap

import (
	"slices"
	"sort"
	"strconv"
	"strings"
)

type interval struct{ lo, hi uint32 }
type intervals []interval

func decimal(s string, zero bool) (uint32, error) {
	if s == "" || !zero && s[0] == '0' {
		return 0, ErrSyntax
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, ErrSyntax
		}
	}
	n, e := strconv.ParseUint(s, 10, 32)
	if e != nil {
		return 0, ErrSyntax
	}
	return uint32(n), nil
}

func number64(s string, zero bool) (int64, error) {
	if s == "" || !zero && s[0] == '0' {
		return 0, ErrSyntax
	}
	n, e := strconv.ParseUint(s, 10, 63)
	if e != nil {
		return 0, ErrSyntax
	}
	return int64(n), nil
}

func num(n uint32) string { return strconv.FormatUint(uint64(n), 10) }

// Interpret ranges as intervals, including reversed ranges. Never allocate
// on the basis of a client-supplied UID or last value.
func numbers(s string, highest uint32, sequence bool) (intervals, error) {
	var spans intervals
	parse := func(s string) (uint32, error) {
		if s == "*" {
			if highest == 0 && sequence {
				return 0, ErrSyntax
			}
			return highest, nil
		}
		n, e := decimal(s, false)
		if sequence && n > highest {
			return 0, ErrSyntax
		}
		return n, e
	}
	for part := range strings.SplitSeq(s, ",") {
		left, right, ranged := strings.Cut(part, ":")
		a, err := parse(left)
		if err != nil {
			return nil, err
		}
		b := a
		if ranged {
			b, err = parse(right)
			if err != nil {
				return nil, err
			}
		}
		spans = append(spans, interval{min(a, b), max(a, b)})
	}
	slices.SortFunc(spans, func(a, b interval) int {
		if a.lo < b.lo {
			return -1
		}
		if a.lo > b.lo {
			return 1
		}
		return 0
	})
	merged := spans[:0]
	for _, v := range spans {
		n := len(merged)
		if n > 0 && merged[n-1].hi >= v.lo {
			merged[n-1].hi = max(merged[n-1].hi, v.hi)
		} else {
			merged = append(merged, v)
		}
	}
	return merged, nil
}

func (set intervals) includes(n uint32) bool {
	pos := sort.Search(len(set), func(i int) bool { return set[i].hi >= n })
	return pos < len(set) && n >= set[pos].lo
}

func (v *View) lastUID() uint32 {
	if len(v.Entries) == 0 {
		return 0
	}
	return v.Entries[len(v.Entries)-1].UID
}

func (v *View) selection(set string, useUID bool) ([]uint32, error) {
	end := uint32(len(v.Entries))
	if useUID {
		end = v.lastUID()
	}
	ranges, err := numbers(set, end, !useUID)
	if err != nil {
		return nil, err
	}
	var uids []uint32
	for i, m := range v.Entries {
		number := uint32(i + 1)
		if useUID {
			number = m.UID
		}
		if ranges.includes(number) {
			uids = append(uids, m.UID)
		}
	}
	return uids, nil
}

func (v *View) position(uid uint32) (int, *Entry) {
	i := sort.Search(len(v.Entries), func(i int) bool { return v.Entries[i].UID >= uid })
	if i == len(v.Entries) || v.Entries[i].UID != uid {
		return 0, nil
	}
	return i + 1, &v.Entries[i]
}

func compact(ids []uint32) string {
	var out strings.Builder
	for i := 0; i < len(ids); i++ {
		if i > 0 {
			out.WriteByte(',')
		}
		out.WriteString(num(ids[i]))
		j := i
		for i+1 < len(ids) && ids[i+1] == ids[i]+1 {
			i++
		}
		if j != i {
			out.WriteByte(':')
			out.WriteString(num(ids[i]))
		}
	}
	return out.String()
}
