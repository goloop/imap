package imap

import (
	"bytes"
	"context"
)

// HeaderStore is an optional per-session extension for header search
// and header-only FETCH requests. Each call must authorize the current
// user, selected mailbox ID and every requested UID just as Store.Open
// would. Headers receives at most 128 UIDs and returns immutable, exact
// top-level message headers including their terminating blank line.
// Omit any unavailable projection. Missing entries fall back to Open.
// Return an error for storage or authorization failures. A batch is
// retained for at most one command.
type HeaderStore interface {
	Headers(ctx context.Context, mailbox string, uids []uint32) (map[uint32][]byte, error)
}

const headerBatchSize = 128

type headerBatch struct {
	source     HeaderStore
	view       *View
	uids       []uint32
	first, end int
	values     map[uint32][]byte
}

// A nil UID selection walks the selected view in sequence order.
func (s *session) headers(uids []uint32) *headerBatch {
	store, ok := s.store.(HeaderStore)
	if !ok {
		return nil
	}
	return &headerBatch{source: store, view: s.selected, uids: uids}
}

func (h *headerBatch) lookup(ctx context.Context, i int, m *Entry) (*body, error) {
	if h == nil {
		return nil, nil
	}
	if i < h.first || i >= h.end {
		var ids []uint32
		if h.uids != nil {
			ids = h.uids[i:min(len(h.uids), i+headerBatchSize)]
		} else {
			rows := h.view.Entries[i:min(len(h.view.Entries), i+headerBatchSize)]
			ids = make([]uint32, len(rows))
			for j := range rows {
				ids[j] = rows[j].UID
			}
		}
		h.values = nil
		values, err := h.source.Headers(ctx, h.view.Box.ID, ids)
		if err != nil {
			return nil, err
		}
		h.first, h.end, h.values = i, i+len(ids), values
	}
	b := h.values[m.UID]
	if len(b) == 0 || int64(len(b)) > m.Size || len(b) > 256<<10 {
		return nil, nil
	}
	if !bytes.HasSuffix(b, []byte("\r\n\r\n")) && !bytes.HasSuffix(b, []byte("\n\n")) &&
		!bytes.Equal(b, []byte("\r\n")) && !bytes.Equal(b, []byte("\n")) {
		return nil, nil
	}
	// Never use a partial projection or expose a body suffix as a header.
	raw, fields, err := readHeader(data(b))
	if err != nil || len(raw) != len(b) {
		return nil, nil
	}
	return &body{header: raw, fields: fields}, nil
}
