package imap

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type quiet struct{ net.Conn }

func (quiet) RemoteAddr() net.Addr { return &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 993} }

// replay feeds a script of commands to a session without a network and
// applies the same bookkeeping as the serving loop.
func replay(t testing.TB, script string, versioned bool) {
	b := fixture()
	for _, raw := range []string{plain, multipart, utf8Mail, indexedRaw, plain} {
		if _, e := b.Append(context.Background(), "INBOX", Delivery{Body: strings.NewReader(raw), Size: int64(len(raw)), Date: time.Unix(1700000000, 0)}); e != nil {
			t.Fatal(e)
		}
	}
	var store Store = b
	if versioned {
		for _, f := range b.boxes {
			f.HighestModSeq = 1
			for i := range f.entries {
				f.HighestModSeq++
				f.entries[i].ModSeq = f.HighestModSeq
			}
		}
		store = &versions{backend: b, removed: map[uint32]int64{}}
	}
	cfg, err := Server{TLSConfig: &tls.Config{}, BaseSubject: fixtureBaseSubject, TempDir: t.TempDir(),
		Authenticate: func(context.Context, net.Addr, string, string) (Store, error) { return store, nil }}.defaults()
	if err != nil {
		t.Fatal(err)
	}
	s := session{cfg: cfg, conn: quiet{}, r: bufio.NewReaderSize(strings.NewReader(script), maxLine), w: bufio.NewWriter(io.Discard)}
	for range 64 {
		args, e := s.readCommand()
		if e != nil {
			return
		}
		if len(args) < 2 || args[0].kind != atom || !validTag(args[0].value) || args[1].kind != atom {
			release(args)
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		s.tag, s.code = args[0].value, ""
		e = s.dispatch(ctx, args[1].upper(), args[2:])
		if s.pendingFlags != nil && !errors.Is(e, ErrRevoked) && !errors.Is(e, ErrClosed) {
			if s.flushFlags() != nil {
				e = ErrClosed
			}
		}
		if s.delayed && s.selected != nil {
			s.delayed = false
			if s.highest() != nil {
				e = ErrClosed
			}
		}
		cancel()
		release(args)
		if errors.Is(e, ErrClosed) || errors.Is(e, ErrRevoked) || errors.Is(e, context.DeadlineExceeded) {
			return
		}
	}
}

var sessionScripts = []string{
	"a LOGIN user pass\nb SELECT INBOX\nc FETCH 1:* (FLAGS UID INTERNALDATE RFC822.SIZE ENVELOPE BODYSTRUCTURE BODY)\nd UID FETCH 1:* (BODY.PEEK[HEADER.FIELDS (TO FROM)]<1.200> BODY[TEXT] BODY[2.HEADER] BODY[2.1] BODY[3.MIME])\ne CLOSE",
	"a LOGIN user pass\nb SELECT INBOX\nc FETCH 2 (BINARY.PEEK[1] BINARY.SIZE[1] BINARY[3]<1.2>)\nd UID FETCH 1:* FAST (PARTIAL -2:-1)\ne FETCH $ UID\nf UID FETCH 1,4,260 BODY.PEEK[HEADER]<0.4>",
	"a LOGIN user pass\nb SELECT INBOX\nc SEARCH RETURN (MIN MAX COUNT ALL SAVE) OR SEEN NOT (SUBJECT nested TO b) SINCE 1-Jan-2020 LARGER 1\nd UID SEARCH RETURN (PARTIAL -2:-1 COUNT) BODY story\ne SEARCH CHARSET UTF-8 HEADER X-Duplicate a\nf SEARCH OR $ 3\ng UID SEARCH UID $",
	"a LOGIN user pass\nb SELECT INBOX\nc SORT (REVERSE DATE SUBJECT FROM TO CC SIZE ARRIVAL DISPLAYFROM DISPLAYTO) UTF-8 ALL\nd UID SORT RETURN (MIN MAX PARTIAL -3:-2 SAVE) (REVERSE ARRIVAL) UTF-8 ALL\ne THREAD REFERENCES UTF-8 ALL\nf UID THREAD ORDEREDSUBJECT US-ASCII NOT DELETED",
	"a LOGIN user pass\nb SELECT INBOX\nc STORE 1:3 +FLAGS.SILENT (\\Seen \\Deleted custom)\nd STORE 2 -FLAGS (\\Deleted)\ne UID STORE 1:* FLAGS ()\nf STORE 1 +FLAGS (\\Deleted)\ng EXPUNGE\nh UID EXPUNGE 2,5\ni NOOP\nj CHECK",
	"a LOGIN user pass\nb SELECT INBOX\nc COPY 1:2 \"Accounts/team/Archive\"\nd UID MOVE 3 \"&BBIERQRWBDQEPQRW- &- news\"\ne COPY 1 Missing\nf UNSELECT\ng STATUS INBOX (MESSAGES UNSEEN DELETED SIZE UIDNEXT UIDVALIDITY HIGHESTMODSEQ)",
	"a LOGIN user pass\nb LIST \"\" \"*\" RETURN (STATUS (MESSAGES UNSEEN DELETED SIZE) CHILDREN SUBSCRIBED SPECIAL-USE)\nc LIST (SUBSCRIBED RECURSIVEMATCH) \"\" (\"%\" \"Accounts/*\")\nd LSUB \"\" *\ne NAMESPACE\nf CREATE new\ng RENAME INBOX other\nh DELETE INBOX\ni SUBSCRIBE INBOX\nj UNSUBSCRIBE INBOX\nk ID (\"name\" \"x\")\nl ID NIL",
	"a LOGIN user pass\nb ENABLE QRESYNC CONDSTORE UTF8=ACCEPT IMAP4rev2\nc SELECT INBOX (QRESYNC (11 2 1:999 (1:2,4 1,3,5)))\nd UID FETCH 1:* FLAGS (CHANGEDSINCE 3 VANISHED)\ne STORE 1:3 (UNCHANGEDSINCE 2) +FLAGS (\\Deleted)\nf EXPUNGE\ng SEARCH MODSEQ 3\nh FETCH 1:* (MODSEQ) (CHANGEDSINCE 1)\ni EXAMINE INBOX (CONDSTORE)",
	"a AUTHENTICATE PLAIN AHVzZXIAcGFzcw==\nb APPEND INBOX (\\Seen) \"21-Dec-2026 12:00:00 +0200\" {22}\nSubject: x\r\n\r\nbody text\nc APPEND INBOX {5+}\nabcde\nd SELECT INBOX\ne IDLE\nDONE\nf LOGOUT",
	"a CAPABILITY\nb NOOP\nc STARTTLS\nd LOGIN {4}\nuser {4}\npass\ne SELECT \"INBOX\"\nf FETCH 1 (BODY[HEADER.FIELDS.NOT (SUBJECT)] RFC822 RFC822.HEADER RFC822.TEXT)\ng FETCH 9:1 FULL\nh UID FETCH *:1 ALL",
}

// FuzzSession drives whole command sequences through the parser and every
// command handler. Nothing a peer sends may panic or hang a session.
func FuzzSession(f *testing.F) {
	for _, script := range sessionScripts {
		f.Add(script, false)
		f.Add(script, true)
	}
	f.Fuzz(func(t *testing.T, script string, versioned bool) {
		if len(script) > 4096 {
			return
		}
		replay(t, strings.ReplaceAll(strings.ReplaceAll(script, "\r\n", "\n"), "\n", "\r\n"), versioned)
	})
}

func TestSessionScripts(t *testing.T) {
	for _, script := range sessionScripts {
		for _, versioned := range []bool{false, true} {
			replay(t, strings.ReplaceAll(strings.ReplaceAll(script, "\r\n", "\n"), "\n", "\r\n"), versioned)
		}
	}
}

func benchSession(b *testing.B, messages int, commands string) {
	store := fixture()
	for i := range messages {
		raw := "Date: Mon, 21 Dec 2026 12:00:00 +0200\r\nFrom: Reporter <reporter@news.example>\r\nTo: team@corp.example\r\nSubject: Report\r\nMessage-ID: <" + num(uint32(i)) + "@news.example>\r\n\r\nLong story.\r\n"
		flags := Flags(i % 4)
		if _, e := store.Append(context.Background(), "INBOX", Delivery{Body: strings.NewReader(raw), Size: int64(len(raw)), Flags: flags, Keywords: []string{"$label1"}, Date: time.Unix(1700000000+int64(i), 0)}); e != nil {
			b.Fatal(e)
		}
	}
	cfg, err := Server{TLSConfig: &tls.Config{}, BaseSubject: fixtureBaseSubject, TempDir: b.TempDir(),
		Authenticate: func(context.Context, net.Addr, string, string) (Store, error) { return store, nil }}.defaults()
	if err != nil {
		b.Fatal(err)
	}
	s := session{cfg: cfg, conn: quiet{}, w: bufio.NewWriterSize(io.Discard, 32*1024), store: store}
	run := func(line string) {
		args, e := tokens(line, nil)
		if e != nil {
			b.Fatal(e)
		}
		s.tag, s.code = args[0].value, ""
		if e = s.dispatch(context.Background(), args[1].upper(), args[2:]); e != nil {
			b.Fatal(line, e)
		}
	}
	run("a SELECT INBOX")
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for line := range strings.SplitSeq(commands, "\n") {
			run(line)
		}
	}
}

