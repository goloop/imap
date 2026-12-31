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
	"strconv"
	"strings"
	"sync"
	"time"
)

// Server listens for IMAP over implicit TLS. No command or password is
// logged by this package.
type Server struct {
	TLSConfig *tls.Config
	// Authenticate returns a new session-specific Store. Return ErrDenied
	// for wrong credentials, ErrLimit for too many attempts, ErrExpired or
	// ErrDisabled for a verified user who may not log in. Any other error
	// is reported to the peer as a temporary failure, without its text.
	// A nil Store without an error also means wrong credentials.
	Authenticate func(context.Context, net.Addr, string, string) (Store, error)
	Connect      func(context.Context, net.Addr) error
	// MaxBytes limits a stored message that clients may read.
	MaxBytes int64
	// MaxAppend limits a new message sent with APPEND and is advertised as
	// APPENDLIMIT. Zero means MaxBytes, and a larger value is reduced to it.
	// Set it when older messages may exceed the size accepted today.
	MaxAppend      int64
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

	preauth time.Duration // idle limit before login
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
	if srv.MaxAppend <= 0 || srv.MaxAppend > srv.MaxBytes {
		srv.MaxAppend = srv.MaxBytes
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
	if srv.preauth <= 0 {
		srv.preauth = time.Minute
	}
	return srv, nil
}

// Serve owns ln. Cancellation shuts down the listener and existing sessions.
// A waiting session receives BYE at once. A running command has five seconds
// to observe its cancelled context. A passing accept failure is retried.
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
	var delay time.Duration
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if !temporary(err) {
				return err
			}
			// Descriptor or buffer exhaustion passes. Do not end the service.
			delay = min(max(2*delay, 5*time.Millisecond), time.Second)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(delay):
			}
			continue
		}
		delay = 0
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

func temporary(err error) bool {
	var t interface {
		Temporary() bool
		Timeout() bool
	}
	return errors.As(err, &t) && t.Temporary() && !t.Timeout()
}

// gate coordinates shutdown with one session. Only a session waiting for
// a command can take an unsolicited BYE from another goroutine. Every
// other write belongs to the session itself.
type gate struct {
	mu      sync.Mutex
	conn    net.Conn
	down    bool
	waiting bool
	done    chan struct{}
}

func (g *gate) enter() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.waiting = !g.down
	return g.waiting
}

func (g *gate) leave() {
	g.mu.Lock()
	g.waiting = false
	g.mu.Unlock()
}

func (g *gate) ready(conn net.Conn) {
	g.mu.Lock()
	g.conn = conn
	g.mu.Unlock()
}

func (g *gate) shut(raw net.Conn) {
	g.mu.Lock()
	g.down = true
	conn, waiting := g.conn, g.waiting
	if waiting {
		_ = conn.SetWriteDeadline(time.Now().Add(farewell))
		_, _ = io.WriteString(conn, "* BYE Server shutting down\r\n")
	}
	g.mu.Unlock()
	if conn != nil && !waiting {
		t := time.NewTimer(farewell)
		select {
		case <-g.done:
		case <-t.C:
		}
		t.Stop()
	}
	_ = raw.Close()
}

const farewell = 5 * time.Second

// refusal answers a command whose synchronizing literal was not accepted.
// The peer has sent nothing after the announcement, so the session goes on.
type refusal struct {
	tag, command string
	cause        error
}

func (r *refusal) Error() string { return r.cause.Error() }
func (r *refusal) Unwrap() error { return r.cause }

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
	scratch            []byte   // reused for one FETCH response row
}

