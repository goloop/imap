package imap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf8"
)

// The protocol accepts the application's subject extractor. These
// fixtures need only the two markers used in this file.
func fixtureBaseSubject(s string) (string, bool) {
	for _, prefix := range []string{"Re: ", "Fwd: "} {
		if strings.HasPrefix(s, prefix) {
			return strings.TrimPrefix(s, prefix), true
		}
	}
	return s, false
}

func TestCollation(t *testing.T) {
	for _, tc := range []struct {
		raw, needle, charset string
		found                bool
	}{
		{"Киі\u0308в", "КИЇВ", "UTF-8", true},
		{"hello\u00e9word", "oe\u0301W", "", true},
		{"Re: meeting", "Re: MEETING", "utf-8", true},
		{"\xC9cole", "e\u0301COLE", "ISO-8859-1", true},
		{"MixedCase", "mixed", "x-unknown", false},
		{"MixedCase", "Mixed", "x-unknown", true},
		{"abc\xffDEF", "ABC", "UTF-8", false},
		{"ABC\xffdef", "ABC", "UTF-8", true},
		{"X", "Y", "UTF-8", false},
		{strings.Repeat("A", 32767) + "Їжа", "aі\u0308ж", "UTF-8", true},
		{strings.Repeat("a", 32769) + "Їжа", "Їжа", "unknown", true},
		{"hello", "helloX", "", false},
		{"\xf0\x9f\x90\x99", "\U0001f419", "UTF-8", true},
	} {
		open := func() io.Reader { return iotest.OneByteReader(strings.NewReader(tc.raw)) }
		plain := func() io.Reader { return strings.NewReader(tc.raw) }
		if n := newNeedle(tc.needle); n.stream(open, tc.charset) != tc.found || n.stream(plain, tc.charset) != tc.found {
			t.Fatalf("stream search %s/%q, %d bytes", tc.charset, tc.needle, len(tc.raw))
		}
	}
	bad := "=?x-unknown?Q?Desk?="
	if newNeedle("desk").header("", bad) || !newNeedle("Desk").header("", bad) {
		t.Fatal("unknown header charset not compared as bytes")
	}
	if collationKey("A", false) <= collationKey("Z", true) {
		t.Fatal("invalid field sorts before Unicode")
	}
}

func TestSortCommand(t *testing.T) {
	b := &indexed{}
	message := func(subject, from, to, cc, sent, body string) string {
		return "Date: " + sent + "\r\nFrom: " + from + "\r\nTo: " + to + "\r\nCc: " + cc + "\r\nSubject: " + subject + "\r\n\r\n" + body
	}
	m1 := message("Re: Beta", "Ann <z@one.test>", "Bee <c@one.test>", "a@d.example", "Mon, 21 Dec 2026 12:00:00 +0200", "1")
	m2 := message("Alpha", "Zoe <a@one.test>", "Xenia <a@one.test>", "c@d.example", "Mon, 21 Dec 2026 10:00:00 +0000", strings.Repeat("k", 300))
	m3 := message("beta", "bob@two.test", "Ada <b@two.test>", "b@d.example", "Mon, 21 Dec 2026 09:00:00 +0000", "x")
	p := connectBackend(t, func(store *backend) Store { b.backend = store; return b }, m1, m2, m3)
	p.want("CAPABILITY", " I18NLEVEL=1", " SORT ", " SORT=DISPLAY ", " THREAD=ORDEREDSUBJECT", " THREAD=REFERENCES")
	p.want("SORT (SIZE) UTF-8 ALL", "z0 BAD")
	p.b.mu.Lock()
	for i, n := range []int64{200, 300, 100} {
		p.b.boxes["INBOX"].entries[i].Date = time.Unix(n, 0)
	}
	p.b.mu.Unlock()
	p.want("SELECT INBOX", "3 EXISTS")
	p.want("SORT (ARRIVAL) UTF-8 ALL", "* SORT 3 1 2\r\n")
	p.want("UID SORT (REVERSE ARRIVAL) US-ASCII ALL", "* SORT 2 1 3\r\n")
	p.want("SORT (REVERSE SIZE) UTF-8 ALL", "* SORT 2 ")
	p.want("SORT (SIZE) UTF-8 SEEN", "* SORT\r\n")
	if b.reads.Load() != 0 || b.batches.Load() != 0 {
		t.Fatal("unnecessary header fetch")
	}
	for _, tc := range []struct{ key, want string }{
		{"DATE", "3 1 2"}, {"REVERSE DATE", "1 2 3"}, {"SUBJECT", "2 1 3"}, {"SUBJECT DATE", "2 3 1"},
		{"REVERSE SUBJECT", "1 3 2"}, {"REVERSE SUBJECT SUBJECT REVERSE DATE", "1 3 2"},
		{"FROM", "2 3 1"}, {"DISPLAYFROM", "1 3 2"}, {"TO", "2 3 1"}, {"DISPLAYTO", "3 1 2"},
		{"CC", "1 3 2"}, {"REVERSE CC", "2 3 1"},
	} {
		p.want("UID SORT ("+tc.key+") \"UTF-8\" ALL", "* SORT "+tc.want+"\r\n")
	}
	p.want("SORT (DATE) UTF-8 NOT SUBJECT alpha", "* SORT 3 1\r\n")
	p.want("UID SEARCH RETURN (SAVE) SUBJECT beta", "z0 OK")
	p.want("UID SORT (REVERSE FROM) UTF-8 UID $", "* SORT 1 3\r\n")
	p.want("UID THREAD ORDEREDSUBJECT UTF-8 $", "* THREAD (3 1)\r\n")
	if b.reads.Load() != 0 || b.batches.Load() < 12 {
		t.Fatal(b.reads.Load(), b.batches.Load())
	}
	p.want("UID STORE 1 +FLAGS.SILENT (\\Deleted)", "z0 OK")
	p.want("UID EXPUNGE 1", "* 1 EXPUNGE")
	p.want("UID SORT (DATE) UTF-8 ALL", "* SORT 3 2\r\n")
	p.want("SORT (DATE) UTF-8 ALL", "* SORT 2 1\r\n")
	p.want("UID THREAD ORDEREDSUBJECT UTF-8 ALL", "* THREAD (3)(2)\r\n")
	p.want("THREAD ORDEREDSUBJECT UTF-8 ALL", "* THREAD (2)(1)\r\n")
	b.denied.Store(true)
	p.want("UID SORT (FROM) UTF-8 ALL", "z0 NO")
	p.want("THREAD REFERENCES UTF-8 ALL", "z0 NO")
}

