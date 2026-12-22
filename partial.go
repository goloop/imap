package imap

import (
	"errors"
	"strings"
)

// PARTIAL addresses positions in the matched set, never UIDs or sequence
// numbers. Keep the original spelling for the ESEARCH response.
type partialRange struct {
	raw       string
	low, high uint32
	last      bool
}

func parsePartial(v token) (partialRange, error) {
	left, right, ok := strings.Cut(v.value, ":")
	a, last := strings.CutPrefix(left, "-")
	b, alsoLast := strings.CutPrefix(right, "-")
	if v.kind != atom || !ok || last != alsoLast {
		return partialRange{}, ErrSyntax
	}
	lo, e := decimal(a, false)
	hi, f := decimal(b, false)
	if e != nil || f != nil {
		return partialRange{}, ErrSyntax
	}
	return partialRange{raw: v.value, low: min(lo, hi), high: max(lo, hi), last: last}, nil
}

func (p partialRange) bounds(n int) (int, int) {
	lo, hi := int(min(p.low-1, uint32(n))), int(min(p.high, uint32(n)))
	if p.last {
		return n - hi, n - lo
	}
	return lo, hi
}

func (p partialRange) selectIDs(ids []uint32) []uint32 {
	lo, hi := p.bounds(len(ids))
	return ids[lo:hi]
}

func (p partialRange) response(ids []uint32) string {
	data := "NIL"
	if result := p.selectIDs(ids); len(result) > 0 {
		data = compact(result)
	}
	return "(" + p.raw + " " + data + ")"
}

var errWindowComplete = errors.New("imap: search window complete")

// Split off the optional modifier group after a macro, single attribute,
// or parenthesized list. Section syntax is already one token.
func fetchOptions(args []token) ([]token, []token, error) {
	if len(args) == 0 {
		return nil, nil, ErrSyntax
	}
	n := 1
	if args[0].kind == left {
		list, _, e := group(args)
		if e != nil {
			return nil, nil, e
		}
		n = len(list) + 2
	}
	if len(args) == n {
		return args, nil, nil
	}
	more, rest, err := group(args[n:])
	if err != nil || len(rest) != 0 || len(more) == 0 {
		return nil, nil, ErrSyntax
	}
	return args[:n], more, nil
}
