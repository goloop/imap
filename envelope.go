package imap

import (
	"fmt"
	"mime"
	"net/mail"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
)

// Quoted protocol strings are emitted on one line. Encode non-ASCII display
// names for a legacy session, but preserve the original encoded Subject.
func nstring(v string, unicode bool) string {
	if v == "" {
		return "NIL"
	}
	if !unicode {
		v = mime.QEncoding.Encode("utf-8", v)
	}
	return quoted(v)
}

// word is nstring for a value that is never NIL.
func word(v string, unicode bool) string {
	if !unicode && !ascii(v) {
		v = mime.QEncoding.Encode("utf-8", v)
	}
	return quoted(v)
}

func addresses(raw []string, unicode bool) string {
	var result strings.Builder
	for _, v := range raw {
		list, err := (&mail.AddressParser{WordDecoder: &mime.WordDecoder{CharsetReader: charsetReader}}).ParseList(v)
		if err != nil {
			continue
		}
		for _, a := range list {
			at := strings.LastIndexByte(a.Address, '@')
			if at < 0 {
				continue
			}
			fmt.Fprintf(&result, "(%s NIL %s %s)", nstring(a.Name, unicode), nstring(a.Address[:at], unicode), nstring(a.Address[at+1:], unicode))
		}
	}
	if result.Len() == 0 {
		return "NIL"
	}
	return "(" + result.String() + ")"
}

func envelope(h textproto.MIMEHeader, unicode bool) string {
	from := addresses(h.Values("From"), unicode)
	address := func(field string, defaultFrom bool) string {
		value := addresses(h.Values(field), unicode)
		if value == "NIL" && defaultFrom {
			return from
		}
		return value
	}
	text := func(field string) string { return nstring(h.Get(field), unicode) }
	values := []string{text("Date"), text("Subject"), from, address("Sender", true), address("Reply-To", true),
		address("To", false), address("Cc", false), address("Bcc", false), text("In-Reply-To"), text("Message-Id")}
	return "(" + strings.Join(values, " ") + ")"
}

func parameters(params map[string]string, unicode bool) string {
	if len(params) == 0 {
		return "NIL"
	}
	names := make([]string, 0, len(params))
	for name := range params {
		names = append(names, name)
	}
	slices.Sort(names)
	out := make([]string, 0, 2*len(names))
	for _, name := range names {
		value := params[name]
		if !unicode {
			value = mime.QEncoding.Encode("utf-8", value)
		}
		out = append(out, quoted(strings.ToUpper(name)), quoted(value))
	}
	return "(" + strings.Join(out, " ") + ")"
}

func (p *body) structure(extended, unicode bool) string {
	var fields []string
	if len(p.parts) > 0 {
		var parts strings.Builder
		for _, child := range p.parts {
			parts.WriteString(child.structure(extended, unicode))
		}
		fields = append(fields, parts.String(), quoted(p.minor))
		if extended {
			fields = append(fields, parameters(p.params, unicode))
		}
	} else {
		fields = append(fields, quoted(p.major), quoted(p.minor), parameters(p.params, unicode),
			nstring(p.fields.Get("Content-ID"), unicode), nstring(p.fields.Get("Content-Description"), unicode),
			word(p.cte, unicode), strconv.FormatInt(p.payload.size, 10))
		if p.embedded != nil {
			fields = append(fields, envelope(p.embedded.fields, unicode), p.embedded.structure(extended, unicode))
		}
		if p.embedded != nil || p.major == "TEXT" {
			fields = append(fields, strconv.FormatInt(p.lines, 10))
		}
		if extended {
			fields = append(fields, nstring(p.fields.Get("Content-MD5"), unicode))
		}
	}
	if extended {
		disposition := "NIL"
		typ, params, err := mime.ParseMediaType(p.fields.Get("Content-Disposition"))
		if err == nil && typ != "" {
			disposition = "(" + quoted(strings.ToUpper(typ)) + " " + parameters(params, unicode) + ")"
		}
		language := "NIL"
		if value := p.fields.Get("Content-Language"); value != "" {
			var items []string
			for _, v := range strings.Split(value, ",") {
				items = append(items, word(strings.TrimSpace(v), unicode))
			}
			language = "(" + strings.Join(items, " ") + ")"
		}
		fields = append(fields, disposition, language, nstring(p.fields.Get("Content-Location"), unicode))
	}
	return "(" + strings.Join(fields, " ") + ")"
}