func TestOrderCharsetAndSyntax(t *testing.T) {
	message := func(s string) string { return "Subject: " + s + "\r\n\r\nHi\r\n" }
	p := connect(t, message(mime.QEncoding.Encode("utf-8", "Київ")), message("Киі\u0308в"), message("=?x-unknown?Q?Abc?="), message("Z"))
	p.want("SELECT INBOX", "4 EXISTS")
	p.want(`UID SORT (SUBJECT) UTF-8 SUBJECT "КИЇВ"`, "* SORT 1 2\r\n")
	p.want(`THREAD ORDEREDSUBJECT UTF-8 SUBJECT "Київ"`, "* THREAD (1 2)\r\n")
	p.want("SORT (SUBJECT) UTF-8 ALL", "* SORT 4 1 2 3\r\n")
	p.want(`SEARCH CHARSET UTF-8 SUBJECT "КИЇВ"`, "* SEARCH 1 2\r\n")
	p.want(`UID SORT (FROM) US-ASCII SUBJECT "КИЇВ"`, "z0 BAD")
	for _, bad := range []string{"SORT", "SORT SIZE UTF-8 ALL", "SORT () UTF-8 ALL", "SORT (AGE) UTF-8 ALL", "SORT (REVERSE) UTF-8 ALL", "SORT (REVERSE REVERSE DATE) UTF-8 ALL", "SORT (DATE) UTF-8", "SORT (SIZE) UTF-8 ALL )", "SORT (DATE) () SEEN", "THREAD", "UID THREAD SUBJECT UTF-8 SEEN", "THREAD REFERENCES US-ASCII", "THREAD REFERENCES UTF-8 NOT"} {
		p.want(bad, "z0 BAD")
	}
	p.want("SORT (SUBJECT) Latin-1 ALL", "z0 NO [BADCHARSET")
	p.want("THREAD REFERENCES ASCII ALL", "z0 NO [BADCHARSET")
	p.want("UID THREAD REFERENCES UTF-8 SEEN", "* THREAD\r\n")
	p.want("UNSELECT", "z0 OK")
	p.want("ENABLE IMAP4rev2", "z0 OK")
	p.want("SELECT INBOX", "z0 OK")
	p.want("UID SORT (SIZE) UTF-8 ALL", "* SORT ")
	if strings.Contains((&session{}).capabilities(), " SORT") {
		t.Fatal("SORT enabled without subject extraction")
	}
	if e := (&session{store: fixture(), selected: &View{}}).dispatch(t.Context(), "THREAD", nil); !errors.Is(e, ErrSyntax) {
		t.Fatal(e)
	}
}

