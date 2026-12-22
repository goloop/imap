package imap

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

type versions struct {
	*backend
	removed map[uint32]int64
	cutoff  int64
}

func (v *versions) StoreFlags(ctx context.Context, id string, uids []uint32, op Update) ([]Entry, error) {
	rows, _, err := v.StoreFlagsSince(ctx, id, uids, op, 1<<63-1)
	return rows, err
}
func (v *versions) StoreFlagsSince(_ context.Context, id string, uids []uint32, op Update, bound int64) ([]Entry, []uint32, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	f := v.boxes[id]
	var rows []Entry
	var rejected []uint32
	for i, row := range f.entries {
		if !slices.Contains(uids, row.UID) {
			continue
		}
		if row.ModSeq > bound {
			rejected = append(rejected, row.UID)
			continue
		}
		before := row.Flags
		switch op.Mode {
		case Add:
			row.Flags |= op.Flags
		case Remove:
			row.Flags &^= op.Flags
		default:
			row.Flags = op.Flags
		}
		if before != row.Flags {
			f.HighestModSeq++
			row.ModSeq = f.HighestModSeq
			f.entries[i] = row
			v.revision++
		}
		rows = append(rows, row)
	}
	return rows, rejected, nil
}
func (v *versions) Expunge(_ context.Context, id string, uids []uint32) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	f := v.boxes[id]
	f.entries = slices.DeleteFunc(f.entries, func(m Entry) bool {
		if m.Flags&Deleted == 0 || !slices.Contains(uids, m.UID) {
			return false
		}
		f.HighestModSeq++
		v.removed[m.UID] = f.HighestModSeq
		delete(f.files, m.UID)
		v.revision++
		return true
	})
	return nil
}
func (v *versions) ExpungedSince(_ context.Context, _ string, after, through int64) ([]uint32, bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	var ids []uint32
	for uid, seq := range v.removed {
		if seq > after && seq <= through {
			ids = append(ids, uid)
		}
	}
	slices.Sort(ids)
	return ids, after >= v.cutoff, nil
}
func versionPeer(t *testing.T) (*peer, *versions) {
	t.Helper()
	v := &versions{removed: map[uint32]int64{}}
	p := connectBackend(t, func(b *backend) Store {
		b.mu.Lock()
		defer b.mu.Unlock()
		v.backend = b
		for _, f := range b.boxes {
			f.HighestModSeq = 1
			for i := range f.entries {
				f.HighestModSeq++
				f.entries[i].ModSeq = f.HighestModSeq
				f.entries[i].Date = time.Unix(int64(i), 0)
			}
		}
		return v
	}, plain, plain, plain, plain, plain)
	return p, v
}

func TestModSeqSearch(t *testing.T) {
	p, _ := versionPeer(t)
	p.want("CAPABILITY", " CONDSTORE QRESYNC")
	p.want("SELECT INBOX", "z0 OK")
	p.want("SEARCH MODSEQ 3", "HIGHESTMODSEQ 6", "* SEARCH 2 3 4 5 (MODSEQ 6)")
	p.want("SEARCH MODSEQ 7", "* SEARCH\r\n")
	p.want(`UID SEARCH RETURN (ALL) MODSEQ "/flags/\\seen" priv 4`, "UID ALL 3:5 MODSEQ 6")
	p.want(`SEARCH RETURN (MIN) MODSEQ "/FLAGS/$mdnsent" shared 0`, "MIN 1 MODSEQ 2")
	p.want("UID SEARCH RETURN (MIN MAX) NOT MODSEQ 6", "UID MIN 1 MAX 4 MODSEQ 5")
	p.want("UID SEARCH RETURN (MIN COUNT) OR MODSEQ 6 SEEN", "UID MIN 5 COUNT 1 MODSEQ 6")
	p.want("SEARCH RETURN (PARTIAL 2:3) MODSEQ 0", "PARTIAL (2:3 2:3) MODSEQ 4")
	p.want("UID SORT (REVERSE ARRIVAL) UTF-8 MODSEQ 3", "* SORT 5 4 3 2 (MODSEQ 6)")
	p.want("UID SORT RETURN (MAX) (REVERSE ARRIVAL) UTF-8 MODSEQ 3", "MAX 2 MODSEQ 3")
	if text := p.want("UID THREAD REFERENCES UTF-8 MODSEQ 6", "* THREAD (5)"); strings.Contains(text, "MODSEQ") {
		t.Fatal(text)
	}
	p.want("UID SEARCH ALL", "* SEARCH 1 2 3 4 5\r\n")
	p.want("STATUS INBOX (HIGHESTMODSEQ)", "HIGHESTMODSEQ 6")
	p.want(`LIST "" INBOX RETURN (STATUS (MESSAGES HIGHESTMODSEQ))`, "MESSAGES 5 HIGHESTMODSEQ 6")
	p.want("SELECT INBOX (CONDSTORE)", "[CLOSED]", "HIGHESTMODSEQ 6")
	p.want("UID FETCH 2 (FLAGS MODSEQ)", "UID 2 FLAGS () MODSEQ (3)")
	p.want("FETCH 4 MODSEQ", "4 FETCH (MODSEQ (5))")
	p.want("FETCH 3 BODY[TEXT]", "UID 3 MODSEQ (7)", `FLAGS (\Seen)`)
	p.want("UID STORE 1 +FLAGS.SILENT (\\Flagged)", "UID 1 MODSEQ (8)")
	result := p.want("UID FETCH 1:* FLAGS (CHANGEDSINCE 6 PARTIAL -1:-3)", "UID 3", "MODSEQ (7)")
	if strings.Count(result, " FETCH (") != 1 {
		t.Fatal(result)
	}
	p.want("FETCH 1:* (MODSEQ) (CHANGEDSINCE 7)", "* 1 FETCH (MODSEQ (8))")
	p.want("UID STORE 1,2:4,3 (UNCHANGEDSINCE 6) +FLAGS.SILENT (\\Seen)", "UID 2 MODSEQ (9)", "UID 4 MODSEQ (10)", "z0 OK [MODIFIED 1,3]")
	p.want("STORE 1:3 (UNCHANGEDSINCE 0) FLAGS ()", "z0 OK [MODIFIED 1:3]")
	p.want("STORE 1 (UNCHANGEDSINCE 9223372036854775807) FLAGS ()", "UID 1 FLAGS () MODSEQ (11)")
}

