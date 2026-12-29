package imap

import (
	"encoding/base64"
	"slices"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

var modified = base64.NewEncoding("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+,").WithPadding(base64.NoPadding).Strict()

// EncodeMailbox encodes a Unicode path in IMAP modified UTF-7 (RFC 3501).
func EncodeMailbox(value string) string {
	var out strings.Builder
	var run []uint16
	flush := func() {
		if len(run) == 0 {
			return
		}
		b := make([]byte, 0, 2*len(run))
		for _, v := range run {
			b = append(b, byte(v>>8), byte(v))
		}
		out.WriteByte('&')
		out.WriteString(modified.EncodeToString(b))
		out.WriteByte('-')
		run = run[:0]
	}
	for _, r := range value {
		if r >= 0x20 && r <= 0x7e {
			flush()
			out.WriteByte(byte(r))
			if r == '&' {
				out.WriteByte('-')
			}
		} else {
			run = utf16.AppendRune(run, r)
		}
	}
	flush()
	return out.String()
}

// DecodeMailbox rejects unpaired surrogates and non-canonical shifts.
func DecodeMailbox(value string) (string, error) {
	var out strings.Builder
	for rest := value; rest != ""; {
		if rest[0] < 0x20 || rest[0] > 0x7e {
			return "", ErrSyntax
		}
		if rest[0] != '&' {
			out.WriteByte(rest[0])
			rest = rest[1:]
			continue
		}
		token, tail, ok := strings.Cut(rest[1:], "-")
		if !ok {
			return "", ErrSyntax
		}
		rest = tail
		if token == "" {
			out.WriteByte('&')
			continue
		}
		data, err := modified.DecodeString(token)
		if err != nil || len(data)%2 != 0 {
			return "", ErrSyntax
		}
		units := make([]uint16, len(data)/2)
		for i := range units {
			units[i] = uint16(data[i*2])<<8 | uint16(data[i*2+1])
		}
		for _, v := range utf16.Decode(units) {
			out.WriteRune(v)
		}
	}
	name := out.String()
	if EncodeMailbox(name) != value || !safe(name) {
		return "", ErrSyntax
	}
	return name, nil
}

func safe(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 32 || r == 127 {
			return false
		}
	}
	return true
}

func quoted(s string) string {
	var out strings.Builder
	out.WriteByte('"')
	for _, c := range s {
		if c < 32 || c == 127 {
			c = ' '
		}
		if c == '"' || c == '\\' {
			out.WriteByte('\\')
		}
		out.WriteRune(c)
	}
	out.WriteByte('"')
	return out.String()
}

func inbox(s string) string {
	if strings.EqualFold(s, "INBOX") {
		return "INBOX"
	}
	return s
}

func validName(name string) bool {
	return name != "" && len(name) <= 1024 && safe(name) && !strings.HasPrefix(name, "/") && !strings.Contains(name, "//")
}

// matchPath matches '%' within a single level and '*' across levels.
// Dynamic programming avoids exponential work for alternating wildcards.
func matchPath(pattern, name string) bool {
	if !strings.ContainsAny(pattern, "*%") {
		return inbox(pattern) == inbox(name)
	}
	if pattern == "*" {
		return true
	}
	s := []rune(name)
	match := make([]bool, len(s)+1)
	match[0] = true
	for _, r := range pattern {
		if r == '*' || r == '%' {
			for i, c := range s {
				match[i+1] = match[i+1] || (match[i] && (r == '*' || c != '/'))
			}
		} else {
			for i := len(s) - 1; i >= 0; i-- {
				match[i+1] = match[i] && s[i] == r
			}
			match[0] = false
		}
	}
	return match[len(s)]
}

var permanent = []string{`\Seen`, `\Answered`, `\Flagged`, `\Deleted`, `\Draft`}

func validKeyword(v string) bool {
	if len(v) == 0 || len(v) > 128 {
		return false
	}
	for _, r := range v {
		if r < 33 || r > 126 || strings.ContainsRune("(){}%*\"\\[]", r) {
			return false
		}
	}
	return true
}

func parseFlags(list []token) (Flags, []string, error) {
	var flags Flags
	var extra []string
	for _, tok := range list {
		v := tok.value
		if tok.kind != atom {
			return 0, nil, ErrSyntax
		}
		if strings.HasPrefix(v, `\`) {
			index := slices.IndexFunc(permanent, func(s string) bool { return strings.EqualFold(s, v) })
			if index < 0 {
				return 0, nil, ErrSyntax
			}
			flags |= 1 << index
		} else {
			if !validKeyword(v) || len(extra) >= 64 {
				return 0, nil, ErrSyntax
			}
			if !slices.Contains(extra, strings.ToLower(v)) {
				extra = append(extra, strings.ToLower(v))
			}
		}
	}
	return flags, extra, nil
}

func formatFlags(flags Flags, keywords []string) string {
	return string(appendFlags(nil, flags, keywords))
}

func appendFlags(dst []byte, flags Flags, keywords []string) []byte {
	dst = append(dst, '(')
	first := len(dst)
	for i, name := range permanent {
		if flags&(1<<i) != 0 {
			if len(dst) > first {
				dst = append(dst, ' ')
			}
			dst = append(dst, name...)
		}
	}
	for _, name := range keywords {
		if validKeyword(name) {
			if len(dst) > first {
				dst = append(dst, ' ')
			}
			dst = append(dst, name...)
		}
	}
	return append(dst, ')')
}
