package imap

import (
	"context"
	"crypto/tls"
	"slices"
	"strings"
)

// Capabilities queries the current server state. Names are uppercase.
// The response is deliberately never cached across STARTTLS or Login.
func (c *Client) Capabilities(ctx context.Context) ([]string, error) {
	var caps []string
	_, e := c.run(ctx, "CAPABILITY", nil, func(r reply) error {
		if len(r.args) < 2 || r.args[1].upper() != "CAPABILITY" {
			return nil
		}
		for _, cap := range r.args[2:] {
			if cap.kind != atom || !ascii(cap.value) {
				return ErrSyntax
			}
			caps = append(caps, cap.upper())
		}
		return nil
	})
	if e == nil && len(caps) == 0 {
		return nil, ErrSyntax
	}
	return caps, e
}

func (c *Client) upgrade(ctx context.Context, cfg *tls.Config) error {
	caps, e := c.Capabilities(ctx)
	if e != nil {
		return e
	}
	if !slices.Contains(caps, "STARTTLS") {
		return ErrTLSRequired
	}
	if _, e = c.run(ctx, "STARTTLS", nil, nil); e != nil {
		return e
	}
	// A TLS server cannot have sent handshake bytes before the ClientHello.
	// Never reinterpret buffered cleartext as authenticated protocol data.
	if c.r.Buffered() != 0 {
		return ErrTLSRequired
	}
	channel := tls.Client(c.conn, cfg)
	stop := c.deadline(ctx)
	e = channel.HandshakeContext(ctx)
	stop()
	if e != nil {
		return e
	}
	c.conn = channel
	c.r.Reset(channel)
	c.w.Reset(channel)
	_, e = c.Capabilities(ctx)
	return e
}

// Rev2 reports the negotiated session mode after a successful Login.
func (c *Client) Rev2() bool { return c.rev2.Load() }

func (c *Client) path(name string) string {
	if !c.Rev2() {
		name = EncodeMailbox(name)
	}
	return quoted(name)
}

func (c *Client) negotiate(ctx context.Context) error {
	caps, e := c.Capabilities(ctx)
	if e != nil {
		return e
	}
	if !slices.Contains(caps, "IMAP4REV2") {
		return nil
	}
	if slices.Contains(caps, "IMAP4REV1") {
		enabled := false
		_, e = c.run(ctx, "ENABLE IMAP4rev2", nil, func(r reply) error {
			if len(r.args) >= 3 && r.args[1].upper() == "ENABLED" {
				enabled = enabled || slices.ContainsFunc(r.args[2:], func(t token) bool { return t.upper() == "IMAP4REV2" })
			}
			return nil
		})
		if e != nil {
			return e
		}
		if !enabled {
			return ErrSyntax
		}
	}
	c.rev2.Store(true)
	return nil
}

// The peer controls the width and order of each sequence range. Bound
// expansion before appending, merge overlaps and filter the checkpoint.
func searchUIDs(args []token, first uint32, limit int) ([]uint32, error) {
	if len(args) > 0 && args[0].kind == left {
		tag, rest, e := group(args)
		if e != nil || len(tag) != 2 || tag[0].upper() != "TAG" {
			return nil, ErrSyntax
		}
		args = rest
	}
	if len(args) == 0 || args[0].upper() != "UID" {
		return nil, ErrSyntax
	}
	args = args[1:]
	var set intervals
	for len(args) > 0 {
		if len(args) < 2 {
			return nil, ErrSyntax
		}
		value := args[1].value
		switch args[0].upper() {
		case "ALL":
			if set != nil || args[1].kind != atom || strings.Contains(value, "*") {
				return nil, ErrSyntax
			}
			var e error
			set, e = numbers(value, 0, false)
			if e != nil {
				return nil, e
			}
		case "MIN", "MAX", "COUNT", "MODSEQ":
			if _, e := number64(value, true); e != nil {
				return nil, e
			}
		default:
			return nil, ErrSyntax
		}
		args = args[2:]
	}
	var result []uint32
	for _, span := range set {
		start := max(span.lo, first)
		if start > span.hi {
			continue
		}
		count := uint64(span.hi) - uint64(start) + 1
		if limit < len(result) || count > uint64(limit-len(result)) {
			return nil, ErrLimit
		}
		for i := range count {
			result = append(result, start+uint32(i))
		}
	}
	return result, nil
}
