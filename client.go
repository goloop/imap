package imap

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ClientOptions applies to the entire connection. Dial requires certificate
// and hostname verification, including for a private CA or loopback server.
type ClientOptions struct {
	TLSConfig *tls.Config
	MaxBytes  int64
	TempDir   string
	Timeout   time.Duration
	// StartTLS selects a mandatory verified TLS upgrade, normally on port
	// 143. The default is implicit TLS. Neither mode permits plain login.
	StartTLS bool
	// PreferRev2 enables IMAP4rev2 after Login when the server advertises
	// it. Otherwise use IMAP4rev1 with modified UTF-7 mailbox paths.
	PreferRev2 bool
	// MaxUIDs bounds expanded SEARCH results. The default is one million.
	MaxUIDs int
}

// Complete Login before issuing other commands. Client serializes commands. Close can interrupt any call. Callbacks must
// return before another command can be issued on the same connection.
type Client struct {
	conn net.Conn
	r    *bufio.Reader
	w    *bufio.Writer
	mu   sync.Mutex
	next uint64
	opts ClientOptions
	rev2 atomic.Bool
}

// Dial opens an authenticated TLS channel, by default on the implicit TLS port.
func Dial(ctx context.Context, addr string, opts ClientOptions) (*Client, error) {
	cfg := &tls.Config{}
	if opts.TLSConfig != nil {
		cfg = opts.TLSConfig.Clone()
	}
	if cfg.InsecureSkipVerify {
		return nil, ErrDenied
	}
	cfg.MinVersion = max(cfg.MinVersion, tls.VersionTLS12)
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = 25 << 20
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 3 * time.Minute
	}
	if opts.MaxUIDs <= 0 {
		opts.MaxUIDs = 1_000_000
	}
	d := &net.Dialer{Timeout: opts.Timeout}
	var conn net.Conn
	var e error
	if opts.StartTLS {
		if cfg.ServerName == "" {
			cfg.ServerName, _, e = net.SplitHostPort(addr)
			if e != nil || cfg.ServerName == "" {
				return nil, ErrSyntax
			}
		}
		conn, e = d.DialContext(ctx, "tcp", addr)
	} else {
		conn, e = (&tls.Dialer{Config: cfg, NetDialer: d}).DialContext(ctx, "tcp", addr)
	}
	if e != nil {
		return nil, e
	}
	c := &Client{conn: conn, opts: opts, r: bufio.NewReaderSize(conn, maxLine), w: bufio.NewWriterSize(conn, 32*1024)}
	stop := c.deadline(ctx)
	greeting, e := wireLine(c.r)
	stop()
	if e != nil || !folded(greeting, "* OK ") {
		conn.Close()
		return nil, ErrClosed
	}
	if opts.StartTLS {
		if err := c.upgrade(ctx, cfg); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	return c, nil
}

func (c *Client) Close() error { return c.conn.Close() }

func (c *Client) deadline(ctx context.Context) func() {
	until := time.Now().Add(c.opts.Timeout)
	if t, ok := ctx.Deadline(); ok && t.Before(until) {
		until = t
	}
	_ = c.conn.SetDeadline(until)
	ended := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { _ = c.conn.SetDeadline(time.Now()); close(ended) })
	return func() {
		if !stop() {
			<-ended
		}
		_ = c.conn.SetDeadline(time.Time{})
	}
}

func (c *Client) tag() string { c.next++; return fmt.Sprintf("G%06d", c.next) }

// folded reports whether line starts with prefix, ignoring ASCII case,
// without copying a long response.
func folded(line, prefix string) bool {
	return len(line) >= len(prefix) && strings.EqualFold(line[:len(prefix)], prefix)
}

// setLimit keeps one UID set well inside the command line every server
// accepts. Longer selections are sent as several commands.
const setLimit = 4000

func sets(ids []uint32) []string {
	ids = distinct(ids)
	var out []string
	var b strings.Builder
	for i := 0; i < len(ids); i++ {
		j := i
		for i+1 < len(ids) && ids[i+1] == ids[i]+1 {
			i++
		}
		part := num(ids[j])
		if j != i {
			part += ":" + num(ids[i])
		}
		if b.Len() > 0 && b.Len()+1+len(part) > setLimit {
			out = append(out, b.String())
			b.Reset()
		}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(part)
	}
	if b.Len() > 0 {
		out = append(out, b.String())
	}
	return out
}

