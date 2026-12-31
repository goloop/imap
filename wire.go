package imap

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
)

const (
	maxLine       = 64 * 1024
	maxParts      = 1000
	atom     byte = iota
	quote
	left
	right
	literal
)

type token struct {
	kind  byte
	value string
	file  *os.File
	size  int64
}

func (t token) upper() string {
	if t.kind != atom {
		return ""
	}
	return strings.ToUpper(t.value)
}

func (t token) text() (string, error) {
	if t.kind != atom && t.kind != quote && t.kind != literal || t.file != nil || strings.ContainsAny(t.value, "\x00\r\n") {
		return "", ErrSyntax
	}
	return t.value, nil
}

func group(args []token) ([]token, []token, error) {
	if len(args) == 0 || args[0].kind != left {
		return nil, nil, ErrSyntax
	}
	n := 0
	for i, t := range args {
		switch t.kind {
		case left:
			n++
		case right:
			n--
		}
		if n == 0 {
			return args[1:i], args[i+1:], nil
		}
	}
	return nil, nil, ErrSyntax
}

func wireLine(r *bufio.Reader) (string, error) {
	b, err := r.ReadSlice('\n')
	if err != nil {
		if errors.Is(err, bufio.ErrBufferFull) {
			return "", ErrLimit
		}
		return "", err
	}
	if len(b) < 2 || b[len(b)-2] != '\r' || bytes.IndexAny(b[:len(b)-2], "\x00\r") != -1 {
		return "", ErrSyntax
	}
	return string(b[:len(b)-2]), nil
}

func atomChar(c byte) bool {
	return c > 32 && c != 127 && strings.IndexByte("(){}\"", c) < 0
}

func validTag(tag string) bool {
	if len(tag) == 0 || len(tag) > 128 {
		return false
	}
	for i := 0; i < len(tag); i++ {
		c := tag[i]
		if c > 126 || !atomChar(c) || strings.IndexByte("+%*\\]", c) >= 0 {
			return false
		}
	}
	return true
}

// A section such as BODY[HEADER.FIELDS (SUBJECT FROM)] is a single fetch
// attribute. Ordinary parentheses remain distinct argument tokens.
func tokens(text string, prev []token) ([]token, error) {
	for i := 0; i < len(text); {
		if len(prev) > 4096 {
			return nil, ErrLimit
		}
		switch text[i] {
		case ' ':
			i++
		case '(':
			prev = append(prev, token{kind: left, value: "("})
			i++
		case ')':
			prev = append(prev, token{kind: right, value: ")"})
			i++
		case '"':
			var s strings.Builder
			i++
			for i < len(text) && text[i] != '"' {
				if text[i] == '\\' {
					i++
					if i == len(text) || text[i] != '"' && text[i] != '\\' {
						return nil, ErrSyntax
					}
				}
				if text[i] < 32 || text[i] == 127 {
					return nil, ErrSyntax
				}
				s.WriteByte(text[i])
				i++
			}
			if i == len(text) {
				return nil, ErrSyntax
			}
			prev = append(prev, token{kind: quote, value: s.String()})
			i++
			if i < len(text) && text[i] != ' ' && text[i] != ')' {
				return nil, ErrSyntax
			}
		default:
			start := i
			for i < len(text) && atomChar(text[i]) {
				if text[i] == '[' && (i-start == 4 || i-start == 9) {
					prefix := strings.ToUpper(text[start:i])
					if prefix == "BODY" || prefix == "BODY.PEEK" {
						n := strings.IndexByte(text[i:], ']')
						if n < 0 || strings.ContainsAny(text[i+1:i+n], "[\"\x00\r\n") {
							return nil, ErrSyntax
						}
						i += n
					}
				}
				i++
			}
			if i == start {
				return nil, ErrSyntax
			}
			prev = append(prev, token{kind: atom, value: text[start:i]})
		}
	}
	return prev, nil
}

func marker(line string) (prefix string, n int64, plus, ok bool) {
	if !strings.HasSuffix(line, "}") {
		return
	}
	index := strings.LastIndexByte(line, '{')
	if index < 0 {
		return
	}
	spec := line[index+1 : len(line)-1]
	spec, plus = strings.CutSuffix(spec, "+")
	if _, e := decimal(spec, true); e != nil {
		return
	}
	n, _ = strconv.ParseInt(spec, 10, 64)
	return line[:index], n, plus, true
}

func release(args []token) {
	for _, v := range args {
		if v.file != nil {
			name := v.file.Name()
			_ = v.file.Close()
			_ = os.Remove(name)
		}
	}
}

func (s *session) readCommand() (args []token, err error) {
	var octets, literals int
	var staged *os.File
	defer func() {
		if err != nil && staged != nil {
			release([]token{{file: staged}})
		}
	}()
	for {
		line, e := wireLine(s.r)
		if e != nil {
			return nil, e
		}
		octets += len(line) + 2
		if octets > maxLine {
			return nil, ErrLimit
		}
		before, n, plus, isLiteral := marker(line)
		if !isLiteral {
			return tokens(line, args)
		}
		args, e = tokens(before, args)
		if e != nil || len(args) < 2 || args[0].kind != atom || !validTag(args[0].value) || args[1].kind != atom {
			return nil, ErrSyntax
		}
		// A peer waiting for a continuation has sent no data yet. Answer
		// its command and keep the session. Octets already on the way
		// cannot be skipped reliably, so that peer loses the connection.
		reject := func(cause error) error {
			if plus {
				return cause
			}
			return &refusal{tag: args[0].value, command: args[1].upper(), cause: cause}
		}
		appendData := len(args) > 2 && args[1].upper() == "APPEND"
		switch {
		case plus && n > 4096 || literals >= 16 || staged != nil:
			return nil, reject(ErrLimit)
		case appendData && s.store == nil:
			return nil, reject(ErrDenied)
		case appendData && n > s.cfg.MaxAppend:
			return nil, reject(errTooBig)
		case !appendData && (n > 8192 || s.store == nil && n > 1024 || octets+int(n) > maxLine):
			return nil, reject(ErrLimit)
		}
		literals++
		if appendData {
			staged, e = os.CreateTemp(s.cfg.TempDir, ".append-")
			if e != nil {
				return nil, e
			}
		} else {
			octets += int(n)
		}
		if !plus {
			if e = s.write("+ Continue\r\n"); e != nil {
				return nil, e
			}
			if e = s.flush(); e != nil {
				return nil, e
			}
		}
		value := token{kind: literal, size: n, file: staged}
		if appendData {
			if _, e = io.CopyN(staged, s.r, n); e != nil {
				return nil, e
			}
			if _, e = staged.Seek(0, 0); e != nil {
				return nil, e
			}
		} else {
			data := make([]byte, n)
			if _, e = io.ReadFull(s.r, data); e != nil {
				return nil, e
			}
			value.value = string(data)
		}
		args = append(args, value)
	}
}