func TestResync(t *testing.T) {
	p, v := versionPeer(t)
	p.want("SELECT INBOX (QRESYNC (11 1))", "z0 BAD")
	p.want("ENABLE QRESYNC", "* ENABLED QRESYNC")
	p.want("SELECT INBOX (QRESYNC (11 5))", "[HIGHESTMODSEQ 6]", "5 FETCH (UID 5 FLAGS () MODSEQ (6))")
	p.want("UID STORE 2,4 +FLAGS (\\Deleted)", "MODSEQ (7)", "MODSEQ (8)")
	p.want("UID EXPUNGE 2,4", "* VANISHED 2,4", "z0 OK [HIGHESTMODSEQ 10]")
	p.want("STORE 2 (UNCHANGEDSINCE 2) FLAGS ()", "z0 OK [MODIFIED 2]")
	p.want("UID STORE 3 (UNCHANGEDSINCE 2) FLAGS ()", "z0 OK [MODIFIED 3]")
	p.want("UID STORE 5 +FLAGS (\\Flagged)", "MODSEQ (11)")
	p.want("EXAMINE INBOX (QRESYNC (11 6))", "[CLOSED]", "[HIGHESTMODSEQ 11]", "VANISHED (EARLIER) 2,4\r\n* 3 FETCH (UID 5")
	p.want("SELECT INBOX (CONDSTORE QRESYNC (11 9 2:5 (1 1)))", "VANISHED (EARLIER) 4\r\n* 3 FETCH (UID 5")
	if text := p.want("SELECT INBOX (QRESYNC (11 6 1:2))", "VANISHED (EARLIER) 2\r\n"); strings.Contains(text, "FETCH") {
		t.Fatal(text)
	}
	if text := p.want("SELECT INBOX (QRESYNC (12 1))", "[HIGHESTMODSEQ 11]"); strings.Contains(text, "FETCH") || strings.Contains(text, "VANISHED") {
		t.Fatal(text)
	}
	p.want("UID FETCH 1:* FLAGS (VANISHED CHANGEDSINCE 8)", "VANISHED (EARLIER) 2,4\r\n* 3 FETCH (UID 5")
	p.want("UID FETCH 3:5 MODSEQ (CHANGEDSINCE 9 VANISHED)", "VANISHED (EARLIER) 4\r\n* 3 FETCH (UID 5")
	v.mu.Lock()
	v.cutoff = 10
	v.mu.Unlock()
	p.want("SELECT INBOX (QRESYNC (11 2 1:999 (1:2,4 1,3,5)))", "VANISHED (EARLIER) 4\r\n")
	p.want("SELECT INBOX (QRESYNC (11 2 (1:4294967295 1:4294967295)))", "VANISHED (EARLIER) 2,4\r\n")
	_, err := v.StoreFlags(t.Context(), "INBOX", []uint32{1}, Update{Mode: Add, Flags: Seen})
	if err != nil {
		t.Fatal(err)
	}
	p.want("UID FETCH 2,4 FLAGS (CHANGEDSINCE 5 VANISHED)", "VANISHED (EARLIER) 2,4\r\n* 1 FETCH (UID 1 FLAGS (\\Seen) MODSEQ (12))")
	p.want("UID STORE 5 +FLAGS (\\Deleted)", "MODSEQ (13)")
	p.want("EXPUNGE", "* VANISHED 5", "z0 OK [HIGHESTMODSEQ 14]")
	p.want("UID FETCH 1:* FLAGS (CHANGEDSINCE 13 VANISHED)", "VANISHED (EARLIER) 5")
	p.want("STORE 1:* +FLAGS (\\Deleted)", "MODSEQ (16)")
	if text := p.want("CLOSE", "z0 OK"); strings.Contains(text, "VANISHED") || strings.Contains(text, "HIGHESTMODSEQ") {
		t.Fatal(text)
	}
	p.want("SELECT INBOX (QRESYNC (11 1))", "* 0 EXISTS", "[HIGHESTMODSEQ 18]", "VANISHED (EARLIER) 1:5")
}