func msgHeader(id, refs, reply, subject string, minute int) string {
	return fmt.Sprintf("Date: Mon, 21 Dec 2026 12:%02d:00 +0000\r\nMessage-ID: %s\r\nReferences: %s\r\nIn-Reply-To: %s\r\nSubject: %s\r\n\r\nhello", minute, id, refs, reply, subject)
}

func TestReferences(t *testing.T) {
	m := func(id, refs, subject string, minute int) string {
		return msgHeader("<"+id+"@t>", refs, "", subject, minute)
	}
	tests := []struct {
		name, want string
		raw        []string
	}{
		{"simple", "(1 2 3)", []string{m("a", "", "A", 2), m("b", "<a@t>", "B", 3), m("c", "<a@t> <b@t>", "C", 4)}},
		{"siblings", "(1 (3)(2 4))", []string{m("a", "", "a", 0), m("b", "<a@t>", "B", 8), m("c", "<a@t>", "C", 5), m("d", "<b@t>", "D", 9)}},
		{"quoted", "(2 1)", []string{m("B", `<"A"@t>`, "x", 9), m("A", "", "y", 7)}},
		{"case sensitive", "(1)(2)", []string{m("A", "", "x", 1), m("b", "<a@t>", "y", 2)}},
		{"missing parent", "((2)(1))", []string{m("b", "<X@t>", "Y", 9), m("a", "<X@t>", "Z", 6)}},
		{"missing chain", "(2 1)", []string{m("b", "<A@t> <x@t> <y@t>", "Y", 9), m("A", "", "Z", 6)}},
		{"duplicate", "(1 3)(2)", []string{m("a", "", "A", 1), m("a", "", "B", 2), m("c", "<a@t>", "C", 3)}},
		{"no IDs", "(1)(2)", []string{msgHeader("", "", "", "", 1), msgHeader("bad", "", "", "", 2)}},
		{"cycle", "(2 1)", []string{m("a", "<b@t>", "a", 1), m("b", "<a@t>", "b", 2)}},
		{"loop", "(1)", []string{m("a", "<a@t>", "a", 1)}},
		{"fallback", "(2 1)(3)", []string{msgHeader("<a@t>", "bad <missing>", "(skip <c@t>) <b@t> <c@t>", "A", 3), m("b", "", "B", 1), m("c", "", "C", 4)}},
		{"reply first", "(2 (1)(3))", []string{m("a", "", "Re: Dog", 1), m("b", "", "dog", 2), m("c", "", "Fwd: DOG", 3)}},
		{"two originals", "((2)(1)(3))", []string{m("a", "", "dog", 2), m("b", "", "dog", 1), m("c", "", "Re: dog", 3)}},
		{"combine dummy roots", "((2)(1)(4)(3)(5))", []string{m("a", "<x@t>", "z", 2), m("b", "<x@t>", "z", 1), m("c", "<y@t>", "Z", 4), m("d", "<y@t>", "Z", 3), m("e", "", "z", 5)}},
		{"recover parent", "(1)(3 2)", []string{m("a", "", "x", 1), m("c", "<a@t> <b@t>", "y", 2), m("b", "<c@t>", "z", 3)}},
		{"preserve known link", "(1 2 4)(3)", []string{m("a", "", "A", 1), m("b", "<a@t>", "B", 2), m("c", "", "C", 3), m("d", "<c@t> <b@t>", "D", 4)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := connect(t, tc.raw...)
			p.want("SELECT INBOX", "z0 OK")
			p.want("UID THREAD REFERENCES UTF-8 ALL", "* THREAD "+tc.want+"\r\n")
		})
	}
	p := connect(t, m("a", "", "First", 4), m("b", "", "Re: First", 7), m("c", "", "Re: First", 3), m("d", "", "Other", 4))
	p.want("SELECT INBOX", "z0 OK")
	p.want("THREAD ORDEREDSUBJECT US-ASCII ALL", "* THREAD (3 (1)(2))(4)\r\n")
}

