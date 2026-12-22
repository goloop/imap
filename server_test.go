package imap

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type folder struct {
	Mailbox
	entries []Entry
	files   map[uint32][]byte
}
type backend struct {
	mu       sync.Mutex
	boxes    map[string]*folder
	revision uint64
	denied   bool
}

func fixture() *backend {
	b := &backend{boxes: map[string]*folder{}, revision: 1}
	for i, name := range []string{"INBOX", "Вхідні & news", "Accounts/team/Archive"} {
		box := Mailbox{ID: name, Name: name, UIDValidity: uint32(11 + i), UIDNext: 1, Subscribed: true}
		if i == 2 {
			box.Use = "Archive"
		}
		b.boxes[name] = &folder{Mailbox: box, files: map[uint32][]byte{}}
	}
	return b
}

func (b *backend) Close() error { return nil }
func (b *backend) Check(context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.denied {
		return ErrRevoked
	}
	return nil
}
func (b *backend) Mailboxes(context.Context) ([]Mailbox, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var boxes []Mailbox
	for _, box := range b.boxes {
		m := box.Mailbox
		m.Messages = uint32(len(box.entries))
		for _, v := range box.entries {
			if v.Flags&Seen == 0 {
				m.Unseen++
			}
			if v.Flags&Deleted != 0 {
				m.Deleted++
			}
			m.Size += v.Size
		}
		boxes = append(boxes, m)
	}
	return boxes, nil
}
func (b *backend) Change(_ context.Context, change Change) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	box := b.boxes[change.Name]
	if box == nil {
		return ErrMissing
	}
	if change.Action == Subscribe || change.Action == Unsubscribe {
		box.Subscribed = change.Action == Subscribe
		return nil
	}
	return ErrDenied
}
func (b *backend) View(_ context.Context, id string, prev uint64) (View, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f := b.boxes[id]
	if f == nil {
		return View{}, ErrMissing
	}
	if prev == b.revision {
		return View{Unchanged: true}, nil
	}
	return View{Box: f.Mailbox, Revision: b.revision, Entries: slices.Clone(f.entries)}, nil
}

type bytesFile struct{ *bytes.Reader }

func (bytesFile) Close() error { return nil }
func (b *backend) Open(_ context.Context, id string, uid uint32) (Content, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	entry := b.boxes[id].files[uid]
	if entry == nil {
		return nil, ErrMissing
	}
	return bytesFile{bytes.NewReader(entry)}, nil
}
func (b *backend) Append(_ context.Context, id string, d Delivery) (uint32, error) {
	data, err := io.ReadAll(d.Body)
	if err != nil {
		return 0, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	f := b.boxes[id]
	if int64(len(data)) != d.Size {
		return 0, ErrMessage
	}
	uid := f.UIDNext
	f.UIDNext++
	f.entries = append(f.entries, Entry{UID: uid, Size: d.Size, Flags: d.Flags, Keywords: d.Keywords, Date: d.Date})
	f.files[uid] = data
	b.revision++
	return uid, nil
}
func (b *backend) StoreFlags(_ context.Context, id string, uids []uint32, d Update) ([]Entry, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f := b.boxes[id]
	var changed []Entry
	for i, m := range f.entries {
		if !slices.Contains(uids, m.UID) {
			continue
		}
		switch d.Mode {
		case Replace:
			m.Flags, m.Keywords = d.Flags, d.Keywords
		case Add:
			m.Flags |= d.Flags
			m.Keywords = append(slices.Clone(m.Keywords), d.Keywords...)
		case Remove:
			m.Flags &^= d.Flags
		}
		f.entries[i] = m
		changed = append(changed, m)
	}
	b.revision++
	return changed, nil
}
func (b *backend) Expunge(_ context.Context, id string, uids []uint32) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	f := b.boxes[id]
	f.entries = slices.DeleteFunc(f.entries, func(m Entry) bool {
		if slices.Contains(uids, m.UID) && m.Flags&Deleted != 0 {
			delete(f.files, m.UID)
			return true
		}
		return false
	})
	b.revision++
	return nil
}
func (b *backend) Copy(_ context.Context, src, dst string, ids []uint32, move bool) ([]Mapping, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f, d := b.boxes[src], b.boxes[dst]
	var pairs []Mapping
	for _, m := range f.entries {
		if !slices.Contains(ids, m.UID) {
			continue
		}
		pairs = append(pairs, Mapping{m.UID, d.UIDNext})
		d.files[d.UIDNext] = f.files[m.UID]
		m.UID = d.UIDNext
		d.UIDNext++
		d.entries = append(d.entries, m)
	}
	if move {
		f.entries = slices.DeleteFunc(f.entries, func(m Entry) bool {
			if slices.Contains(ids, m.UID) {
				delete(f.files, m.UID)
				return true
			}
			return false
		})
	}
	b.revision++
	return pairs, nil
}