func TestModSeqEnabling(t *testing.T) {
	for _, cmd := range []string{
		"STATUS INBOX (HIGHESTMODSEQ)", "FETCH 1 MODSEQ", "SEARCH MODSEQ 0",
		"FETCH 1 FLAGS (CHANGEDSINCE 1)", "STORE 1 (UNCHANGEDSINCE 2) +FLAGS (\\Seen)",
	} {
		p, _ := versionPeer(t)
		p.want("SELECT INBOX", "z0 OK")
		p.want(cmd, "* OK [HIGHESTMODSEQ 6]", "z0 OK")
		p.want("UID STORE 3 +FLAGS.SILENT (\\Seen)", "UID 3 MODSEQ (")
		p.want("SELECT INBOX", "[CLOSED]", "HIGHESTMODSEQ")
	}
	p, _ := versionPeer(t)
	p.want("ENABLE CONDSTORE CONDSTORE", "* ENABLED CONDSTORE\r\n")
	p.want("SELECT INBOX", "[HIGHESTMODSEQ 6]")
	p.want("UID FETCH 1 FLAGS (CHANGEDSINCE 1 VANISHED)", "z0 BAD")
	p.want("UID STORE 2 +FLAGS (\\Deleted)", "MODSEQ (7)")
	p.want("EXPUNGE", "* 2 EXPUNGE")
	p.want("UNSELECT", "z0 OK")
	p.want("ENABLE QRESYNC CONDSTORE UTF8=ACCEPT", "* ENABLED QRESYNC CONDSTORE UTF8=ACCEPT")
	p.want("EXAMINE INBOX (QRESYNC (11 7))", "[READ-ONLY]", "VANISHED (EARLIER) 2")
	p = connect(t, plain)
	if text := p.want("CAPABILITY", "z0 OK"); strings.Contains(text, "CONDSTORE") {
		t.Fatal(text)
	}
	p.want("ENABLE CONDSTORE QRESYNC", "* ENABLED\r\n")
	p.want("SELECT INBOX (CONDSTORE)", "z0 BAD")
	p.want("SELECT INBOX", "z0 OK")
	for _, cmd := range []string{"STATUS INBOX (HIGHESTMODSEQ)", "UID FETCH 1 MODSEQ", "SEARCH MODSEQ 1", "STORE 1 (UNCHANGEDSINCE 1) FLAGS ()"} {
		p.want(cmd, "z0 BAD")
	}
}

func TestInvalidResync(t *testing.T) {
	p, _ := versionPeer(t)
	p.want("ENABLE QRESYNC", "ENABLED QRESYNC")
	p.want("SELECT INBOX (CONDSTORE CONDSTORE)", "z0 BAD")
	p.want("SELECT INBOX (QRESYNC (11 1) QRESYNC (11 1))", "z0 BAD")
	p.want("SELECT INBOX (QRESYNC)", "z0 BAD")
	p.want("SELECT INBOX (QRESYNC (11 1) OTHER)", "z0 BAD")
	for _, bad := range []string{"11", "11 0", "0 1", "4294967296 1", "11 -1", "11 9223372036854775808", "11 \"1\"", "11 1 *", "11 1 1 2", "11 1 1:2 3", "11 1 1:x", "11 1 ()", "11 1 (1 1:2)", "11 1 (4:2 1:3)", "11 1 (1,2 2,1)", "11 1 (1:2 1:*)", "11 1 (1:2 0:1)", "11 1 (\"2\" 2)", "11 1 (1 1) 1"} {
		p.want("SELECT INBOX (QRESYNC ("+bad+"))", "z0 BAD")
	}
	p.want("UID FETCH 1 FLAGS", "z0 BAD")
	p.want("SELECT INBOX", "z0 OK")
	for _, bad := range []string{"FETCH 1 FLAGS (VANISHED CHANGEDSINCE 1)", "UID FETCH 1 FLAGS (VANISHED)", "UID FETCH 1 FLAGS (CHANGEDSINCE 1 VANISHED VANISHED)", "UID FETCH 1 FLAGS (CHANGEDSINCE 1 CHANGEDSINCE 2)", "FETCH 1 FLAGS (CHANGEDSINCE 0)", "FETCH 1 FLAGS (CHANGEDSINCE)", "STORE 1 (UNCHANGEDSINCE 1 UNCHANGEDSINCE 1) FLAGS ()", "STORE 1 (UNCHANGEDSINCE -1) FLAGS ()", "SEARCH MODSEQ", "SEARCH MODSEQ -1", `SEARCH MODSEQ "/flags/$mdnsent" unknown 5`, `SEARCH MODSEQ "/flags/\\Recent" shared 6`, `SEARCH MODSEQ "/flags/\\Seen" priv`, `SEARCH MODSEQ "/flags/" all 1`, `SEARCH MODSEQ "7"`} {
		p.want(bad, "z0 BAD")
	}
}

