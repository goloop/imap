package imap

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"
)

// Server listens for IMAP over implicit TLS. Authenticate returns a new
// session-specific Store. No command or password is logged by this package.
type Server struct {
	TLSConfig      *tls.Config
	Authenticate   func(context.Context, net.Addr, string, string) (Store, error)
	Connect        func(context.Context, net.Addr) error
	MaxBytes       int64
	MaxConnections int
	MaxEntries     int
	// Observe receives a fixed command name, status and processing time.
	// It may run concurrently for different connections.
	Observe func(command, status string, elapsed time.Duration)
	// BaseSubject receives a decoded UTF-8 subject. It implements RFC 5256
	// section 2.1 and reports whether a reply or forward marker was found.
	// A nil function leaves SORT and THREAD disabled. A server can share
	// this function with its message index and other protocol adapters.
	BaseSubject    func(string) (string, bool)
	PollInterval   time.Duration
	CommandTimeout time.Duration
	TempDir        string
	// DisableRev2 restricts the session to IMAP4rev1 and individual extensions.
	DisableRev2 bool
}

func (srv Server) defaults() (Server, error) {
	if srv.TLSConfig == nil || srv.Authenticate == nil {
		return srv, errors.New("imap: require TLS and authentication")
	}
	srv.TLSConfig = srv.TLSConfig.Clone()
	srv.TLSConfig.MinVersion = max(srv.TLSConfig.MinVersion, tls.VersionTLS12)
	if srv.MaxBytes <= 0 {
		srv.MaxBytes = 25 << 20
	}
	if srv.MaxConnections <= 0 {
		srv.MaxConnections = 100
	}
	if srv.MaxEntries <= 0 {
		srv.MaxEntries = 250000
	}
	if srv.PollInterval <= 0 {
		srv.PollInterval = 5 * time.Second
	}
	if srv.CommandTimeout <= 0 {
		srv.CommandTimeout = 4 * time.Minute
	}
	return srv, nil
}

// Serve owns ln. Cancellation shuts down the listener and existing sessions.
func (srv Server) Serve(ctx context.Context, ln net.Listener) error {
	cfg, err := srv.defaults()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer ln.Close()
	defer context.AfterFunc(ctx, func() { ln.Close() })()
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	active := make(chan struct{}, cfg.MaxConnections)
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		select {
		case active <- struct{}{}:
			wg.Add(1)
			go func() {
				defer func() { <-active; wg.Done() }()
				_ = cfg.serve(ctx, conn)
			}()
		default:
			conn.Close()
		}
	}
}

// ServeConn handles a single raw connection and closes it on return.
func (srv Server) ServeConn(ctx context.Context, conn net.Conn) error {
	cfg, err := srv.defaults()
	if err != nil {
		_ = conn.Close()
		return err
	}
	return cfg.serve(ctx, conn)
}

type session struct {
	cfg                Server
	conn               net.Conn
	r                  *bufio.Reader
	w                  *bufio.Writer
	store              Store
	selected           *View
	examine            bool
	condstore, qresync bool
	delayed            bool  // an earlier change may still be pending
	modSearch          bool  // current search grammar includes a MODSEQ criterion
	pendingFlags       []int // deferred only until VANISHED (EARLIER) is sent
	utf8               bool
	rev2               bool
	failures           int
	code               string
	tag                string
	saved              []uint32 // sorted UIDs from the last SEARCH RETURN (SAVE)
}

