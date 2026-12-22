package imap

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

func TestExchange(t *testing.T) {
	addr, opts, b := serveTest(t)
	ctx := t.Context()
	for _, v := range []string{plain, multipart, plain} {
		_, err := b.Append(ctx, "INBOX", Delivery{Body: strings.NewReader(v), Size: int64(len(v)), Date: time.Date(2026, time.December, 5, 10, 0, 0, 0, time.UTC)})
		if err != nil {
			t.Fatal(err)
		}
	}
	conn, err := tls.Dial("tcp", addr, opts.TLSConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	r := bufio.NewReader(conn)
	line := func() string {
		t.Helper()
		s, e := r.ReadString('\n')
		if e != nil {
			t.Fatal(e)
		}
		return strings.TrimSuffix(s, "\r\n")
	}
	issue := func(v string) {
		t.Helper()
		if _, e := fmt.Fprintf(conn, "%s\r\n", v); e != nil {
			t.Fatal(e)
		}
	}
	untilTag := func() string {
		t.Helper()
		var all string
		for {
			x := line()
			all += x + "\n"
			if strings.HasPrefix(x, "A ") {
				return all
			}
			if strings.HasPrefix(x, "+") {
				t.Fatal("unexpected continuation")
			}
		}
	}
	expect := func(cmd string, wants ...string) {
		t.Helper()
		issue("A " + cmd)
		got := untilTag()
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Fatal(cmd, want, got)
			}
		}
	}
	if !strings.Contains(line(), "AUTH=PLAIN") {
		t.Fatal("capabilities")
	}
	expect("SELECT inbox", "A NO")
	expect("CAPABILITY", "IMAP4rev1", "A OK")
	expect("ID NIL", "* ID NIL")
	issue("A AUTHENTICATE PLAIN")
	if !strings.HasPrefix(line(), "+") {
		t.Fatal("no AUTH continuation")
	}
	issue(base64.StdEncoding.EncodeToString([]byte("\x00user\x00pass")))
	if !strings.HasPrefix(line(), "A OK") {
		t.Fatal("AUTH")
	}
	expect("NAMESPACE", `* NAMESPACE (("" "/")) NIL NIL`)
	expect("ENABLE UTF8=ACCEPT", "* ENABLED UTF8=ACCEPT")
	expect(`LIST "" "%" RETURN (CHILDREN STATUS (MESSAGES UIDNEXT))`, "Вхідні & news", `\Noselect`, "UIDNEXT 4")
	expect(`LIST (SPECIAL-USE) "" "*"`, `\Archive`)
	expect(`UNSUBSCRIBE "Вхідні & news"`, "A OK")
	expect(`SUBSCRIBE "Вхідні & news"`, "A OK")
	expect(`STATUS "INBOX" (UIDVALIDITY MESSAGES UNSEEN RECENT)`, "UIDVALIDITY 11 MESSAGES 3 UNSEEN 3 RECENT 0")
	expect("SELECT inbox", "* 3 EXISTS", "[UIDVALIDITY 11]", "[READ-WRITE]")
	expect(`UID SEARCH OR (FROM "a@example.com" UNSEEN) (HEADER Subject nested BODY "Привіт")`, "* SEARCH 1 2 3")
	expect("SEARCH SINCE 5-Dec-2026 NOT UID 1:2 SMALLER 10000", "* SEARCH 3")
	expect("UID FETCH 2 (BODY.PEEK[3]<2.4> FLAGS BODYSTRUCTURE)", "BODY[3]<2> {4}\nJDRA", "FLAGS ()", "code.bin")
	expect("UID FETCH 1 (BODY[HEADER.FIELDS (FROM SUBJECT)] RFC822.SIZE)", "Subject: Update", `FLAGS (\Seen)`)
	expect("UID SEARCH SEEN", "* SEARCH 1\n")
	expect("UID FETCH 1 (ENVELOPE INTERNALDATE BODY.PEEK[8])", "ENVELOPE (", `"a" "example.com"`, "BODY[8] NIL")
	expect("FETCH 0:* ALL", "A BAD")
	expect("UID STORE 2 +FLAGS ($test)", "UID 2 FLAGS ($test)")
	expect("UID SEARCH KEYWORD $test", "* SEARCH 2\n")
	expect("UID STORE 2 -FLAGS.SILENT (\\Seen)", "A OK")
	expect("UID COPY 1:3 Accounts/team/Archive", "[COPYUID 13 1:3 1:3]")
	expect("UID MOVE 2:3 Accounts/team/Archive", "[COPYUID 13 2:3 4:5]", "* 3 EXPUNGE\n* 2 EXPUNGE")
	expect("UID SEARCH ALL", "* SEARCH 1\n")
	issue("A IDLE")
	if !strings.HasPrefix(line(), "+") {
		t.Fatal("no IDLE continuation")
	}
	if _, e := b.StoreFlags(ctx, "INBOX", []uint32{1}, Update{Mode: Add, Flags: Flagged}); e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(line(), `\Flagged`) {
		t.Fatal("flag update")
	}
	if _, e := b.Append(ctx, "INBOX", Delivery{Body: strings.NewReader(plain), Size: int64(len(plain)), Date: time.Now()}); e != nil {
		t.Fatal(e)
	}
	if line() != "* 2 EXISTS" {
		t.Fatal("new mail")
	}
	issue("DONE")
	if !strings.HasPrefix(line(), "A OK") {
		t.Fatal("end idle")
	}
	// EXPUNGE must not be sent during a sequence-number FETCH. Until
	// notified, the previous sequence 2 must still refer to UID 4.
	_, _ = b.StoreFlags(ctx, "INBOX", []uint32{1}, Update{Mode: Add, Flags: Deleted})
	_ = b.Expunge(ctx, "INBOX", []uint32{1})
	expect("FETCH 2 (UID FLAGS)", "* 2 FETCH (UID 4 FLAGS ())")
	expect("NOOP", "* 1 EXPUNGE")
	expect("FETCH 1 (UID FLAGS)", "* 1 FETCH (UID 4 FLAGS ())")
	expect("APPEND INBOX (\\Draft) {"+fmt.Sprint(len(plain))+"+}\r\n"+plain, "[APPENDUID 11 5]")
	expect("UNSELECT", "A OK")
	expect("EXAMINE INBOX", "[READ-ONLY]")
	expect("FETCH 1 FAST", "RFC822.SIZE")
	expect("STORE 1 FLAGS (\\Flagged)", "A NO")
	expect("CLOSE", "A OK")
	expect("LOGOUT", "* BYE", "A OK")
}

