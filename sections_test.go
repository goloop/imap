package imap

import (
	"bufio"
	"bytes"
	"io"
	"strings"
	"testing"
)

const plain = "From: A <a@example.com>\r\nSubject: Update\r\n\tfor Tuesday\r\nMessage-ID: <1@test>\r\nTo: b@example.com\r\n\r\nLine one\r\nLine two\r\n"
const multipart = "Content-Type: multipart/mixed; boundary=\"Z\"\r\nSubject: nested\r\n\r\nPreamble\r\n--Z\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n0J/RgNC40LLRltGC\r\n--Z\r\nContent-Type: message/rfc822\r\n\r\n" + plain + "\r\n--Z\r\nContent-Type: application/octet-stream; name=code.bin\r\nContent-Disposition: attachment; filename=code.bin\r\nContent-Transfer-Encoding: base64\r\n\r\nQUJDRA==\r\n--Z--\r\n"

func TestMIME(t *testing.T) {
	p, e := (&indexer{ctx: t.Context()}).parse(data([]byte(multipart)), 0)
	if e != nil {
		t.Fatal(e)
	}
	if !containsText(p, "привіт", false) || !containsText(p, "line two", false) || containsText(p, "abc", false) {
		t.Fatal("decoded text search")
	}
	for section, want := range map[string]string{
		"1": "0J/RgNC40LLRltGC", "2": plain, "3": "QUJDRA==",
		"2.TEXT": "Line one\r\nLine two\r\n", "2.MIME": "Content-Type: message/rfc822\r\n\r\n",
		"2.1":                              "Line one\r\nLine two\r\n",
		"2.HEADER.FIELDS (SUBJECT FROM)":   "From: A <a@example.com>\r\nSubject: Update\r\n\tfor Tuesday\r\n\r\n",
		"2.HEADER.FIELDS.NOT (TO SUBJECT)": "From: A <a@example.com>\r\nMessage-ID: <1@test>\r\n\r\n",
		"3.MIME":                           "Content-Type: application/octet-stream; name=code.bin\r\nContent-Disposition: attachment; filename=code.bin\r\nContent-Transfer-Encoding: base64\r\n\r\n",
	} {
		spec, err := parseSection(section)
		if err != nil {
			t.Fatal(section, err)
		}
		segment, ok := spec.resolve(p)
		if !ok {
			t.Fatal(section)
		}
		got, err := io.ReadAll(segment.reader())
		if err != nil || string(got) != want {
			t.Errorf("%s: %q want %q", section, got, want)
		}
	}
	full := p.structure(true, false)
	if !strings.Contains(full, `"FILENAME" "code.bin"`) || !strings.Contains(full, `"MESSAGE" "RFC822"`) || strings.ContainsAny(full, "\r\n") {
		t.Fatal(full)
	}
	if strings.Contains(p.structure(false, false), "FILENAME") {
		t.Fatal("unexpected extension")
	}
	a, err := parseAttribute("BODY.PEEK[3]<2.4>")
	if err != nil || !a.peek || a.label != "BODY[3]<2>" || a.offset != 2 || a.count != 4 {
		t.Fatal(a, err)
	}
	v, _ := a.section.resolve(p)
	chunk, _ := io.ReadAll(v.sub(2, 6).reader())
	if string(chunk) != "JDRA" {
		t.Error(string(chunk))
	}
	if v.sub(2048, 2052).size != 0 {
		t.Fatal("past end")
	}
}

func TestLongBodyLine(t *testing.T) {
	src := strings.Replace(multipart, "QUJDRA==", strings.Repeat("A", 2<<20), 1)
	p, e := (&indexer{ctx: t.Context()}).parse(data([]byte(src)), 0)
	if e != nil || p.parts[2].payload.size != 2<<20 {
		t.Fatal(e)
	}
}

func TestNames(t *testing.T) {
	for decoded, encoded := range map[string]string{
		"Inbox & More":       "Inbox &- More",
		"~peter/mail/台北/日本語": "~peter/mail/&U,BTFw-/&ZeVnLIqe-",
		"Вхідні":             "&BBIERQRWBDQEPQRW-",
	} {
		if encoded != EncodeMailbox(decoded) {
			t.Errorf("%q got %s", decoded, EncodeMailbox(decoded))
		}
		back, e := DecodeMailbox(EncodeMailbox(decoded))
		if e != nil || back != decoded {
			t.Error(e, back)
		}
	}
	for _, bad := range []string{"&", "&A-", "&AGE-", "&2AA-", "&ADA-&ADA-", "&AAAA-", "x\n"} {
		if _, e := DecodeMailbox(bad); e == nil {
			t.Error("invalid name", bad)
		}
	}
	if !matchPath("Accounts/%/INBOX", "Accounts/x/INBOX") || matchPath("%", "A/B") || !matchPath("A*/B", "A/С/B") {
		t.Fatal("wildcards")
	}
}

func TestRanges(t *testing.T) {
	set, e := numbers("4294967295:2,3:*,5:7,1", 93, false)
	if e != nil || !set.includes(1) || !set.includes(1000) || set.includes(0) || len(set) > 2 {
		t.Fatal(set, e)
	}
	if _, e = numbers("1:101", 100, true); e == nil {
		t.Error("past last sequence")
	}
	if compact([]uint32{1, 2, 3, 5, 7, 8}) != "1:3,5,7:8" {
		t.Error("range compaction")
	}
	for _, value := range []string{"", ":4", "5:", ",6", "-1", "0", "1,,3", "4294967296"} {
		if _, err := numbers(value, 2, false); err == nil {
			t.Error(value)
		}
	}
}

func FuzzWire(f *testing.F) {
	for _, s := range []string{"A LOGIN name 123", "C UID FETCH 1:* (UID BODY.PEEK[HEADER.FIELDS (TO FROM)]<1.200>)", "A APPEND foo {12}", "a SEARCH (OR FROM b TO c)", "A list \"\" %"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, value string) {
		if len(value) > 8192 {
			return
		}
		args, e := tokens(value, nil)
		if e == nil {
			attributes(args, true)
			q := query{rest: args, view: &View{}}
			q.and(0)
		}
		wireLine(bufio.NewReader(bytes.NewBufferString(value)))
		numbers(value, 123, false)
		parseSection(value)
		if back, e := DecodeMailbox(value); e == nil && EncodeMailbox(back) != value {
			t.Fatal("non-canonical mailbox")
		}
	})
}

func FuzzSections(f *testing.F) {
	f.Add([]byte(multipart))
	f.Add([]byte(plain))
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > 1<<20 {
			return
		}
		p, e := (&indexer{ctx: t.Context()}).parse(data(b), 0)
		if e == nil {
			if strings.ContainsAny(p.structure(true, false), "\n\r\x00") {
				t.Fatal("unsafe line")
			}
		}
	})
}