func (srv Server) serve(ctx context.Context, c net.Conn) error {
	defer c.Close()
	defer context.AfterFunc(ctx, func() { c.Close() })()
	if err := c.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return err
	}
	if srv.Connect != nil {
		attempt, cancel := context.WithTimeout(ctx, 15*time.Second)
		e := srv.Connect(attempt, c.RemoteAddr())
		cancel()
		if e != nil {
			return e
		}
	}
	conn := tls.Server(c, srv.TLSConfig)
	if err := conn.HandshakeContext(ctx); err != nil {
		return err
	}
	s := session{cfg: srv, conn: conn, r: bufio.NewReaderSize(conn, maxLine), w: bufio.NewWriterSize(conn, 32*1024)}
	defer func() {
		if s.store != nil {
			_ = s.store.Close()
		}
	}()
	if err := s.line("* OK [CAPABILITY %s] IMAP ready", s.capabilities()); err != nil {
		return err
	}
	if err := s.flush(); err != nil {
		return err
	}
	for {
		timeout := 31 * time.Minute
		if s.store == nil {
			timeout = time.Minute
		}
		if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
			return err
		}
		args, err := s.readCommand()
		if err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return nil
			}
			s.line("* BYE Invalid, incomplete or oversized request")
			s.flush()
			return err
		}
		if len(args) < 2 || args[0].kind != atom || !validTag(args[0].value) || args[1].kind != atom {
			release(args)
			if err = s.line("* BAD Invalid command"); err != nil {
				return err
			}
			if err = s.flush(); err != nil {
				return err
			}
			continue
		}
		tag, cmd := args[0].value, args[1].upper()
		start := time.Now()
		if cmd == "LOGOUT" && len(args) == 2 {
			srv.observe(cmd, nil, nil, start)
			s.line("* BYE Closing connection")
			s.line("%s OK LOGOUT completed", tag)
			s.flush()
			return nil
		}
		op := srv.CommandTimeout
		if cmd == "IDLE" {
			op = 31 * time.Minute
		}
		deadline := time.Now().Add(op)
		_ = conn.SetDeadline(deadline)
		work, cancel := context.WithDeadline(ctx, deadline)
		s.tag, s.code = tag, ""
		err = s.dispatch(work, cmd, args[2:])
		if s.pendingFlags != nil && !errors.Is(err, ErrRevoked) && !errors.Is(err, ErrClosed) {
			if flagErr := s.flushFlags(); flagErr != nil {
				err = ErrClosed
			}
		}
		if s.delayed && s.selected != nil {
			s.delayed = false
			if highErr := s.highest(); highErr != nil {
				err = ErrClosed
			}
		}
		cancel()
		if s.failures >= 5 {
			err = ErrClosed
		}
		srv.observe(cmd, args[2:], err, start)
		release(args)
		if errors.Is(err, ErrClosed) || errors.Is(err, ErrRevoked) {
			s.line("* BYE Session closed")
			s.flush()
			return err
		}
		if err != nil {
			response := "NO [SERVERBUG] Request failed"
			switch {
			case errors.Is(err, ErrSyntax):
				response = "BAD Invalid command arguments"
			case errors.Is(err, ErrDenied):
				response = "NO [NOPERM] Permission denied"
			case errors.Is(err, ErrMissing):
				response = "NO [NONEXISTENT] Mailbox or message not found"
			case errors.Is(err, ErrConflict):
				response = "NO [ALREADYEXISTS] Name or state conflict"
			case errors.Is(err, ErrQuota):
				response = "NO [OVERQUOTA] Quota exceeded"
			case errors.Is(err, ErrMessage):
				response = "NO Invalid message"
			case errors.Is(err, ErrLimit):
				response = "NO [LIMIT] Request too large"
			case errors.Is(err, errAuth):
				response = "NO [AUTHENTICATIONFAILED] Login rejected"
			case errors.Is(err, errCTE):
				response = "NO [UNKNOWN-CTE] Unsupported transfer encoding"
			case errors.Is(err, errCharset):
				response = "NO [BADCHARSET (US-ASCII UTF-8)] Unsupported character set"
			case errors.Is(err, errCreate):
				response = "NO [TRYCREATE] Destination does not exist"
			}
			if e := s.line("%s %s", tag, response); e != nil {
				return e
			}
		} else {
			if e := s.line("%s OK %s%s completed", tag, s.code, cmd); e != nil {
				return e
			}
		}
		if err = s.flush(); err != nil {
			return err
		}
	}
}

func (s *session) write(v string) error { _, err := s.w.WriteString(v); return err }
func (s *session) line(f string, args ...any) error {
	_, err := fmt.Fprintf(s.w, f+"\r\n", args...)
	return err
}
func (s *session) flush() error { return s.w.Flush() }

var (
	errAuth    = errors.New("imap: login failed")
	errCTE     = errors.New("imap: unsupported transfer encoding")
	errCharset = errors.New("imap: unsupported charset")
	errCreate  = errors.New("imap: missing destination")
)