func TestIdleCancellation(t *testing.T) {
	addr, cfg, _ := serveTest(t)
	ctx := t.Context()
	c, e := Dial(ctx, addr, cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	if e = c.Login(ctx, "user", "pass"); e != nil {
		t.Fatal(e)
	}
	if _, e = c.Select(ctx, "INBOX", false); e != nil {
		t.Fatal(e)
	}
	idle, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	other, e := Dial(ctx, addr, cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer other.Close()
	if e = other.Login(ctx, "user", "pass"); e != nil {
		t.Fatal(e)
	}
	written := make(chan error, 1)
	go func() {
		_, err := other.Append(ctx, "INBOX", Delivery{Body: strings.NewReader(multipart), Size: int64(len(multipart))})
		written <- err
	}()
	var got string
	if e = c.Idle(idle, func(line string) bool { got = line; return false }); e != nil {
		t.Fatal(e)
	}
	if e = <-written; e != nil || got != "* 1 EXISTS" {
		t.Fatal(got, e)
	}
	if e = c.Noop(ctx); e != nil {
		t.Fatal(e)
	}
	id, e := c.UIDs(ctx, 1)
	if e != nil {
		t.Fatal(e)
	}
	if e = c.Fetch(ctx, id, func(m Entry, r io.Reader) error { _, err := io.Copy(io.Discard, r); return err }); e != nil {
		t.Fatal(e)
	}
	stop()
	if e = c.Idle(idle, func(string) bool { return true }); e != context.Canceled {
		t.Error(e)
	}
}
