package imap

import (
	"context"
	"strings"
	"testing"
)

// A damaged header must not hide the fields that can still be read.
func TestDamagedHeaderKeepsReadableFields(t *testing.T) {
	for name, raw := range map[string]string{
		"no blank line":     "Subject: a\r\n b\r\nFrom: x@example.com\r\n",
		"no line end":       "Subject: a\r\n b\r\nFrom: x@example.com",
		"line without name": "Subject: a\r\n b\r\nbroken line\r\n more\r\nFrom: x@example.com\r\n\r\nbody",
		"mailbox separator": "From x@example.com Mon Jan 1\r\nSubject: a\r\n b\r\nFrom: x@example.com\r\n\r\nbody",
		"bad field name":    "Subject: a\r\n b\r\n\xffX: 1\r\nFrom: x@example.com\r\n\r\nbody",
		"leading space":     " lost\r\nSubject: a\r\n b\r\nFrom: x@example.com\r\n\r\nbody",
	} {
		t.Run(name, func(t *testing.T) {
			header, fields, err := readHeader(data([]byte(raw)))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(raw, string(header)) {
				t.Errorf("the raw header was changed: %q", header)
			}
			if len(fields) != 2 || fields.Get("Subject") != "a b" || fields.Get("From") != "x@example.com" {
				t.Errorf("fields = %v", fields)
			}
		})
	}
}

func TestDamagedHeaderKeepsStructure(t *testing.T) {
	raw := "Content-Type: multipart/mixed; boundary=x\r\nbroken line\r\n\r\n" +
		"--x\r\nContent-Type: image/png\r\n--x--\r\n"
	root, err := (&indexer{ctx: context.Background()}).parse(data([]byte(raw)), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(root.parts) != 1 || root.parts[0].major != "IMAGE" {
		t.Fatalf("structure = %s", root.structure(true, true))
	}
}