func (s *session) capabilities() string {
	caps := "IMAP4rev1 ID ENABLE UTF8=ACCEPT LITERAL- NAMESPACE UIDPLUS MOVE UNSELECT IDLE SPECIAL-USE ESEARCH SEARCHRES CHILDREN LIST-EXTENDED LIST-STATUS STATUS=SIZE"
	caps += " I18NLEVEL=1 PARTIAL"
	if _, ok := s.store.(ModSeqStore); ok {
		caps += " CONDSTORE"
		if _, ok := s.store.(ResyncStore); ok {
			caps += " QRESYNC"
		}
	}
	if s.cfg.BaseSubject != nil {
		caps += " SORT SORT=DISPLAY ESORT THREAD=ORDEREDSUBJECT THREAD=REFERENCES"
	}
	if !s.cfg.DisableRev2 {
		caps += " IMAP4rev2"
	}
	if s.store == nil {
		caps += " AUTH=PLAIN SASL-IR"
	}
	return caps
}

func (s *session) login(ctx context.Context, cmd string, args []token) error {
	var user, pwd string
	if cmd == "LOGIN" {
		if len(args) != 2 {
			return ErrSyntax
		}
		var err error
		if user, err = args[0].text(); err != nil {
			return err
		}
		if pwd, err = args[1].text(); err != nil {
			return err
		}
		if !ascii(user) || !ascii(pwd) {
			return ErrSyntax
		}
	} else {
		if len(args) < 1 || len(args) > 2 || args[0].upper() != "PLAIN" {
			return ErrSyntax
		}
		var response string
		if len(args) == 1 {
			if s.write("+ \r\n") != nil || s.flush() != nil {
				return ErrClosed
			}
			v, err := wireLine(s.r)
			if err != nil {
				return ErrClosed
			}
			response = v
		} else {
			response = args[1].value
		}
		if len(response) > 4096 {
			return ErrLimit
		}
		b, err := base64.StdEncoding.Strict().DecodeString(response)
		if err != nil {
			return ErrSyntax
		}
		parts := strings.Split(string(b), "\x00")
		if len(parts) != 3 || parts[0] != "" && parts[0] != parts[1] {
			return ErrSyntax
		}
		user, pwd = parts[1], parts[2]
	}
	if user == "" || pwd == "" || len(user) > 1024 || len(pwd) > 1024 || !safe(user) || strings.ContainsAny(pwd, "\r\n\x00") {
		return ErrSyntax
	}
	store, err := s.cfg.Authenticate(ctx, s.conn.RemoteAddr(), user, pwd)
	if err != nil || store == nil {
		s.failures++
		return errAuth
	}
	s.store = store
	s.code = "[CAPABILITY " + s.capabilities() + "] "
	return nil
}

// Map untrusted input to a small command vocabulary before passing it
// to any instrumentation. UID commands share their base command's label.
func (srv Server) observe(cmd string, args []token, err error, start time.Time) {
	if srv.Observe == nil {
		return
	}
	if cmd == "UID" && len(args) > 0 {
		switch sub := args[0].upper(); sub {
		case "FETCH", "STORE", "SEARCH", "SORT", "THREAD", "COPY", "MOVE", "EXPUNGE":
			cmd = sub
		}
	}
	switch cmd {
	case "CAPABILITY", "NOOP", "LOGOUT", "ID", "ENABLE", "NAMESPACE", "LOGIN", "AUTHENTICATE",
		"SELECT", "EXAMINE", "CREATE", "DELETE", "RENAME", "SUBSCRIBE", "UNSUBSCRIBE",
		"LIST", "LSUB", "STATUS", "APPEND", "CHECK", "CLOSE", "UNSELECT", "EXPUNGE", "SEARCH",
		"SORT", "THREAD", "FETCH", "STORE", "COPY", "MOVE", "IDLE":
	default:
		cmd = "OTHER"
	}
	status := "OK"
	switch {
	case errors.Is(err, ErrClosed) || errors.Is(err, ErrRevoked):
		status = "BYE"
	case errors.Is(err, ErrSyntax):
		status = "BAD"
	case err != nil:
		status = "NO"
	}
	srv.Observe(cmd, status, time.Since(start))
}