func (srv Server) serve(ctx context.Context, c net.Conn) error {
	defer c.Close()
	g := &gate{done: make(chan struct{})}
	defer close(g.done)
	defer context.AfterFunc(ctx, func() { g.shut(c) })()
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
	g.ready(conn)
	// An anonymous peer cannot hold a connection slot with a trickle of
	// commands. The whole login phase is bounded as well as each wait.
	login := time.Now().Add(3 * srv.preauth)
	for {
		until := time.Now().Add(31 * time.Minute)
		if s.store == nil {
			until = time.Now().Add(srv.preauth)
			if until.After(login) {
				until = login
			}
		}
		if err := conn.SetDeadline(until); err != nil {
			return err
		}
		if !g.enter() {
			s.bye("Server shutting down")
			return nil
		}
		args, err := s.readCommand()
		g.leave()
		if err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return nil
			}
			var no *refusal
			if errors.As(err, &no) {
				srv.observe(no.command, nil, no.cause, time.Now())
				if err = s.line("%s %s", no.tag, failure(no.cause)); err != nil {
					return err
				}
				if err = s.flush(); err != nil {
					return err
				}
				continue
			}
			// The expired deadline covers writes too. Renew it for the reason.
			var slow net.Error
			if errors.As(err, &slow) && slow.Timeout() {
				s.bye("Autologout; idle for too long")
				return err
			}
			s.bye("Invalid, incomplete or oversized request")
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
		if ctx.Err() != nil {
			s.bye("Server shutting down")
			return nil
		}
		if errors.Is(err, ErrClosed) || errors.Is(err, ErrRevoked) {
			s.bye("Session closed")
			return err
		}
		if err != nil {
			if e := s.line("%s %s", tag, failure(err)); e != nil {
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

// failure maps an error to a tagged response without storage details.
func failure(err error) string {
	switch {
	case errors.Is(err, ErrSyntax):
		return "BAD Invalid command arguments"
	case errors.Is(err, ErrDenied):
		return "NO [NOPERM] Permission denied"
	case errors.Is(err, ErrMissing):
		return "NO [NONEXISTENT] Mailbox or message not found"
	case errors.Is(err, ErrConflict):
		return "NO [ALREADYEXISTS] Name or state conflict"
	case errors.Is(err, ErrQuota):
		return "NO [OVERQUOTA] Quota exceeded"
	case errors.Is(err, ErrMessage):
		return "NO Invalid message"
	case errors.Is(err, errTooBig):
		return "NO [TOOBIG] Message exceeds the size limit"
	case errors.Is(err, ErrLimit):
		return "NO [LIMIT] Request too large"
	case errors.Is(err, errAuth):
		return "NO [AUTHENTICATIONFAILED] Login rejected"
	case errors.Is(err, errAttempts):
		return "NO [LIMIT] Too many login attempts"
	case errors.Is(err, ErrUnavailable):
		return "NO [UNAVAILABLE] Temporary failure, try again later"
	case errors.Is(err, ErrExpired):
		return "NO [EXPIRED] Credentials have expired"
	case errors.Is(err, ErrDisabled):
		return "NO [CONTACTADMIN] Account is disabled"
	case errors.Is(err, errCTE):
		return "NO [UNKNOWN-CTE] Unsupported transfer encoding"
	case errors.Is(err, errCharset):
		return "NO [BADCHARSET (US-ASCII UTF-8)] Unsupported character set"
	case errors.Is(err, errCreate):
		return "NO [TRYCREATE] Destination does not exist"
	}
	return "NO [SERVERBUG] Request failed"
}

// bye announces the end of the session. A read deadline that has already
// passed must not also silence the explanation.
func (s *session) bye(text string) {
	_ = s.conn.SetWriteDeadline(time.Now().Add(farewell))
	_ = s.line("* BYE %s", text)
	_ = s.flush()
}

func (s *session) write(v string) error { _, err := s.w.WriteString(v); return err }
func (s *session) line(f string, args ...any) error {
	_, err := fmt.Fprintf(s.w, f+"\r\n", args...)
	return err
}
func (s *session) flush() error { return s.w.Flush() }

var (
	errAuth     = errors.New("imap: login failed")
	errAttempts = errors.New("imap: too many login attempts")
	errCTE      = errors.New("imap: unsupported transfer encoding")
	errCharset  = errors.New("imap: unsupported charset")
	errCreate   = errors.New("imap: missing destination")
	errTooBig   = fmt.Errorf("%w: message size", ErrLimit)
)

func (s *session) capabilities() string {
	caps := "IMAP4rev1 ID ENABLE UTF8=ACCEPT LITERAL- NAMESPACE UIDPLUS MOVE UNSELECT IDLE SPECIAL-USE ESEARCH SEARCHRES CHILDREN LIST-EXTENDED LIST-STATUS STATUS=SIZE"
	caps += " I18NLEVEL=1 PARTIAL APPENDLIMIT=" + strconv.FormatInt(s.cfg.MaxAppend, 10)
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
		return refused(err)
	}
	s.store = store
	s.code = "[CAPABILITY " + s.capabilities() + "] "
	return nil
}

// refused classifies an error from Authenticate. An unknown error is a
// failure of the backend and must not make the peer discard its password.
// It never ends the session, whatever it wraps.
func refused(err error) error {
	switch {
	case err == nil:
		return errAuth
	case errors.Is(err, ErrUnavailable):
		return ErrUnavailable
	case errors.Is(err, ErrExpired):
		return ErrExpired
	case errors.Is(err, ErrDisabled):
		return ErrDisabled
	case errors.Is(err, ErrLimit):
		return errAttempts
	case errors.Is(err, ErrDenied):
		return errAuth
	}
	return ErrUnavailable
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
