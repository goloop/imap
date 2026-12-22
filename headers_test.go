package imap

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
)

type indexed struct {
	*backend
	reads, batches atomic.Int32
	denied         atomic.Bool
	missing        bool
}

func (b *indexed) Open(ctx context.Context, id string, uid uint32) (Content, error) {
	b.reads.Add(1)
	return b.backend.Open(ctx, id, uid)
}

func (b *indexed) Headers(_ context.Context, id string, ids []uint32) (map[uint32][]byte, error) {
	if len(ids) == 0 || len(ids) > 128 {
		return nil, ErrLimit
	}
	b.batches.Add(1)
	if b.denied.Load() {
		return nil, ErrDenied
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	result := map[uint32][]byte{}
	for _, uid := range ids {
		raw := b.boxes[id].files[uid]
		n := bytes.Index(raw, []byte("\r\n\r\n"))
		if n < 0 {
			continue
		}
		if b.missing {
			switch uid {
			case 1:
				continue
			case 2:
				result[uid] = raw[:n]
				continue
			case 3:
				result[uid] = []byte("X: x\r\n\r\nextra\r\n\r\n")
				continue
			}
		}
		result[uid] = raw[:n+4]
	}
	return result, nil
}

const indexedRaw = "Date: Mon, 21 Dec 2026 12:00:00 +0200\r\nFrom: reporter@news.example\r\nTo: team@corp.example\r\nSubject: =?UTF-8?B?0KLQtdGB0YI=?=\r\nX-Duplicate: a\r\nX-Duplicate: b\r\n\r\nLong story.\r\n"

func TestHeaderStore(t *testing.T) {
	var b indexed
	messages := make([]string, 260)
	for i := range messages {
		messages[i] = indexedRaw
	}
	p := connectBackend(t, func(store *backend) Store { b.backend = store; return &b }, messages...)
	p.want("SELECT INBOX", "260 EXISTS")
	p.want("SEARCH RETURN (COUNT) UNSEEN", "COUNT 260")
	if b.batches.Load() != 0 || b.reads.Load() != 0 {
		t.Fatal("unnecessary read")
	}
	p.want("UID SEARCH RETURN (COUNT) CHARSET UTF-8 SUBJECT \"Тест\" SENTON 21-Dec-2026 HEADER X-Duplicate b FROM news", "COUNT 260")
	if b.batches.Load() != 3 || b.reads.Load() != 0 {
		t.Fatal("without batches", b.batches.Load(), b.reads.Load())
	}
	p.want("UID FETCH 1:* (ENVELOPE RFC822.HEADER BODY.PEEK[HEADER.FIELDS (TO)])", "UID 260", "X-Duplicate: a", "ENVELOPE", "z0 OK")
	p.want("UID FETCH 1,4,260 BODY.PEEK[HEADER]<0.4>", "{4}\r\nDate")
	p.want("UID SEARCH RETURN (COUNT) SEEN", "COUNT 0")
	if b.batches.Load() != 7 || b.reads.Load() != 0 {
		t.Fatal("unexpected header fetch", b.batches.Load(), b.reads.Load())
	}
	p.want("UID FETCH 2 BODY[HEADER]", "\\Seen", "z0 OK")
	p.want("UID SEARCH SEEN", "* SEARCH 2\r\n")
	p.want("UID FETCH 3 (BODY.PEEK[HEADER] BODY.PEEK[TEXT] ENVELOPE)", "Long story.", "z0 OK")
	p.want("SEARCH SEEN TO team BODY story", "* SEARCH 2\r\n")
	if b.batches.Load() != 9 || b.reads.Load() != 2 {
		t.Fatal("body fallback", b.batches.Load(), b.reads.Load())
	}
	b.denied.Store(true)
	p.want("FETCH 1 BODY[HEADER]", "z0 NO")
	p.want("SEARCH SUBJECT news", "z0 NO")
	if b.reads.Load() != 2 {
		t.Fatal("authorization failure bypassed")
	}
}

func TestPartialHeaderProjection(t *testing.T) {
	b := &indexed{missing: true}
	p := connectBackend(t, func(store *backend) Store { b.backend = store; return b }, indexedRaw, indexedRaw, indexedRaw, indexedRaw)
	p.want("SELECT INBOX", "4 EXISTS")
	p.want("UID SEARCH HEADER X-Duplicate a", "* SEARCH 1 2 3 4\r\n")
	result := p.want("UID FETCH 1:4 BODY.PEEK[HEADER]", "z0 OK")
	for i := 1; i <= 4; i++ {
		if !strings.Contains(result, fmt.Sprint("UID ", i)) {
			t.Fatal("missing item", i)
		}
	}
	if strings.Contains(result, "extra") || strings.Contains(result, "Long story") || strings.Count(result, "X-Duplicate: b") != 4 || b.reads.Load() != 6 {
		t.Fatal("invalid header fallback", b.reads.Load())
	}
}