func BenchmarkFetchFlags(b *testing.B) {
	benchSession(b, 20000, "a UID FETCH 1:* (FLAGS)")
}

func BenchmarkFetchMetadata(b *testing.B) {
	benchSession(b, 20000, "a FETCH 1:* (UID FLAGS INTERNALDATE RFC822.SIZE)")
}

func BenchmarkFetchEnvelope(b *testing.B) {
	benchSession(b, 2000, "a FETCH 1:* (ENVELOPE BODY.PEEK[HEADER.FIELDS (SUBJECT FROM)])")
}

func BenchmarkSearchMetadata(b *testing.B) {
	benchSession(b, 20000, "a UID SEARCH UNSEEN SINCE 1-Jan-2020 NOT KEYWORD $label2 SMALLER 100000")
}

func BenchmarkSearchHeader(b *testing.B) {
	benchSession(b, 2000, "a SEARCH FROM reporter SUBJECT report SENTSINCE 1-Jan-2020")
}

// start serves the fixture with an adjusted configuration and returns a
// dialer for raw sessions plus the function that shuts the server down.
func start(t *testing.T, adjust func(*Server), wrap func(net.Listener) net.Listener) (func() *peer, func() error) {
	t.Helper()
	web := httptest.NewTLSServer(nil)
	cert := web.TLS.Certificates[0]
	pool := x509.NewCertPool()
	pool.AddCert(web.Certificate())
	web.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b := fixture()
	srv := Server{TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}}, TempDir: t.TempDir(),
		Authenticate: func(context.Context, net.Addr, string, string) (Store, error) { return b, nil }}
	if adjust != nil {
		adjust(&srv)
	}
	var serving net.Listener = ln
	if wrap != nil {
		serving = wrap(ln)
	}
	ctx, cancel := context.WithCancel(context.Background())
	end := make(chan error, 1)
	go func() { end <- srv.Serve(ctx, serving) }()
	stopped := false
	stop := func() error {
		if stopped {
			return nil
		}
		stopped = true
		cancel()
		return <-end
	}
	t.Cleanup(func() { _ = stop() })
	dial := func() *peer {
		t.Helper()
		conn, e := tls.Dial("tcp", ln.Addr().String(), &tls.Config{RootCAs: pool})
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		p := &peer{t, conn, bufio.NewReader(conn), b}
		if v, e := p.in.ReadString('\n'); e != nil || !strings.HasPrefix(v, "* OK ") {
			t.Fatal(v, e)
		}
		return p
	}
	return dial, stop
}