func serveTest(t *testing.T) (string, ClientOptions, *backend) {
	t.Helper()
	return serveBackend(t, func(b *backend) Store { return b })
}
func serveBackend(t *testing.T, wrap func(*backend) Store) (string, ClientOptions, *backend) {
	t.Helper()
	// Use the standard library's local test certificate and trust anchor.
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
	temp := t.TempDir()
	srv := Server{BaseSubject: fixtureBaseSubject, TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}}, PollInterval: 10 * time.Millisecond, TempDir: temp,
		Authenticate: func(_ context.Context, _ net.Addr, user, pwd string) (Store, error) {
			if user != "user" || pwd != "pass" {
				return nil, ErrDenied
			}
			return wrap(b), nil
		}}
	ctx, cancel := context.WithCancel(context.Background())
	end := make(chan error, 1)
	go func() { end <- srv.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if e := <-end; e != nil {
			t.Error(e)
		}
		files, e := os.ReadDir(temp)
		if e != nil || len(files) != 0 {
			t.Error("temporary files left behind", files, e)
		}
	})
	return ln.Addr().String(), ClientOptions{TLSConfig: &tls.Config{RootCAs: pool}, TempDir: temp, Timeout: 2 * time.Second}, b
}

func TestClient(t *testing.T) {
	addr, opts, b := serveTest(t)
	ctx := t.Context()
	client, e := Dial(ctx, addr, opts)
	if e != nil {
		t.Fatal(e)
	}
	defer client.Close()
	if e = client.Login(ctx, "user", "bad"); e == nil {
		t.Fatal("bad login")
	}
	if e = client.Login(ctx, "user", "pass"); e != nil {
		t.Fatal(e)
	}
	folders, e := client.List(ctx)
	if e != nil || len(folders) != 3 || !slices.ContainsFunc(folders, func(b Mailbox) bool { return b.Name == "Вхідні & news" }) {
		t.Fatal(folders, e)
	}
	box, e := client.Select(ctx, "Inbox", false)
	if e != nil || box.UIDValidity != 11 || box.ReadOnly || box.UIDNext != 1 {
		t.Fatal(box, e)
	}
	for i, raw := range []string{plain, multipart, plain} {
		uid, err := client.Append(ctx, "INBOX", Delivery{Date: time.Now(), Body: strings.NewReader(raw), Size: int64(len(raw))})
		if err != nil || uid != uint32(i+1) {
			t.Fatal(uid, err)
		}
	}
	if e = client.StoreFlags(ctx, []uint32{1, 3}, Update{Mode: Add, Flags: Seen | Deleted}); e != nil {
		t.Fatal(e)
	}
	if e = client.Expunge(ctx, []uint32{1}); e != nil {
		t.Fatal(e)
	}
	ids, e := client.UIDs(ctx, 1)
	if e != nil || !slices.Equal(ids, []uint32{2, 3}) {
		t.Fatal(ids, e)
	}
	count := 0
	e = client.Fetch(ctx, ids, func(m Entry, r io.Reader) error {
		data, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		if m.UID == 2 && (string(data) != multipart || m.Flags != 0) || m.UID == 3 && (string(data) != plain || m.Flags != Seen|Deleted) {
			return ErrMessage
		}
		count++
		return nil
	})
	if e != nil || count != 2 {
		t.Fatal(count, e)
	}
	if e = client.Copy(ctx, ids, "Вхідні & news", true); e != nil {
		t.Fatal(e)
	}
	ids, e = client.UIDs(ctx, 1)
	if e != nil || len(ids) != 0 {
		t.Fatal(ids, e)
	}
	box, e = client.Select(ctx, "Вхідні & news", true)
	if e != nil || box.Messages != 2 || !box.ReadOnly {
		t.Fatal(box, e)
	}
	if e = client.StoreFlags(ctx, []uint32{1}, Update{Mode: Add, Flags: Seen}); e == nil {
		t.Fatal("read-only store accepted")
	}
	b.mu.Lock()
	b.denied = true
	b.mu.Unlock()
	if e = client.Noop(ctx); !errors.Is(e, ErrClosed) {
		t.Fatal(e)
	}
}

func TestObserve(t *testing.T) {
	var seen []string
	srv := Server{Observe: func(name, status string, elapsed time.Duration) {
		if elapsed < 0 {
			t.Error("negative observation duration")
		}
		seen = append(seen, name+"/"+status)
	}}
	for _, tc := range []struct {
		cmd, arg string
		err      error
	}{
		{"UID", "FETCH", nil}, {"UID", "unknown", ErrSyntax}, {"AUTHENTICATE", "secret", errAuth},
		{"other-secret", "private-message", ErrSyntax}, {"IDLE", "", ErrRevoked}, {"LOGOUT", "", nil},
	} {
		srv.observe(tc.cmd, []token{{kind: atom, value: tc.arg}}, tc.err, time.Now())
	}
	if strings.Join(seen, " ") != "FETCH/OK OTHER/BAD AUTHENTICATE/NO OTHER/BAD IDLE/BYE LOGOUT/OK" {
		t.Fatal(seen)
	}
}
