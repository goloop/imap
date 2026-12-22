package imap

import (
	"cmp"
	"context"
	"errors"
	"mime"
	"net/mail"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Text keys are retained only for matching messages. The view is already
// bounded by MaxEntries. Do not retain MIME trees or raw header buffers.
const orderBudget = 64 << 20

type criterion struct {
	key     string
	reverse bool
	column  int
}

type sortPlan struct {
	terms   []criterion
	columns int
	date    bool
}

func parseSort(keys []token) (sortPlan, error) {
	var p sortPlan
	if len(keys) == 0 {
		return p, ErrSyntax
	}
	seen := map[string]bool{}
	for len(keys) > 0 {
		reverse := keys[0].upper() == "REVERSE"
		if reverse {
			keys = keys[1:]
		}
		if len(keys) == 0 {
			return p, ErrSyntax
		}
		key := keys[0].upper()
		keys = keys[1:]
		if seen[key] {
			continue
		}
		seen[key] = true
		c := criterion{key: key, reverse: reverse, column: -1}
		switch key {
		case "DATE":
			p.date = true
		case "SIZE", "ARRIVAL":
		case "FROM", "TO", "CC", "SUBJECT", "DISPLAYFROM", "DISPLAYTO":
			c.column = p.columns
			p.columns++
		default:
			return p, ErrSyntax
		}
		p.terms = append(p.terms, c)
	}
	return p, nil
}

func (s *session) order(ctx context.Context, method string, args []token, uid bool) (failure error) {
	var opt searchOptions
	var plan sortPlan
	var algorithm string
	if method == "SORT" {
		var err error
		opt, args, err = returnOptions(args)
		if err != nil {
			return err
		}
		if opt.save {
			defer func() {
				if failure != nil && !errors.Is(failure, ErrSyntax) {
					s.saved = nil
				}
			}()
		}
		keys, rest, err := group(args)
		if err != nil {
			return ErrSyntax
		}
		plan, err = parseSort(keys)
		if err != nil {
			return err
		}
		args = rest
	} else {
		if len(args) == 0 {
			return ErrSyntax
		}
		algorithm = args[0].upper()
		if algorithm != "ORDEREDSUBJECT" && algorithm != "REFERENCES" {
			return ErrSyntax
		}
		args = args[1:]
	}
	if len(args) < 2 || args[0].kind != atom && args[0].kind != quote {
		return ErrSyntax
	}
	charset := strings.ToUpper(args[0].value)
	if charset != "US-ASCII" && charset != "UTF-8" {
		return errCharset
	}
	if algorithm != "" {
		return s.threads(ctx, algorithm, args[1:], uid, charset == "UTF-8")
	}
	rows, err := s.sorted(ctx, plan, args[1:], charset == "UTF-8")
	if err != nil {
		return err
	}
	if opt.extended {
		if opt.save {
			saved := slices.Clone(opt.saved(rows))
			for i, n := range saved {
				saved[i] = s.selected.Entries[n-1].UID
			}
			// The stored result is always in UID order. Its use as a set
			// remains correct after expunges, even after a backwards sort.
			slices.Sort(saved)
			s.saved = saved
		}
		if uid {
			for i, n := range rows {
				rows[i] = s.selected.Entries[n-1].UID
			}
		}
		return s.result(opt, uid, rows)
	}
	mod := s.maxModSeq(opt, rows, false)
	var result strings.Builder
	result.Grow(len(rows) * 6)
	var buf [10]byte
	for _, row := range rows {
		if uid {
			row = s.selected.Entries[row-1].UID
		}
		result.WriteByte(' ')
		result.Write(strconv.AppendUint(buf[:0], uint64(row), 10))
	}
	return s.line("* SORT%s%s", result.String(), modSuffix(mod))
}

// Only sequence numbers move during the sort. Allocate parallel columns
// only for the requested header fields. Metadata keys reuse the view.
type orderValues struct {
	view   *View
	plan   sortPlan
	sent   []int64
	fields []string
}

func (v *orderValues) compare(a, b uint32) int {
	i, j := int(a-1), int(b-1)
	left, right := &v.view.Entries[i], &v.view.Entries[j]
	for _, term := range v.plan.terms {
		var diff int
		switch term.key {
		case "ARRIVAL":
			diff = cmp.Compare(left.Date.Unix(), right.Date.Unix())
		case "SIZE":
			diff = cmp.Compare(left.Size, right.Size)
		case "DATE":
			diff = cmp.Compare(v.sent[i], v.sent[j])
		default:
			diff = strings.Compare(v.fields[i*v.plan.columns+term.column], v.fields[j*v.plan.columns+term.column])
		}
		if diff != 0 {
			if term.reverse {
				return -diff
			}
			return diff
		}
	}
	return cmp.Compare(a, b)
}

func (s *session) sorted(ctx context.Context, plan sortPlan, args []token, unicodeTerms bool) ([]uint32, error) {
	n := len(s.selected.Entries)
	per := 4 + plan.columns*16
	if plan.date {
		per += 8
	}
	if n > orderBudget/per {
		return nil, ErrLimit
	}
	budget := orderBudget - n*per
	rows := make([]uint32, 0, n)
	v := orderValues{view: s.selected, plan: plan}
	if plan.date {
		v.sent = make([]int64, n)
	}
	if plan.columns > 0 {
		v.fields = make([]string, n*plan.columns)
	}
	err := s.visit(ctx, args, unicodeTerms, func(r *searchRecord) error {
		index := int(r.sequence - 1)
		if plan.columns != 0 || plan.date {
			m := r.header()
			if m == nil {
				return r.err
			}
			if plan.date {
				v.sent[index] = sentTime(m.fields.Get("Date"), r.entry.Date)
			}
			for _, term := range plan.terms {
				if term.column < 0 {
					continue
				}
				var value string
				if term.key == "SUBJECT" {
					value, _ = s.subject(m.fields)
				} else {
					value = firstAddress(m.fields, term.key)
				}
				budget -= len(value)
				if budget < 0 {
					return ErrLimit
				}
				v.fields[index*plan.columns+term.column] = strings.Clone(value)
			}
		}
		rows = append(rows, r.sequence)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(rows, v.compare)
	return rows, ctx.Err()
}

func (s *session) subject(fields textproto.MIMEHeader) (string, bool) {
	decoded, valid := decodedField(fields.Get("Subject"))
	value, reply := s.cfg.BaseSubject(decoded)
	return collationKey(value, valid), reply
}

func sentTime(raw string, internal time.Time) int64 {
	if date, err := mail.ParseDate(raw); err == nil {
		_, offset := date.Zone()
		if offset <= -86400 || offset >= 86400 {
			return date.Unix() + int64(offset)
		}
		return date.Unix()
	}
	// A valid calendar day with a malformed timezone or time can
	// usually still be ordered. An unparseable Date uses INTERNALDATE.
	if _, rest, ok := strings.Cut(raw, ","); ok {
		raw = rest
	}
	fields := strings.Fields(raw)
	if len(fields) >= 3 {
		day := strings.Join(fields[:3], " ")
		if len(fields) >= 4 {
			if date, err := mail.ParseDate(day + " " + fields[3] + " +0000"); err == nil {
				return date.Unix()
			}
		}
		if date, err := mail.ParseDate(day + " 00:00:00 +0000"); err == nil {
			return date.Unix()
		}
	}
	return internal.Unix()
}

// The original FROM/TO/CC criteria use only the first local part.
// DISPLAYFROM and DISPLAYTO prefer the display name, then the full address.
func firstAddress(h textproto.MIMEHeader, key string) string {
	name, display := strings.CutPrefix(key, "DISPLAY")
	parser := mail.AddressParser{WordDecoder: &mime.WordDecoder{CharsetReader: charsetReader}}
	for _, raw := range h.Values(name) {
		list, err := parser.ParseList(raw)
		if err != nil || len(list) == 0 {
			continue
		}
		a := list[0]
		value := a.Address
		if display {
			if a.Name != "" {
				value = a.Name
			}
		} else if i := strings.LastIndexByte(value, '@'); i >= 0 {
			value = value[:i]
		}
		return collationKey(value, true)
	}
	return ""
}
