package imap

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestClientRevision(t *testing.T) {
	addr, opts, _ := serveTest(t)
	opts.PreferRev2 = true
	ctx := t.Context()
	c, err := Dial(ctx, addr, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err = c.Login(ctx, "user", "pass"); err != nil || !c.Rev2() {
		t.Fatal(err)
	}
	boxes, err := c.List(ctx)
	if err != nil || !slices.ContainsFunc(boxes, func(b Mailbox) bool { return b.Name == "Вхідні & news" }) {
		t.Fatal(boxes, err)
	}
	for range 3 {
		_, err = c.Append(ctx, "Вхідні & news", Delivery{Body: strings.NewReader(utf8Mail), Size: int64(len(utf8Mail))})
		if err != nil {
			t.Fatal(err)
		}
	}
	box, err := c.Select(ctx, "Вхідні & news", false)
	if err != nil || box.Messages != 3 {
		t.Fatal(box, err)
	}
	if ids, e := c.UIDs(ctx, 2); e != nil || !slices.Equal(ids, []uint32{2, 3}) {
		t.Fatal(ids, e)
	}
	if ids, e := c.UIDs(ctx, 4); e != nil || len(ids) != 0 {
		t.Fatal(ids, e)
	}
	if err = c.Copy(ctx, []uint32{2}, "INBOX", false); err != nil {
		t.Fatal(err)
	}
	box, err = c.Select(ctx, "INBOX", true)
	if err != nil || box.Messages != 1 {
		t.Fatal(box, err)
	}
}

func TestUIDRanges(t *testing.T) {
	for _, tc := range []struct {
		line   string
		count  int
		result []uint32
		fail   error
	}{
		{`(TAG "test") UID ALL 3:1,2,9:10 COUNT 5`, 20, []uint32{2, 3, 9, 10}, nil},
		{"UID ALL 4294967295", 1, []uint32{4294967295}, nil},
		{"UID ALL 1:4294967295", 100, nil, ErrLimit},
		{"UID ALL 1,2:4", 2, nil, ErrLimit},
		{"UID COUNT 0", 5, nil, nil},
		{"UID", 5, nil, nil},
		{"ALL 1:4", 5, nil, ErrSyntax},
		{"UID ALL 1:*", 5, nil, ErrSyntax},
		{"UID ALL 1,4 ALL 5", 5, nil, ErrSyntax},
		{"UID ALL", 5, nil, ErrSyntax},
	} {
		args, e := tokens(tc.line, nil)
		if e != nil {
			t.Fatal(e)
		}
		ids, e := searchUIDs(args, 2, tc.count)
		if !errors.Is(e, tc.fail) || !slices.Equal(ids, tc.result) {
			t.Fatalf("%s: %v %v", tc.line, ids, e)
		}
	}
}

func TestStartTLS(t *testing.T) {
	web := httptest.NewTLSServer(nil)
	defer web.Close()
	trust := x509.NewCertPool()
	trust.AddCert(web.Certificate())
	for _, mode := range []string{"tls", "missing", "mismatch", "refused"} {
		t.Run(mode, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			done := make(chan error, 1)
			go func() {
				conn, e := listener.Accept()
				if e != nil {
					done <- e
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
				r := bufio.NewReader(conn)
				_, _ = fmt.Fprint(conn, "* OK local server\r\n")
				secure := false
				for {
					line, e := wireLine(r)
					if e != nil {
						if mode == "refused" || mode == "missing" {
							e = nil
						}
						done <- e
						return
					}
					tag, cmd, _ := strings.Cut(line, " ")
					switch {
					case cmd == "CAPABILITY":
						caps := "IMAP4rev1"
						if !secure && mode != "missing" {
							caps += " STARTTLS LOGINDISABLED"
						}
						_, _ = fmt.Fprintf(conn, "* CAPABILITY %s\r\n%s OK capabilities\r\n", caps, tag)
					case !secure && cmd == "STARTTLS":
						if mode == "refused" {
							_, _ = fmt.Fprintf(conn, "%s NO unavailable\r\n", tag)
							continue
						}
						_, _ = fmt.Fprintf(conn, "%s OK proceed\r\n", tag)
						tlsConn := tls.Server(conn, web.TLS)
						if e = tlsConn.Handshake(); e != nil {
							if mode == "mismatch" {
								e = nil
							}
							done <- e
							return
						}
						conn = tlsConn
						r.Reset(conn)
						secure = true
					case secure && strings.HasPrefix(cmd, "LOGIN "):
						_, _ = fmt.Fprintf(conn, "%s OK now signed in\r\n", tag)
					case secure && cmd == "NOOP":
						_, _ = fmt.Fprintf(conn, "%s OK command complete\r\n", tag)
						done <- nil
						return
					default:
						done <- errors.New("unexpected command or credentials before TLS")
						return
					}
				}
			}()
			cfg := &tls.Config{RootCAs: trust}
			if mode == "mismatch" {
				cfg.ServerName = "untrusted.test"
			}
			opts := ClientOptions{TLSConfig: cfg, StartTLS: true, PreferRev2: true, Timeout: 2 * time.Second}
			c, e := Dial(t.Context(), listener.Addr().String(), opts)
			if mode == "tls" {
				if e != nil {
					t.Fatal(e)
				}
				defer c.Close()
				if e = c.Login(t.Context(), "user", "pass"); e != nil || c.Rev2() {
					t.Fatal(e)
				}
				if e = c.Noop(t.Context()); e != nil {
					t.Fatal(e)
				}
			} else if e == nil || c != nil {
				t.Fatal("accepted failed upgrade")
			}
			if e := <-done; e != nil {
				t.Fatal(e)
			}
		})
	}
}
