package imap

import (
	"cmp"
	"context"
	"net/mail"
	"net/textproto"
	"slices"
	"strings"
)

// A zero ID is a missing ancestor. Parent pointers are authoritative
// during REFERENCES linking. Build child slices only after the last
// message has corrected any links suggested by truncated references.
type threadNode struct {
	id       uint32
	sent     int64
	subject  string
	reply    bool
	parent   *threadNode
	count    int
	children []*threadNode
}

func (n *threadNode) head() *threadNode {
	if n.id == 0 {
		return n.children[0]
	}
	return n
}

func compareThread(x, y *threadNode) int {
	a, b := x.head(), y.head()
	if diff := cmp.Compare(a.sent, b.sent); diff != 0 {
		return diff
	}
	return cmp.Compare(a.id, b.id)
}

func (s *session) threads(ctx context.Context, algorithm string, args []token, uid, unicodeTerms bool) error {
	forest := threadForest{index: map[string]*threadNode{}, remaining: orderBudget, checks: 8 << 20}
	err := s.visit(ctx, args, unicodeTerms, func(r *searchRecord) error {
		m := r.header()
		if m == nil {
			return r.err
		}
		n := &threadNode{}
		if algorithm == "REFERENCES" {
			ids, _ := threadIDs(m.fields.Values("Message-ID"), 1)
			if len(ids) > 0 {
				if existing := forest.index[ids[0]]; existing != nil {
					if existing.id == 0 {
						n = existing
					}
				} else {
					forest.index[strings.Clone(ids[0])] = n
					forest.remaining -= len(ids[0])
				}
			}
		}
		n.id = r.number(uid)
		n.sent = sentTime(m.fields.Get("Date"), r.entry.Date)
		subject, reply := s.subject(m.fields)
		forest.remaining -= len(subject) + 176
		if forest.remaining < 0 {
			return ErrLimit
		}
		n.subject, n.reply = strings.Clone(subject), reply
		forest.messages = append(forest.messages, n)
		if algorithm == "REFERENCES" {
			return forest.link(n, m.fields)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(forest.messages) == 0 {
		return s.line("* THREAD")
	}
	var roots []*threadNode
	if algorithm == "REFERENCES" {
		roots = forest.byReferences()
	} else {
		roots = bySubject(forest.messages)
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return s.line("* THREAD %s", formatThreads(roots))
}

func bySubject(nodes []*threadNode) []*threadNode {
	slices.SortFunc(nodes, compareThread)
	groups := map[string]*threadNode{}
	var roots []*threadNode
	for _, n := range nodes {
		if first := groups[n.subject]; first != nil {
			first.children = append(first.children, n)
		} else {
			groups[n.subject] = n
			roots = append(roots, n)
		}
	}
	return roots
}

// Normalize quoted local parts but preserve the case of both halves.
// Ignore message-like text inside comments and stop once the requested
// number of IDs has been seen. No valid angle brackets implies no ID.
func threadIDs(values []string, limit int) ([]string, bool) {
	var ids []string
	for _, value := range values {
		start, comment := -1, 0
		quote := false
		for i := 0; i < len(value); i++ {
			ch := value[i]
			if ch == '\\' && (quote || comment > 0) {
				i++
				continue
			}
			if comment > 0 {
				if ch == '(' {
					comment++
				}
				if ch == ')' {
					comment--
				}
				continue
			}
			if ch == '"' {
				quote = !quote
				continue
			}
			if quote {
				continue
			}
			switch ch {
			case '(':
				comment++
			case '<':
				start = i + 1
			case '>':
				if start < 0 {
					continue
				}
				raw := value[start:i]
				start = -1
				if !strings.Contains(raw, "@") {
					continue
				}
				a, err := mail.ParseAddress(raw)
				if err == nil && a.Name == "" && strings.Contains(a.Address, "@") {
					ids = append(ids, a.Address)
					if len(ids) == limit {
						return ids, true
					}
				}
			}
		}
	}
	return ids, false
}

type threadForest struct {
	index     map[string]*threadNode
	messages  []*threadNode
	remaining int
	checks    int
}

// A newly added leaf cannot close a cycle. Walk the proposed parent
// chain only when the child already has descendants. Bound the cost of
// maliciously reversed chains independently of the message quota.
func (f *threadForest) parent(child, parent *threadNode) error {
	if child == parent {
		return nil
	}
	if child.count != 0 {
		for p := parent; p != nil; p = p.parent {
			f.checks--
			if f.checks < 0 {
				return ErrLimit
			}
			if p == child {
				return nil
			}
		}
	}
	child.parent = parent
	parent.count++
	return nil
}

func (f *threadForest) link(n *threadNode, h textproto.MIMEHeader) error {
	ids, excess := threadIDs(h.Values("References"), 2049)
	if excess {
		return ErrLimit
	}
	if len(ids) == 0 {
		ids, _ = threadIDs(h.Values("In-Reply-To"), 1)
	}
	var last *threadNode
	for _, id := range ids {
		m := f.index[id]
		if m == nil {
			f.remaining -= len(id) + 176
			if f.remaining < 0 {
				return ErrLimit
			}
			m = &threadNode{}
			f.index[strings.Clone(id)] = m
		}
		f.checks--
		if f.checks < 0 {
			return ErrLimit
		}
		if last != nil && m.parent == nil {
			if err := f.parent(m, last); err != nil {
				return err
			}
		}
		last = m
	}
	if n.parent != nil {
		n.parent.count--
		n.parent = nil
	}
	if last != nil {
		return f.parent(n, last)
	}
	return nil
}

func (f *threadForest) byReferences() []*threadNode {
	// Prune all non-root dummy ancestors with path compression.
	var roots []*threadNode
	for _, m := range f.messages {
		p := m.parent
		for p != nil && p.id == 0 && p.parent != nil {
			p = p.parent
		}
		for d := m.parent; d != p; {
			next := d.parent
			d.parent = p
			d = next
		}
		if p == nil {
			roots = append(roots, m)
			continue
		}
		if p.id == 0 && len(p.children) == 0 {
			roots = append(roots, p)
		}
		p.children = append(p.children, m)
	}
	for i, n := range roots {
		if n.id == 0 {
			if len(n.children) == 1 {
				roots[i] = n.children[0]
			} else {
				slices.SortFunc(n.children, compareThread)
			}
		}
	}
	slices.SortFunc(roots, compareThread)
	merged := mergeSubjects(roots)
	// Every remaining child of a dummy is a real message. The other
	// sibling lists contain real nodes only and can sort independently.
	for _, n := range f.messages {
		slices.SortFunc(n.children, compareThread)
	}
	for _, n := range merged {
		if n.id == 0 {
			slices.SortFunc(n.children, compareThread)
		}
	}
	slices.SortFunc(merged, compareThread)
	return merged
}

func mergeSubjects(roots []*threadNode) []*threadNode {
	// Select the preferred head before merging, preferring a dummy or
	// an original over a reply. An empty subject never joins two trees.
	table := map[string]*threadNode{}
	var result []*threadNode
	for _, n := range roots {
		subject := n.head().subject
		if subject == "" {
			result = append(result, n)
			continue
		}
		p := table[subject]
		if p == nil || p.id != 0 && (n.id == 0 || p.reply && !n.reply) {
			table[subject] = n
		}
	}
	for _, n := range roots {
		subject := n.head().subject
		p := table[subject]
		switch {
		case p == nil || p == n:
		case p.id == 0 && n.id == 0:
			p.children = append(p.children, n.children...)
		case p.id == 0 || n.reply && !p.reply:
			p.children = append(p.children, n)
		default:
			table[subject] = &threadNode{children: []*threadNode{p, n}}
		}
	}
	for _, n := range table {
		result = append(result, n)
	}
	return result
}

// Encode a linear chain as one list. An explicit stack handles wide
// forks and deep threads without recursion. A nil entry closes a list.
func formatThreads(roots []*threadNode) string {
	var result strings.Builder
	stack := make([]*threadNode, 0, len(roots))
	push := func(nodes []*threadNode) {
		for i := len(nodes) - 1; i >= 0; i-- {
			stack = append(stack, nodes[i])
		}
	}
	push(roots)
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if n == nil {
			result.WriteByte(')')
			continue
		}
		result.WriteByte('(')
		for {
			if n.id != 0 {
				result.WriteString(num(n.id))
				if len(n.children) > 0 {
					result.WriteByte(' ')
				}
			}
			switch len(n.children) {
			case 0:
				result.WriteByte(')')
			case 1:
				n = n.children[0]
				continue
			default:
				stack = append(stack, nil)
				push(n.children)
			}
			break
		}
	}
	return result.String()
}
