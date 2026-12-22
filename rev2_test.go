package imap

import (
	"fmt"
	"strings"
	"testing"
)

const utf8Mail = "From: Лист <відділ@example.org>\r\nSubject: Зустріч\r\n\r\nТекст\r\n"

func TestLegacyAndEnabled(t *testing.T) {
	p := connect(t, utf8Mail)
	p.want("CAPABILITY", "IMAP4rev1", "IMAP4rev2", "UTF8=ACCEPT")
	p.want("SELECT INBOX", "* 0 RECENT", "* OK [UNSEEN 1]")
	p.want("UID SEARCH ALL", "* SEARCH 1")
	p.want(`SEARCH CHARSET UTF-8 TEXT "Текст"`, "* SEARCH 1")
	p.want(`UID SEARCH CHARSET UTF-8 SUBJECT "Зустріч"`, "* SEARCH 1")
	p.want(`UID SEARCH CHARSET US-ASCII SUBJECT "Зустріч"`, "z0 BAD")
	p.want(`SEARCH TEXT "Текст"`, "z0 BAD")
	if data := p.want("FETCH 1 ENVELOPE", "=?utf-8?"); !ascii(data) {
		t.Fatal(data)
	}
	p.want("FETCH 1 BODY.PEEK[]", utf8Mail)
	p.want("ENABLE IMAP4rev2", "z0 BAD")
	p.want("UNSELECT", "z0 OK")
	p.want(fmt.Sprintf("APPEND INBOX {%d+}\r\n%s", len(utf8Mail), utf8Mail), "z0 NO")
	nested := "Content-Type: message/global\r\n\r\n" + utf8Mail
	p.want(fmt.Sprintf("APPEND INBOX {%d+}\r\n%s", len(nested), nested), "z0 NO")
	p.want(`LIST "" "Вхідні"`, "z0 BAD")
	p.want("ENABLE SOMETHING-UNKNOWN", "* ENABLED\r\n")
	p.want("ENABLE UTF8=ACCEPT", "* ENABLED UTF8=ACCEPT")
	p.want(`LIST "" "*"`, `"Вхідні & news"`)
	p.want(fmt.Sprintf("APPEND INBOX UTF8 (~{%d+}\r\n%s)", len(utf8Mail), utf8Mail), "z0 OK [APPENDUID 11 2]")
	p.want("SELECT INBOX", "* 2 EXISTS")
	p.want("SEARCH CHARSET UTF-8 ALL", "z0 BAD")
	p.want("UID SEARCH SUBJECT \"зустріч\"", "* SEARCH 1 2")
	p.want("FETCH 1 ENVELOPE", `"відділ" "example.org"`, "Зустріч")
}

func TestIMAP4rev2(t *testing.T) {
	legacyText := "From: Someone <a@example.org>\r\nContent-Type: text/plain; charset=windows-1251\r\nContent-Transfer-Encoding: base64\r\nSubject: =?windows-1251?B?0LP36uA=?=\r\n\r\n0LP36uA=\r\n"
	p := connect(t, legacyText)
	p.want("ENABLE unknown IMAP4rev2 IMAP4REV2", "* ENABLED IMAP4rev2\r\n")
	p.want(`LIST "" "%"`, `"Вхідні & news"`)
	p.want(fmt.Sprintf("APPEND INBOX {%d+}\r\n%s", len(utf8Mail), utf8Mail), "z0 OK [APPENDUID 11 2]")
	selected := p.want("SELECT inbox", "* LIST", `\Subscribed`, `"INBOX" (OLDNAME ("inbox"))`, "* 2 EXISTS", "UIDVALIDITY 11")
	if strings.Contains(selected, "RECENT") || strings.Contains(selected, "UNSEEN") {
		t.Fatal(selected)
	}
	p.want("UID SEARCH ALL", "* ESEARCH (TAG \"z0\") UID ALL 1:2\r\n")
	p.want(`SEARCH CHARSET UTF-8 BODY "РІЧКА" SUBJECT "річка"`, "* ESEARCH (TAG \"z0\") ALL 1\r\n")
	p.want(`SEARCH RETURN (ALL COUNT SAVE) SUBJECT "зустріч"`, "ALL 2 COUNT 1")
	p.want(`UID FETCH $ (ENVELOPE BINARY.SIZE[1])`, `"відділ" "example.org"`, "BINARY.SIZE[1] 12")
	p.want(`EXAMINE "Вхідні & news"`, "* OK [CLOSED]", "* LIST", `"Вхідні & news"`, "z0 OK [READ-ONLY]")
	p.want("UID SEARCH RETURN (COUNT) UID $", "COUNT 0")
	p.want("SELECT Missing", "* OK [CLOSED]", "z0 NO")
	p.want("UID SEARCH ALL", "z0 BAD")
	p.want("SELECT INBOX", "z0 OK")
	for _, bad := range []string{"STATUS INBOX (RECENT)", "UID SEARCH OLD", "CHECK", "LSUB \"\" *", "FETCH 1 RFC822.TEXT", "SEARCH TEXT \"\xff\""} {
		p.want(bad, "z0 BAD")
	}
	p.want("UID SEARCH CHARSET koi8-r ALL", "z0 NO [BADCHARSET")
}

func TestMailboxUnicode(t *testing.T) {
	for _, name := range []string{"Invoices/2025", "Їжа", "INBOX"} {
		if !ValidMailboxName(name) {
			t.Fatal(name)
		}
	}
	for _, name := range []string{"", "a//b", "/foo", "a\x00", "f\xff", "І\u0308жа", "\uFEFFb", "b\u0082", "test\u2028", "test\u2029", "\u0378"} {
		if ValidMailboxName(name) {
			t.Fatal(name)
		}
	}
	p := connect(t)
	p.want("ENABLE IMAP4rev2 UTF8=ACCEPT", "* ENABLED IMAP4rev2 UTF8=ACCEPT")
	for _, name := range []string{"І\u0308жа", "\uFEFFb", "b\u0082", "test\u2028", "test\u2029", "\u0378"} {
		p.want("CREATE "+quoted(name), "z0 BAD")
	}
}
