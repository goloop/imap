package imap

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// Exercise the real framing, including possibly binary literals. A tag
// inside a literal is data, not the end of the command.
type peer struct {
	t    *testing.T
	conn net.Conn
	in   *bufio.Reader
	b    *backend
}

func connect(t *testing.T, messages ...string) *peer {
	t.Helper()
	return connectBackend(t, func(b *backend) Store { return b }, messages...)
}

func connectBackend(t *testing.T, wrap func(*backend) Store, messages ...string) *peer {
	t.Helper()
	addr, opts, b := serveBackend(t, wrap)
	for _, raw := range messages {
		if _, e := b.Append(t.Context(), "INBOX", Delivery{Body: strings.NewReader(raw), Size: int64(len(raw)), Date: time.Now()}); e != nil {
			t.Fatal(e)
		}
	}
	conn, err := tls.Dial("tcp", addr, opts.TLSConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	p := &peer{t, conn, bufio.NewReader(conn), b}
	if v, e := p.in.ReadString('\n'); e != nil || !strings.HasPrefix(v, "* OK ") {
		t.Fatal(v, e)
	}
	p.want("LOGIN user pass", "z0 OK")
	return p
}

func (p *peer) want(command string, parts ...string) string {
	p.t.Helper()
	if _, e := fmt.Fprintf(p.conn, "z0 %s\r\n", command); e != nil {
		p.t.Fatal(e)
	}
	var all strings.Builder
	for {
		line, e := p.in.ReadString('\n')
		if e != nil {
			p.t.Fatal(e, all.String())
		}
		all.WriteString(line)
		if strings.HasPrefix(line, "z0 ") {
			break
		}
		if strings.HasPrefix(line, "+") {
			p.t.Fatal("unexpected continuation", command)
		}
		if _, n, _, ok := marker(strings.TrimSuffix(line, "\r\n")); ok {
			if _, e = io.CopyN(&all, p.in, n); e != nil {
				p.t.Fatal(e)
			}
		}
		if all.Len() > 1<<20 {
			p.t.Fatal("excessive response")
		}
	}
	reply := all.String()
	for _, part := range parts {
		if !strings.Contains(reply, part) {
			p.t.Fatalf("command %q: wanted %q, received %q", command, part, reply)
		}
	}
	return reply
}

func TestExtendedSearch(t *testing.T) {
	p := connect(t, plain, plain, plain, plain, plain)
	p.want("CAPABILITY", "ESEARCH", "SEARCHRES")
	p.want("SELECT INBOX", "5 EXISTS")
	p.want("UID FETCH $ UID", "z0 OK")
	p.want("SEARCH RETURN () ALL", "* ESEARCH (TAG \"z0\") ALL 1:5\r\n", "z0 OK")
	p.want("UID SEARCH RETURN (MIN MAX ALL COUNT) NOT UID 2:3", "* ESEARCH (TAG \"z0\") UID MIN 1 MAX 5 ALL 1,4:5 COUNT 3\r\n")
	p.want("UID SEARCH RETURN (MAX MIN COUNT) DELETED", "* ESEARCH (TAG \"z0\") UID COUNT 0\r\n")
	p.want("SEARCH RETURN (SAVE MIN MAX) ALL", "MIN 1 MAX 5")
	p.want("SEARCH UID $", "* SEARCH 1 5\r\n")
	p.want("UID SEARCH RETURN (SAVE BOGUS) SEEN", "z0 BAD")
	p.want("SEARCH RETURN (SAVE) UID 0", "z0 BAD")
	p.want("SEARCH OR $ 3", "* SEARCH 1 3 5\r\n")
	p.want("SEARCH RETURN (MIN COUNT SAVE) UID 2:*", "MIN 2 COUNT 4")
	p.want("UID STORE 1:2 +FLAGS (\\Deleted)", "z0 OK")
	p.want("UID EXPUNGE $", "* 2 EXPUNGE")
	p.want("SEARCH $", "* SEARCH 2 3 4\r\n")
	p.want("UID SEARCH UID $", "* SEARCH 3 4 5\r\n")
	p.want("SEARCH RETURN (SAVE MAX) NOT DELETED", "MAX 4")
	p.want("UID FETCH $ UID", "* 4 FETCH (UID 5)")
	p.want("UID SEARCH RETURN (SAVE MIN) NOT DELETED", "MIN 3")
	p.want("FETCH $ UID", "* 2 FETCH (UID 3)")
	p.want("UID SEARCH RETURN (SAVE) CHARSET unknown ALL", "z0 NO [BADCHARSET")
	p.want("SEARCH $", "* SEARCH\r\n")
	if s := p.want("SEARCH RETURN (SAVE) ALL", "z0 OK"); strings.Contains(s, "* ") {
		t.Fatal("SAVE alone must suppress response")
	}
	p.want("UID SEARCH RETURN (COUNT) $", "UID COUNT 4")
	p.want("UID SEARCH RETURN (COUNT) LARGER 4294967298", "UID COUNT 0")
	p.want("UID SEARCH RETURN (COUNT) SMALLER 9223372036854775807", "UID COUNT 4")
	p.want("UID SEARCH RETURN (SAVE) SMALLER 9223372036854775808", "z0 BAD")
	p.want("UID SEARCH RETURN (ALL) UID $", "UID ALL 1,3:5")
	p.want("SEARCH RETURN (SAVE ALL) NOT ALL", "* ESEARCH (TAG \"z0\")\r\n")
	p.want("SEARCH RETURN (COUNT) $", "COUNT 0")
	p.want("SEARCH RETURN (SAVE) ALL", "z0 OK")
	// Delivery and expunge by a different session must not change which
	// surviving messages are selected by the saved set.
	if err := p.b.Expunge(t.Context(), "INBOX", []uint32{1}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.b.Append(t.Context(), "INBOX", Delivery{Body: strings.NewReader(plain), Size: int64(len(plain)), Date: time.Now()}); err != nil {
		t.Fatal(err)
	}
	p.want("UID SEARCH RETURN (COUNT ALL) $", "* 1 EXPUNGE", "UID ALL 3:5 COUNT 3")
	p.want("EXAMINE INBOX", "z0 OK")
	p.want("UID SEARCH $", "* SEARCH\r\n")
}

func TestExtendedList(t *testing.T) {
	p := connect(t, plain, plain)
	p.want("CAPABILITY", "LIST-EXTENDED", "LIST-STATUS", "CHILDREN", "STATUS=SIZE")
	p.want("SELECT INBOX", "z0 OK")
	p.want("STORE 1 +FLAGS (\\Seen \\Deleted)", "z0 OK")
	p.want("STATUS INBOX (MESSAGES UNSEEN DELETED SIZE)", fmt.Sprintf("MESSAGES 2 UNSEEN 1 DELETED 1 SIZE %d", 2*len(plain)))
	p.want(`LIST (SUBSCRIBED RECURSIVEMATCH) "" "%" RETURN (CHILDREN STATUS (DELETED UNSEEN))`,
		`(\NonExistent \HasChildren) "/" "Accounts" (CHILDINFO ("SUBSCRIBED"))`,
		"INBOX\"\r\n* STATUS \"INBOX\" (DELETED 1 UNSEEN 1)", "z0 OK")
	p.want(`LIST (SPECIAL-USE RECURSIVEMATCH) "" "Accounts/%"`, `"Accounts/team" (CHILDINFO ("SPECIAL-USE"))`)
	if s := p.want(`LIST (SUBSCRIBED RECURSIVEMATCH) "" ("Accounts/te*" "Accounts/*" "INBOX") RETURN (SUBSCRIBED)`, "z0 OK", `\Subscribed`); strings.Contains(s, "CHILDINFO") || strings.Count(s, `"Accounts/team/Archive"`) != 1 {
		t.Fatal(s)
	}
	p.want(`LIST (RECURSIVEMATCH) "" "*"`, "z0 BAD")
	p.want(`LIST (REMOTE RECURSIVEMATCH) "" "*"`, "z0 BAD")
	p.want(`LIST "" "missing" RETURN (STATUS (NOTKNOWN))`, "z0 BAD")
	p.want(`LIST "" "missing" RETURN (STATUS ())`, "z0 BAD")
	p.want(`LIST "" "*" RETURN (STATUS (MESSAGES) STATUS (SIZE))`, "z0 BAD")
	p.want(`LSUB "" "%"`, `(\Noselect \HasChildren) "/" "Accounts"`)
	p.want("UNSUBSCRIBE Accounts/team/Archive", "z0 OK")
	if s := p.want(`LIST (SUBSCRIBED RECURSIVEMATCH) "" "%"`, "z0 OK"); strings.Contains(s, "Accounts") {
		t.Fatal(s)
	}
	if s := p.want(`LSUB "" "%"`, "z0 OK"); strings.Contains(s, "Accounts") {
		t.Fatal(s)
	}
	p.want("EXPUNGE", "* 1 EXPUNGE")
	p.want("STATUS INBOX (MESSAGES DELETED)", "MESSAGES 1 DELETED 0")
}