type passing struct{}

func (passing) Error() string   { return "too many open files" }
func (passing) Temporary() bool { return true }
func (passing) Timeout() bool   { return false }

type stumbling struct {
	net.Listener
	failures atomic.Int32
}

func (l *stumbling) Accept() (net.Conn, error) {
	if l.failures.Add(1) <= 3 {
		return nil, passing{}
	}
	return l.Listener.Accept()
}

func TestTemporaryAcceptError(t *testing.T) {
	var ln *stumbling
	dial, stop := start(t, nil, func(inner net.Listener) net.Listener {
		ln = &stumbling{Listener: inner}
		return ln
	})
	dial().want("LOGIN user pass", "z0 OK")
	if n := ln.failures.Load(); n < 4 {
		t.Fatal("accept was not retried", n)
	}
	if e := stop(); e != nil {
		t.Fatal(e)
	}
}

func TestShutdownNotice(t *testing.T) {
	dial, stop := start(t, nil, nil)
	waiting, idling := dial(), dial()
	waiting.want("LOGIN user pass", "z0 OK")
	idling.want("LOGIN user pass", "z0 OK")
	idling.want("SELECT INBOX", "z0 OK")
	if _, e := fmt.Fprint(idling.conn, "z1 IDLE\r\n"); e != nil {
		t.Fatal(e)
	}
	if v, e := idling.in.ReadString('\n'); e != nil || !strings.HasPrefix(v, "+") {
		t.Fatal(v, e)
	}
	began := time.Now()
	if e := stop(); e != nil {
		t.Fatal(e)
	}
	if time.Since(began) > 3*time.Second {
		t.Fatal("slow shutdown", time.Since(began))
	}
	for _, p := range []*peer{waiting, idling} {
		rest, _ := io.ReadAll(p.in)
		if !strings.Contains(string(rest), "* BYE Server shutting down\r\n") {
			t.Fatalf("no shutdown notice: %q", rest)
		}
	}
}

