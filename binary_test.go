package imap

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"testing/iotest"
)

func TestBinaryFetch(t *testing.T) {
	encoded := "Content-Type: application/octet-stream\r\nContent-Transfer-Encoding: base64\r\n\r\n"
	nul := encoded + base64.StdEncoding.EncodeToString([]byte("hi\x00\r!\nend")) + "\r\n"
	unknown := strings.Replace(nul, "base64", "custom", 1)
	broken := encoded + "aA=!\r\n"
	text := "Content-Type: text/plain\r\nContent-Transfer-Encoding: base64\r\n\r\n" + base64.StdEncoding.EncodeToString([]byte("a\r\nb\rc\n")) + "\r\n"
	p := connect(t, multipart, nul, unknown, broken, text, strings.Replace(multipart, "message/rfc822", "message/global", 1))
	p.want("SELECT INBOX", "6 EXISTS")
	p.want("UID FETCH 1 (BINARY.SIZE[1] BINARY.PEEK[1] BINARY.PEEK[3]<1.2> BINARY.SIZE[3])",
		"BINARY.SIZE[1] 12 BINARY[1] {12}\r\nПривіт BINARY[3]<1> {2}\r\nBC BINARY.SIZE[3] 4", "z0 OK")
	p.want("FETCH 1 BINARY.PEEK[3]<1.9223372036854775807>", "BINARY[3]<1> {3}\r\nBCD")
	p.want("FETCH 1 BINARY.PEEK[3]<9223372036854775807.2>", "BINARY[3]<9223372036854775807> {0}\r\n")
	p.want("FETCH 1 BINARY.PEEK[2]", "BINARY[2] NIL")
	p.want("FETCH 1 BINARY[99]", "BINARY[99] NIL")
	p.want("FETCH 2 (BINARY.PEEK[1] BINARY.SIZE[1])", "BINARY[1] ~{9}\r\nhi\x00\r!\nend BINARY.SIZE[1] 9")
	p.want("FETCH 3 (BODY[] BINARY[1])", "z0 NO [UNKNOWN-CTE]")
	p.want("FETCH 3 BINARY.SIZE[1]", "z0 NO [UNKNOWN-CTE]")
	p.want("FETCH 4 BINARY[1]", "z0 NO")
	p.want("SEARCH SEEN", "* SEARCH\r\n")
	p.want("FETCH 5 (BINARY[1] BINARY.SIZE[1])", "BINARY[1] {9}\r\na\r\nb\r\nc\r\n BINARY.SIZE[1] 9 FLAGS (\\Seen)")
	p.want("FETCH 5 BINARY[]", "Content-Type: text/plain\r\n", "a\r\nb\r\nc\r\n")
	p.want("UID FETCH 6 (BODY.PEEK[2.HEADER] BINARY.PEEK[2.1])", "Subject: Update", "BINARY[2.1] {")
	p.want("SEARCH SEEN", "* SEARCH 5\r\n")
	for _, bad := range []string{"BINARY[TEXT]", "BINARY.PEEK[1.MIME]", "BINARY.SIZE[1]<0.4>", "BINARY[1]<1.0>", "BINARY[1]<9223372036854775808.1>", "BINARY.PEEK[1]<+1.4>", "BINARY.SIZE[0]"} {
		p.want("FETCH 1 "+bad, "z0 BAD")
	}
}

func TestBinaryTemporaryFile(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	root, e := (&indexer{ctx: ctx}).parse(data([]byte(multipart)), 0)
	if e != nil {
		t.Fatal(e)
	}
	b := new(binaryBatch)
	for _, arg := range []string{"BINARY.SIZE[3]", "BINARY[3]<0.2>", "BINARY.PEEK[3]<2.2>", "BINARY.SIZE[3]"} {
		a, e := parseAttribute(arg)
		if e != nil {
			t.Fatal(e)
		}
		if e = b.add(ctx, dir, root, a); e != nil {
			t.Fatal(e)
		}
		if b.file == nil && b.offset != 0 || b.offset > 4 {
			t.Fatal(b.offset)
		}
		if a.sizeOnly && b.offset == 0 && b.file != nil {
			t.Fatal("size request created a file")
		}
	}
	if b.offset != 4 {
		t.Fatal("duplicated data")
	}
	entries, e := os.ReadDir(dir)
	if e != nil || len(entries) != 1 {
		t.Fatal(entries, e)
	}
	b.close()
	if entries, e = os.ReadDir(dir); e != nil || len(entries) != 0 {
		t.Fatal("leaked temporary files", entries, e)
	}
}

func TestDecodedText(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var out bytes.Buffer
	in := "abc\r\ndef\nx\ry\r"
	n, nul, e := decodeTo(ctx, &out, iotest.OneByteReader(strings.NewReader(in)), true)
	if e != nil || nul || n != int64(out.Len()) || out.String() != "abc\r\ndef\r\nx\r\ny\r\n" {
		t.Fatal(out.String(), n, nul, e)
	}
	cancel()
	if _, _, e = decodeTo(ctx, io.Discard, strings.NewReader("hi"), false); !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
}

func FuzzDecodedLines(f *testing.F) {
	f.Add("abc\r\ndef\nx\ry\r")
	f.Add("\x00\n\r\n\r\r\n")
	f.Fuzz(func(t *testing.T, in string) {
		if len(in) > 32770 {
			t.Skip()
		}
		var buf bytes.Buffer
		n, nul, e := decodeTo(t.Context(), &buf, strings.NewReader(in), true)
		want := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(in)
		want = strings.ReplaceAll(want, "\n", "\r\n")
		if e != nil || n != int64(len(want)) || nul != strings.ContainsRune(in, 0) || buf.String() != want {
			t.Fatal(n, e)
		}
	})
}