func TestOrderBounds(t *testing.T) {
	if sentTime("21 Dec 2026 21:30:00 invalid", time.Time{}) != time.Date(2026, 12, 21, 21, 30, 0, 0, time.UTC).Unix() {
		t.Fatal("invalid timezone")
	}
	if sentTime("21 Dec 2026 bad", time.Time{}) != time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC).Unix() {
		t.Fatal("invalid clock")
	}
	if sentTime("bad", time.Unix(41, 0)) != 41 {
		t.Fatal("internal date")
	}
	f := threadForest{index: map[string]*threadNode{}, remaining: orderBudget, checks: 10}
	if e := f.link(&threadNode{}, textproto.MIMEHeader{"References": {strings.Repeat("<a@b>", 2049)}}); !errors.Is(e, ErrLimit) {
		t.Fatal("long reference chain", e)
	}
	f.remaining = 1
	if e := f.link(&threadNode{}, textproto.MIMEHeader{"References": {"<a@b>"}}); !errors.Is(e, ErrLimit) {
		t.Fatal("allocation budget", e)
	}
	f.checks = 0
	if e := f.parent(&threadNode{count: 1}, &threadNode{}); !errors.Is(e, ErrLimit) {
		t.Fatal("link budget", e)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if e := (&session{selected: &View{Entries: []Entry{{UID: 1}}}}).visit(ctx, []token{{kind: atom, value: "ALL"}}, true, nil); !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
}

func FuzzThreadForest(f *testing.F) {
	f.Add([]byte{1, 2, 3, 0, 1, 0, 2, 0, 4})
	f.Add([]byte{0, 0, 1, 3, 1, 1})
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > 256 {
			t.Skip()
		}
		forest := threadForest{index: map[string]*threadNode{}, remaining: orderBudget, checks: 8 << 20}
		for i, d := range b {
			name := strconv.Itoa(i) + "@t"
			n := forest.index[name]
			if n == nil {
				n = &threadNode{}
				forest.index[name] = n
			}
			n.id, n.sent = uint32(i+1), int64(d%11)
			if d%3 != 0 {
				n.subject = string('a' + d%5)
			}
			n.reply = d%2 != 0
			refs := fmt.Sprintf("<%d@t> <%d@t>", d, d%19)
			if err := forest.link(n, textproto.MIMEHeader{"References": {refs}}); err != nil {
				t.Fatal(err)
			}
			forest.messages = append(forest.messages, n)
		}
		v := formatThreads(forest.byReferences())
		ids := strings.Fields(strings.NewReplacer("(", " ", ")", " ").Replace(v))
		if len(ids) != len(b) || strings.Count(v, "(") != strings.Count(v, ")") {
			t.Fatal(v)
		}
		slices.Sort(ids)
		if len(slices.Compact(ids)) != len(ids) {
			t.Fatal("duplicate", v)
		}
	})
}

func FuzzStreamComparison(f *testing.F) {
	f.Add("Київ", "і\u0308в")
	f.Add("text\xff", "Text")
	f.Fuzz(func(t *testing.T, s, needle string) {
		if len(s) > 8192 || len(needle) > 64 || !utf8.ValidString(needle) {
			t.Skip()
		}
		got := newNeedle(needle).stream(func() io.Reader { return iotest.OneByteReader(strings.NewReader(s)) }, "UTF-8")
		want := strings.Contains(s, needle)
		if utf8.ValidString(s) {
			want = strings.Contains(UnicodeCasemap(s), UnicodeCasemap(needle))
		}
		if got != want {
			t.Fatal(got, want)
		}
	})
}

func TestLongChain(t *testing.T) {
	const size = 25000
	f := threadForest{index: map[string]*threadNode{}, remaining: orderBudget, checks: 8 << 20}
	for i := 1; i <= size; i++ {
		n := &threadNode{id: uint32(i)}
		if i > 1 {
			if err := f.parent(n, f.messages[i-2]); err != nil {
				t.Fatal(err)
			}
		}
		f.messages = append(f.messages, n)
	}
	result := formatThreads(f.byReferences())
	if !strings.HasPrefix(result, "(1 2 3 ") || !strings.HasSuffix(result, " 24999 25000)") || strings.Count(result, " ") != size-1 {
		t.Fatal("incorrect long chain")
	}
}

func BenchmarkOrderedView(b *testing.B) {
	entries := make([]Entry, 100000)
	for i := range entries {
		entries[i] = Entry{UID: uint32(i + 5), Date: time.Unix(int64(i), 0), Size: int64(i * 193 % 32767)}
	}
	s := session{selected: &View{Entries: entries}}
	plan := sortPlan{terms: []criterion{{key: "SIZE"}, {key: "ARRIVAL", reverse: true}}}
	args := []token{{kind: atom, value: "ALL"}}
	b.ReportAllocs()
	for b.Loop() {
		rows, err := s.sorted(b.Context(), plan, args, false)
		if err != nil || len(rows) != len(entries) {
			b.Fatal(err)
		}
	}
}