func TestAutologout(t *testing.T) {
	dial, _ := start(t, func(srv *Server) { srv.preauth = 150 * time.Millisecond }, nil)
	silent := dial()
	if rest, _ := io.ReadAll(silent.in); !strings.Contains(string(rest), "* BYE Autologout") {
		t.Fatalf("no reason for the timeout: %q", rest)
	}
	// Commands without a login cannot extend the anonymous phase forever.
	busy := dial()
	began := time.Now()
	for {
		if _, e := fmt.Fprint(busy.conn, "z0 NOOP\r\n"); e != nil {
			break
		}
		line, e := busy.in.ReadString('\n')
		if e != nil || strings.HasPrefix(line, "* BYE") {
			break
		}
		if time.Since(began) > 3*time.Second {
			t.Fatal("anonymous session kept its slot")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// An authenticated session is not subject to the login limit.
	user := dial()
	user.want("LOGIN user pass", "z0 OK")
	time.Sleep(600 * time.Millisecond)
	user.want("NOOP", "z0 OK")
}

// A smaller limit for new mail must not hide larger messages stored before.
func TestAppendLimit(t *testing.T) {
	for _, tc := range []struct{ bytes, limit, want int64 }{{4000, 1000, 1000}, {1000, 0, 1000}, {1000, 4000, 1000}} {
		dial, _ := start(t, func(srv *Server) { srv.MaxBytes, srv.MaxAppend = tc.bytes, tc.limit }, nil)
		p := dial()
		p.want("LOGIN user pass", "z0 OK", fmt.Sprintf("APPENDLIMIT=%d", tc.want))
		p.want("STATUS INBOX (APPENDLIMIT)", fmt.Sprintf("(APPENDLIMIT %d)", tc.want))
		p.want(fmt.Sprintf("APPEND INBOX {%d}", tc.want+1), "z0 NO [TOOBIG]")
		p.want("NOOP", "z0 OK")
	}
}

func TestLiteralRefusal(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	dial, _ := start(t, func(srv *Server) {
		srv.MaxBytes = 1000
		srv.Observe = func(cmd, status string, _ time.Duration) {
			mu.Lock()
			seen = append(seen, cmd+"/"+status)
			mu.Unlock()
		}
	}, nil)
	p := dial()
	// Before login the announced message is never read.
	p.want("APPEND INBOX {10}", "z0 NO [NOPERM]")
	p.want("LOGIN user pass", "z0 OK", "APPENDLIMIT=1000")
	p.want("STATUS INBOX (APPENDLIMIT MESSAGES)", "(APPENDLIMIT 1000 MESSAGES 0)")
	p.want("APPEND INBOX {1001}", "z0 NO [TOOBIG]")
	p.want("SELECT INBOX", "z0 OK")
	p.want("SEARCH SUBJECT {9000}", "z0 NO [LIMIT]")
	p.want("NOOP", "z0 OK")
	mu.Lock()
	got := strings.Join(seen, " ")
	mu.Unlock()
	if got != "APPEND/NO LOGIN/OK STATUS/OK APPEND/NO SELECT/OK SEARCH/NO NOOP/OK" {
		t.Fatal(got)
	}
	// Octets already on the way cannot be skipped, so the session ends.
	if _, e := fmt.Fprint(p.conn, "z1 APPEND INBOX {1001+}\r\n"); e != nil {
		t.Fatal(e)
	}
	if rest, _ := io.ReadAll(p.in); !strings.HasPrefix(string(rest), "* BYE ") {
		t.Fatalf("%q", rest)
	}
}

func TestSets(t *testing.T) {
	if got := sets(nil); got != nil {
		t.Fatal(got)
	}
	if got := sets([]uint32{1, 2, 3, 7, 9, 10}); len(got) != 1 || got[0] != "1:3,7,9:10" {
		t.Fatal(got)
	}
	var ids []uint32
	for i := uint32(1); i < 40000; i += 2 {
		ids = append(ids, i)
	}
	var back []uint32
	parts := sets(ids)
	for _, part := range parts {
		if len(part) > setLimit || strings.HasPrefix(part, ",") || strings.HasSuffix(part, ",") {
			t.Fatal(len(part), part[:20])
		}
		spans, e := numbers(part, 0, false)
		if e != nil {
			t.Fatal(e)
		}
		for _, v := range spans {
			back = append(back, v.lo)
		}
	}
	if len(parts) < 2 || len(back) != len(ids) || back[len(back)-1] != ids[len(ids)-1] {
		t.Fatal(len(parts), len(back))
	}
}

func TestLongSelection(t *testing.T) {
	addr, opts, _ := serveTest(t)
	ctx := t.Context()
	c, e := Dial(ctx, addr, opts)
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	if e = c.Login(ctx, "user", "pass"); e != nil {
		t.Fatal(e)
	}
	for range 3 {
		if _, e = c.Append(ctx, "INBOX", Delivery{Body: strings.NewReader(plain), Size: int64(len(plain))}); e != nil {
			t.Fatal(e)
		}
	}
	if _, e = c.Select(ctx, "INBOX", false); e != nil {
		t.Fatal(e)
	}
	ids := []uint32{1, 2, 3}
	for i := uint32(5); i < 40000; i += 2 {
		ids = append(ids, i)
	}
	var got []uint32
	if e = c.Fetch(ctx, ids, func(m Entry, _ io.Reader) error { got = append(got, m.UID); return nil }); e != nil || len(got) != 3 {
		t.Fatal(got, e)
	}
	if e = c.StoreFlags(ctx, ids, Update{Mode: Add, Flags: Deleted}); e != nil {
		t.Fatal(e)
	}
	if e = c.Copy(ctx, ids, "Accounts/team/Archive", false); e != nil {
		t.Fatal(e)
	}
	if e = c.Expunge(ctx, ids); e != nil {
		t.Fatal(e)
	}
	if left, err := c.UIDs(ctx, 1); err != nil || len(left) != 0 {
		t.Fatal(left, err)
	}
	// A request that cannot be sent leaves the connection usable.
	if e = c.Copy(ctx, []uint32{1}, "Bad\nname", false); !errors.Is(e, ErrSyntax) {
		t.Fatal(e)
	}
	if _, e = c.run(ctx, "NOOP"+strings.Repeat(" ", maxLine), nil, nil); !errors.Is(e, ErrSyntax) {
		t.Fatal(e)
	}
	if e = c.Noop(ctx); e != nil {
		t.Fatal(e)
	}
}

func TestFetchQuotedBody(t *testing.T) {
	near, far := net.Pipe()
	defer near.Close()
	defer far.Close()
	c := &Client{conn: near, opts: ClientOptions{MaxBytes: 1 << 20, Timeout: 2 * time.Second, TempDir: t.TempDir()},
		r: bufio.NewReaderSize(near, maxLine), w: bufio.NewWriterSize(near, 32*1024)}
	go func() {
		line, e := bufio.NewReader(far).ReadString('\n')
		if e != nil {
			return
		}
		tag, _, _ := strings.Cut(line, " ")
		fmt.Fprintf(far, "* 1 FETCH (BODY[] \"Subject: x\" UID 7 FLAGS (\\Seen \\Recent))\r\n* 2 FETCH (UID 8 BODY[] NIL)\r\n%s ok done\r\n", tag)
	}()
	var text string
	var entry Entry
	e := c.Fetch(t.Context(), []uint32{7, 8}, func(m Entry, r io.Reader) error {
		b, err := io.ReadAll(r)
		entry, text = m, string(b)
		return err
	})
	if e != nil || text != "Subject: x" || entry.UID != 7 || entry.Size != 10 || entry.Flags != Seen {
		t.Fatal(e, text, entry)
	}
}

func TestLegacyStructure(t *testing.T) {
	raw := "Content-Type: text/plain\r\nContent-Transfer-Encoding: \xd0\xb1\r\nContent-Language: uk, \xd1\x97\r\n\r\nbody\r\n"
	p := connect(t)
	if _, e := p.b.Append(t.Context(), "INBOX", Delivery{Body: strings.NewReader(raw), Size: int64(len(raw)), Date: time.Now()}); e != nil {
		t.Fatal(e)
	}
	p.want("SELECT INBOX", "z0 OK")
	if reply := p.want("FETCH 1 BODYSTRUCTURE", `("uk" "=?utf-8?q?=D1=97?=")`); !ascii(reply) {
		t.Fatalf("eight-bit data in a legacy session: %q", reply)
	}
	p.want("UNSELECT", "z0 OK")
	p.want("ENABLE UTF8=ACCEPT", "z0 OK")
	p.want("SELECT INBOX", "z0 OK")
	p.want("FETCH 1 BODYSTRUCTURE", "\"\xd1\x97\"")
}

// A UID repeated far apart in a long selection is still acted on once.
func TestLongSelectionWithRepeats(t *testing.T) {
	if got := sets([]uint32{4, 4, 2, 3, 2, 4}); len(got) != 1 || got[0] != "4,2:3" {
		t.Fatal(got)
	}
	addr, opts, _ := serveTest(t)
	ctx := t.Context()
	c, e := Dial(ctx, addr, opts)
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	if e = c.Login(ctx, "user", "pass"); e != nil {
		t.Fatal(e)
	}
	if _, e = c.Append(ctx, "INBOX", Delivery{Body: strings.NewReader(plain), Size: int64(len(plain))}); e != nil {
		t.Fatal(e)
	}
	if _, e = c.Select(ctx, "INBOX", false); e != nil {
		t.Fatal(e)
	}
	ids := []uint32{1}
	for i := uint32(3); i < 2600; i += 2 {
		ids = append(ids, i)
	}
	ids = append(ids, 1)
	if len(sets(ids)) < 2 {
		t.Fatal("the selection fits one command")
	}
	if e = c.Copy(ctx, ids, "Accounts/team/Archive", false); e != nil {
		t.Fatal(e)
	}
	var got []uint32
	if e = c.Fetch(ctx, ids, func(m Entry, _ io.Reader) error { got = append(got, m.UID); return nil }); e != nil || len(got) != 1 {
		t.Fatal(got, e)
	}
	if e = c.Noop(ctx); e != nil {
		t.Fatal(e)
	}
	if ids[len(ids)-1] != 1 || len(ids) != 1301 {
		t.Fatal("the selection was changed")
	}
	if _, e = c.Select(ctx, "Accounts/team/Archive", false); e != nil {
		t.Fatal(e)
	}
	if copied, err := c.UIDs(ctx, 1); err != nil || len(copied) != 1 {
		t.Fatal(copied, err)
	}
}