func TestDeferredUpdates(t *testing.T) {
	p, v := versionPeer(t)
	p.want("ENABLE QRESYNC", "ENABLED QRESYNC")
	p.want("SELECT INBOX", "HIGHESTMODSEQ 6")
	_, err := v.StoreFlags(t.Context(), "INBOX", []uint32{1, 3}, Update{Mode: Add, Flags: Deleted})
	if err != nil {
		t.Fatal(err)
	}
	if err = v.Expunge(t.Context(), "INBOX", []uint32{1}); err != nil {
		t.Fatal(err)
	}
	// Sequence 2 still denotes UID 2. The pending removal precludes
	// checkpointing the local change before the next UID refresh.
	p.want("STORE 2 +FLAGS (\\Seen)", "UID 2 FLAGS (\\Seen) MODSEQ (10)", "[HIGHESTMODSEQ 6]")
	p.want("UID FETCH 1:2 FLAGS (CHANGEDSINCE 6 VANISHED)", "* VANISHED 1\r\n* VANISHED (EARLIER) 1\r\n* 2 FETCH (UID 3", "* 1 FETCH (UID 2")
	_, err = v.StoreFlags(t.Context(), "INBOX", []uint32{3}, Update{Mode: Add, Flags: Seen})
	if err != nil {
		t.Fatal(err)
	}
	p.want("UID FETCH bogus FLAGS", "* 2 FETCH (UID 3", "MODSEQ (11)", "z0 BAD")
	p.want("UID FETCH 2 FLAGS", "UID 2 FLAGS (\\Seen)")
}

func TestGaps(t *testing.T) {
	v := &View{Box: Mailbox{UIDNext: 4294967295}, Entries: []Entry{{UID: 1}, {UID: 3}, {UID: 4}, {UID: 7}, {UID: 4294967294}}}
	for raw, expected := range map[string]string{
		"1:4294967295":  "2,5:6,8:4294967293",
		"1,2:5,9,11:12": "2,5,9,11:12",
		"4294967295":    "", "6:3,17:22,20:99": "5:6,17:99",
	} {
		known, e := numbers(raw, 0, false)
		if got := v.gaps(known, 0); e != nil || got != expected {
			t.Fatal(raw, got, e)
		}
	}
}

func FuzzResyncSets(f *testing.F) {
	f.Add("1:20", "1,3,4,7:23", uint32(0))
	f.Add("1:4294967295", "1:4294967295", uint32(17))
	f.Add("1:2,4:5", "1,3,7,9", uint32(2))
	f.Fuzz(func(t *testing.T, a, b string, matched uint32) {
		if len(a)+len(b) > 65536 {
			return
		}
		positions, n, e := ascending(token{kind: atom, value: a})
		uids, m, err := ascending(token{kind: atom, value: b})
		v := &View{Box: Mailbox{UIDNext: 32}, Entries: []Entry{{UID: 1}, {UID: 3}, {UID: 4}, {UID: 7}, {UID: 9}, {UID: 15}, {UID: 21}, {UID: 23}}}
		if e == nil && err == nil && n == m {
			matched = (resync{positions: positions, uids: uids}).matchingUID(v)
		}
		known, e := numbers(a, v.Box.UIDNext-1, false)
		if e != nil || matched >= v.Box.UIDNext {
			return
		}
		var expected []uint32
		for i := matched + 1; i < v.Box.UIDNext; i++ {
			if _, entry := v.position(i); entry == nil && known.includes(i) {
				expected = append(expected, i)
			}
		}
		got := v.gaps(known, matched)
		if got != "" {
			result, e := numbers(got, v.Box.UIDNext-1, true)
			if e != nil {
				t.Fatal(got)
			}
			for id := uint32(1); id < v.Box.UIDNext; id++ {
				if result.includes(id) != slices.Contains(expected, id) {
					t.Fatal(got, expected)
				}
			}
		} else if len(expected) != 0 {
			t.Fatal(expected)
		}
	})
}