// distinct drops repeated UIDs and keeps the first of each. A server treats
// every command on its own, so a UID repeated across two of them would be
// copied or reported twice. Ascending input, the usual case, is returned as
// it is; the caller's slice is never changed.
func distinct(ids []uint32) []uint32 {
	rising := true
	for i := 1; i < len(ids); i++ {
		if ids[i] <= ids[i-1] {
			rising = false
			break
		}
	}
	if rising {
		return ids
	}
	seen := make(map[uint32]struct{}, len(ids))
	out := make([]uint32, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out
}

// each runs one command per UID set and stops at the first failure.
func (c *Client) each(ctx context.Context, ids []uint32, prefix, suffix string, consume func(reply) error) error {
	for _, id := range ids {
		if id == 0 {
			return ErrSyntax
		}
	}
	for _, set := range sets(ids) {
		if _, err := c.run(ctx, prefix+set+suffix, nil, consume); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) send(line string) error {
	if len(line) > maxLine-2 || strings.ContainsAny(line, "\r\n\x00") {
		return ErrSyntax
	}
	if _, err := c.w.WriteString(line + "\r\n"); err != nil {
		return err
	}
	return c.w.Flush()
}

// ResponseError exposes the class and machine-readable response code.
// It deliberately omits remote diagnostic text which can contain user data.
type ResponseError struct{ Status, Code string }

func (e *ResponseError) Error() string { return strings.TrimSpace("imap: " + e.Status + " " + e.Code) }

func response(line string) (string, error) {
	status, rest, _ := strings.Cut(line, " ")
	var code string
	if strings.HasPrefix(rest, "[") {
		var ok bool
		code, _, ok = strings.Cut(rest[1:], "]")
		if !ok || !safe(code) || len(code) > maxLine {
			return "", ErrSyntax
		}
	}
	switch strings.ToUpper(status) {
	case "OK":
		return code, nil
	case "NO", "BAD":
		word, _, _ := strings.Cut(code, " ")
		if !validKeyword(word) {
			word = ""
		}
		return "", &ResponseError{Status: status, Code: word}
	}
	return "", ErrSyntax
}

func (c *Client) readLine() (string, error) {
	// UID SEARCH can contain a large but bounded list on one line.
	var buf []byte
	for {
		b, e := c.r.ReadSlice('\n')
		buf = append(buf, b...)
		if len(buf) > 8*1024*1024 {
			return "", ErrLimit
		}
		if e == bufio.ErrBufferFull {
			continue
		}
		if e != nil {
			return "", e
		}
		if !bytes.HasSuffix(buf, []byte("\r\n")) || bytes.IndexAny(buf[:len(buf)-2], "\r\x00") != -1 {
			return "", ErrSyntax
		}
		return string(buf[:len(buf)-2]), nil
	}
}

type reply struct {
	line string
	args []token
}

// Read at most one full message per response. Servers are free to put UID
// or FLAGS after the literal, so spool before calling the consumer.
func (c *Client) readReply(line string, consume func(reply) error) error {
	if consume == nil {
		return nil
	}
	if folded(line, "* ESEARCH") {
		fields, e := tokens(line, nil)
		if e != nil {
			return e
		}
		return consume(reply{line: line, args: fields})
	}
	if folded(line, "* SEARCH") {
		return consume(reply{line: line})
	}
	first := line
	var fields []token
	var staged *os.File
	defer func() {
		if staged != nil {
			release([]token{{file: staged}})
		}
	}()
	for {
		if len(line) > maxLine {
			return ErrLimit
		}
		prefix, n, _, lit := marker(line)
		if !lit {
			fields, err := tokens(line, fields)
			if err != nil {
				return err
			}
			return consume(reply{line: first, args: fields})
		}
		var err error
		fields, err = tokens(prefix, fields)
		if err != nil {
			return err
		}
		t := token{kind: literal, size: n}
		if len(fields) > 2 && fields[2].upper() == "FETCH" {
			if staged != nil || n > c.opts.MaxBytes {
				return ErrLimit
			}
			staged, err = os.CreateTemp(c.opts.TempDir, ".fetch-")
			if err != nil {
				return err
			}
			if _, err = io.CopyN(staged, c.r, n); err != nil {
				return err
			}
			if _, err = staged.Seek(0, 0); err != nil {
				return err
			}
			t.file = staged
		} else {
			if n > 4096 || len(fields) > 512 {
				return ErrLimit
			}
			buf := make([]byte, n)
			if _, err = io.ReadFull(c.r, buf); err != nil {
				return err
			}
			t.value = string(buf)
		}
		fields = append(fields, t)
		line, err = wireLine(c.r)
		if err != nil {
			return err
		}
	}
}

func (c *Client) run(ctx context.Context, command string, send func() error, consume func(reply) error) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// Nothing has been written yet. A command that cannot be sent leaves
	// the connection usable.
	if len(command) > maxLine-16 || strings.ContainsAny(command, "\r\n\x00") {
		return "", ErrSyntax
	}
	defer c.deadline(ctx)()
	tag := c.tag()
	if err := c.send(tag + " " + command); err != nil {
		c.Close()
		return "", err
	}
	for {
		line, e := c.readLine()
		if e != nil {
			c.Close()
			return "", e
		}
		if strings.HasPrefix(line, tag+" ") {
			return response(line[len(tag)+1:])
		}
		if strings.HasPrefix(line, "+") && send != nil {
			if e = send(); e != nil {
				c.Close()
				return "", e
			}
			send = nil
			continue
		}
		if !strings.HasPrefix(line, "* ") || folded(line, "* BYE") {
			c.Close()
			return "", ErrClosed
		}
		if folded(line, "* OK ") || folded(line, "* NO ") {
			if consume != nil {
				e = consume(reply{line: line})
			}
		} else {
			if consume == nil {
				if _, _, _, has := marker(line); has {
					c.Close()
					return "", ErrSyntax
				}
				continue
			}
			e = c.readReply(line, consume)
		}
		if e != nil {
			c.Close()
			return "", e
		}
	}
}

func (c *Client) Login(ctx context.Context, user, password string) error {
	if user == "" || password == "" || !safe(user) || !safe(password) {
		return ErrSyntax
	}
	usePlain := !ascii(user) || !ascii(password)
	if c.opts.PreferRev2 {
		caps, err := c.Capabilities(ctx)
		if err != nil {
			return err
		}
		usePlain = usePlain || slices.Contains(caps, "AUTH=PLAIN")
		if !usePlain && slices.Contains(caps, "LOGINDISABLED") {
			return ErrDenied
		}
	}
	var err error
	if usePlain {
		auth := base64.StdEncoding.EncodeToString([]byte("\x00" + user + "\x00" + password))
		_, err = c.run(ctx, "AUTHENTICATE PLAIN", func() error { return c.send(auth) }, nil)
	} else {
		_, err = c.run(ctx, "LOGIN "+quoted(user)+" "+quoted(password), nil, nil)
	}
	if err == nil && c.opts.PreferRev2 {
		err = c.negotiate(ctx)
	}
	return err
}

func (c *Client) Noop(ctx context.Context) error { _, err := c.run(ctx, "NOOP", nil, nil); return err }

// List returns selectable folders in the negotiated name encoding.
func (c *Client) List(ctx context.Context) ([]Mailbox, error) {
	var result []Mailbox
	_, e := c.run(ctx, `LIST "" "*"`, nil, func(r reply) error {
		if len(r.args) < 5 || r.args[1].upper() != "LIST" {
			return nil
		}
		attrs, rest, err := group(r.args[2:])
		if err != nil || len(rest) < 2 {
			return ErrSyntax
		}
		name := rest[1].value
		if !c.Rev2() {
			name, err = DecodeMailbox(name)
			if err != nil {
				return err
			}
		} else if !ValidMailboxName(name) {
			return ErrSyntax
		}
		m := Mailbox{Name: name}
		for _, attr := range attrs {
			switch attr.upper() {
			case `\NOSELECT`, `\NONEXISTENT`:
				return nil
			case `\SUBSCRIBED`:
				m.Subscribed = true
			case `\ARCHIVE`, `\SENT`, `\JUNK`, `\TRASH`, `\DRAFTS`:
				m.Use = attr.value[1:]
			}
		}
		result = append(result, m)
		return nil
	})
	return result, e
}

func (c *Client) Select(ctx context.Context, name string, readonly bool) (Mailbox, error) {
	box := Mailbox{Name: name, ReadOnly: readonly}
	if !validName(name) {
		return box, ErrSyntax
	}
	cmd := "SELECT"
	if readonly {
		cmd = "EXAMINE"
	}
	code, err := c.run(ctx, cmd+" "+c.path(name), nil, func(r reply) error {
		if len(r.args) == 3 && r.args[2].upper() == "EXISTS" {
			n, e := decimal(r.args[1].value, true)
			box.Messages = n
			return e
		}
		if folded(r.line, "* OK [") {
			info, e := response(r.line[2:])
			if e != nil {
				return e
			}
			key, value, _ := strings.Cut(info, " ")
			switch strings.ToUpper(key) {
			case "UIDVALIDITY":
				box.UIDValidity, e = decimal(value, false)
			case "UIDNEXT":
				box.UIDNext, e = decimal(value, false)
			}
			return e
		}
		return nil
	})
	if strings.EqualFold(code, "READ-ONLY") {
		box.ReadOnly = true
	}
	if err == nil && box.UIDValidity == 0 {
		err = ErrSyntax
	}
	return box, err
}

// UIDs finds messages at or above first in the selected mailbox. The
// reversed range n:* can include an older last message, so filter again.
func (c *Client) UIDs(ctx context.Context, first uint32) ([]uint32, error) {
	first = max(1, first)
	var ids []uint32
	seen := false
	_, e := c.run(ctx, "UID SEARCH UID "+num(first)+":*", nil, func(r reply) error {
		if len(r.args) >= 2 && r.args[1].upper() == "ESEARCH" {
			if len(r.args) > 2 && r.args[2].kind == left {
				tag, _, e := group(r.args[2:])
				if e != nil || len(tag) != 2 || tag[1].value != fmt.Sprintf("G%06d", c.next) {
					return ErrSyntax
				}
			}
			seen = true
			result, err := searchUIDs(r.args[2:], first, c.opts.MaxUIDs-len(ids))
			if err != nil {
				return err
			}
			ids = append(ids, result...)
			return nil
		}
		if !folded(r.line, "* SEARCH") {
			return nil
		}
		seen = true
		for _, v := range strings.Fields(r.line[8:]) {
			n, e := decimal(v, false)
			if e != nil {
				return e
			}
			if n >= first {
				if len(ids) >= c.opts.MaxUIDs {
					return ErrLimit
				}
				ids = append(ids, n)
			}
		}
		return nil
	})
	if e == nil && !seen {
		return nil, ErrSyntax
	}
	if e != nil {
		return nil, e
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

// Fetch delivers UID data one message at a time without setting Seen.
// The reader becomes invalid when the callback returns. A long selection
// is requested in several commands.
func (c *Client) Fetch(ctx context.Context, ids []uint32, consume func(Entry, io.Reader) error) error {
	if len(ids) == 0 {
		return nil
	}
	if consume == nil {
		return ErrSyntax
	}
	wanted := make(map[uint32]bool, len(ids))
	for _, uid := range ids {
		wanted[uid] = true
	}
	return c.each(ctx, ids, "UID FETCH ", " (UID INTERNALDATE FLAGS BODY.PEEK[])", func(r reply) error {
		if len(r.args) < 4 || r.args[2].upper() != "FETCH" {
			return nil
		}
		fields, tail, err := group(r.args[3:])
		if err != nil || len(tail) > 0 {
			return ErrSyntax
		}
		var entry Entry
		var raw io.Reader
		for len(fields) > 1 {
			attr := fields[0].upper()
			fields = fields[1:]
			switch attr {
			case "UID":
				entry.UID, err = decimal(fields[0].value, false)
			case "FLAGS":
				tokens, rest, e := group(fields)
				if e != nil {
					return e
				}
				tags := tokens[:0]
				for _, f := range tokens {
					if f.upper() != `\RECENT` {
						tags = append(tags, f)
					}
				}
				entry.Flags, entry.Keywords, e = parseFlags(tags)
				if e != nil {
					return e
				}
				fields = rest
				continue
			case "INTERNALDATE":
				entry.Date, err = time.Parse("_2-Jan-2006 15:04:05 -0700", fields[0].value)
			case "BODY[]", "RFC822":
				// A short message may arrive as a quoted string.
				switch {
				case fields[0].file != nil:
					raw, entry.Size = fields[0].file, fields[0].size
				case fields[0].kind == quote:
					raw, entry.Size = strings.NewReader(fields[0].value), int64(len(fields[0].value))
				}
			default:
				if fields[0].kind == left {
					_, fields, err = group(fields)
					if err != nil {
						return err
					}
					continue
				}
			}
			if err != nil {
				return err
			}
			fields = fields[1:]
		}
		if raw != nil {
			if !wanted[entry.UID] {
				return ErrConflict
			}
			delete(wanted, entry.UID)
			return consume(entry, raw)
		}
		return nil
	})
}

// Append copies exactly Size octets. A zero return UID means the server did
// not return UIDPLUS information. Never silently retry a lost tagged reply.
func (c *Client) Append(ctx context.Context, box string, d Delivery) (uint32, error) {
	if !validName(box) || d.Size < 1 || d.Size > c.opts.MaxBytes || d.Body == nil {
		return 0, ErrSyntax
	}
	cmd := "APPEND " + c.path(box) + " " + formatFlags(d.Flags, d.Keywords)
	if !d.Date.IsZero() {
		cmd += " " + quoted(d.Date.Format("02-Jan-2006 15:04:05 -0700"))
	}
	cmd += " {" + strconv.FormatInt(d.Size, 10) + "}"
	code, e := c.run(ctx, cmd, func() error {
		if _, err := io.CopyN(c.w, d.Body, d.Size); err != nil {
			return err
		}
		return c.send("")
	}, nil)
	if e != nil {
		return 0, e
	}
	fields := strings.Fields(code)
	if len(fields) == 3 && strings.EqualFold(fields[0], "APPENDUID") {
		return decimal(fields[2], false)
	}
	return 0, nil
}

func (c *Client) StoreFlags(ctx context.Context, ids []uint32, op Update) error {
	if op.Mode > Remove {
		return ErrSyntax
	}
	mode := []string{"", "+", "-"}[op.Mode]
	return c.each(ctx, ids, "UID STORE ", " "+mode+"FLAGS.SILENT "+formatFlags(op.Flags, op.Keywords), nil)
}

// Idle delivers unsolicited responses until notify returns false, the client
// cancels or 28 minutes elapse. Issue another Idle to continue listening.
// The callback receives one wire line without the CRLF.
func (c *Client) Idle(ctx context.Context, notify func(string) bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if notify == nil {
		return ErrSyntax
	}
	tag := c.tag()
	reset := c.deadline(ctx)
	finish := false
	if e := c.send(tag + " IDLE"); e != nil {
		reset()
		c.Close()
		return e
	}
	for {
		v, e := c.readLine()
		if e != nil {
			reset()
			c.Close()
			return e
		}
		if strings.HasPrefix(v, "+") {
			break
		}
		if strings.HasPrefix(v, tag+" ") {
			reset()
			_, e = response(v[len(tag)+1:])
			return e
		}
		if !strings.HasPrefix(v, "* ") {
			reset()
			c.Close()
			return ErrSyntax
		}
		if !finish && !notify(v) {
			finish = true
		}
	}
	reset()
	_ = c.conn.SetDeadline(time.Now().Add(30 * time.Minute))
	timeout, cancel := context.WithTimeout(ctx, 28*time.Minute)
	if finish {
		cancel()
	}
	complete := make(chan struct{})
	stop := context.AfterFunc(timeout, func() {
		_ = c.conn.SetDeadline(time.Now().Add(15 * time.Second))
		if c.send("DONE") != nil {
			c.Close()
		}
		close(complete)
	})
	defer func() {
		if !stop() {
			<-complete
		}
		cancel()
		_ = c.conn.SetDeadline(time.Time{})
	}()
	for {
		v, e := c.readLine()
		if e != nil {
			c.Close()
			return e
		}
		if strings.HasPrefix(v, tag+" ") {
			_, e = response(v[len(tag)+1:])
			if e != nil {
				return e
			}
			return ctx.Err()
		}
		if !strings.HasPrefix(v, "* ") || folded(v, "* BYE") {
			c.Close()
			return ErrClosed
		}
		if timeout.Err() == nil && !notify(v) {
			cancel()
		}
	}
}

// Copy copies or moves selected UIDs to a destination mailbox. A long
// selection takes several commands, each atomic only on its own.
func (c *Client) Copy(ctx context.Context, ids []uint32, dest string, move bool) error {
	if !validName(dest) {
		return ErrSyntax
	}
	cmd := "UID COPY "
	if move {
		cmd = "UID MOVE "
	}
	return c.each(ctx, ids, cmd, " "+c.path(dest), nil)
}

// Expunge removes only the requested UIDs still marked Deleted.
func (c *Client) Expunge(ctx context.Context, ids []uint32) error {
	return c.each(ctx, ids, "UID EXPUNGE ", "", nil)
}
