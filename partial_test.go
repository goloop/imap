package imap

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPartialSearch(t *testing.T) {
	b := &indexed{}
	p := connectBackend(t, func(store *backend) Store { b.backend = store; return b }, indexedRaw, indexedRaw, indexedRaw, indexedRaw, indexedRaw, indexedRaw, indexedRaw)
	p.want("CAPABILITY", " PARTIAL", " ESORT")
	p.b.mu.Lock()
	for i := range p.b.boxes["INBOX"].entries {
		p.b.boxes["INBOX"].entries[i].Date = time.Unix(int64(i*10), 0)
	}
	p.b.mu.Unlock()
	p.want("SELECT INBOX", "7 EXISTS")
	p.want("UID STORE 2,5 +FLAGS.SILENT (\\Deleted)", "z0 OK")
	p.want("UID EXPUNGE 2,5", "z0 OK")
	p.want("UID SEARCH RETURN (PARTIAL 1:3) ALL", "UID PARTIAL (1:3 1,3:4)")
	p.want("UID SEARCH RETURN (PARTIAL 3:1) ALL", "UID PARTIAL (3:1 1,3:4)")
	p.want("UID SEARCH RETURN (PARTIAL -1:-2 COUNT) ALL", "UID PARTIAL (-1:-2 6:7) COUNT 5")
	p.want("SEARCH RETURN (PARTIAL -2:-1 MIN MAX COUNT) ALL", "MIN 1 MAX 5 PARTIAL (-2:-1 4:5) COUNT 5")
	p.want("UID SEARCH RETURN (PARTIAL 3:6000) ALL", "UID PARTIAL (3:6000 4,6:7)")
	p.want("UID SEARCH RETURN (PARTIAL -400:-3) ALL", "UID PARTIAL (-400:-3 1,3:4)")
	p.want("UID SEARCH RETURN (COUNT PARTIAL 6:7) ALL", "UID PARTIAL (6:7 NIL) COUNT 5")
	p.want("SEARCH RETURN (PARTIAL -7:-6) ALL", "PARTIAL (-7:-6 NIL)")
	p.want("SEARCH RETURN (PARTIAL 1:2 MIN MAX COUNT) SEEN", "PARTIAL (1:2 NIL) COUNT 0")
	p.want("UID SEARCH RETURN (SAVE PARTIAL 2:3) ALL", "UID PARTIAL (2:3 3:4)")
	p.want("SEARCH $", "* SEARCH 2 3\r\n")
	p.want("UID SEARCH RETURN (SAVE PARTIAL 3:3 MIN MAX) ALL", "MIN 1 MAX 7 PARTIAL (3:3 4)")
	p.want("UID SEARCH $", "* SEARCH 1 4 7\r\n")
	p.want("UID SEARCH RETURN (SAVE MIN MAX PARTIAL -1:-7) ALL", "MIN 1 MAX 7 PARTIAL (-1:-7 1,3:4,6:7)")
	p.want("UID SEARCH $", "* SEARCH 1 3 4 6 7\r\n")
	p.want("UID SEARCH RETURN (SAVE PARTIAL 20:30 MIN MAX) ALL", "MIN 1 MAX 7 PARTIAL (20:30 NIL)")
	p.want("UID SEARCH $", "* SEARCH 1 7\r\n")
	p.want("UID SEARCH RETURN (SAVE PARTIAL 2:3 COUNT MIN) ALL", "MIN 1 PARTIAL (2:3 3:4) COUNT 5")
	p.want("UID SEARCH $", "* SEARCH 1 3 4 6 7\r\n")
	p.want("UID SORT RETURN () (REVERSE ARRIVAL) UTF-8 ALL", "UID ALL 7,6,4,3,1\r\n")
	p.want("UID SORT RETURN (MIN MAX COUNT ALL) (ARRIVAL) UTF-8 ALL", "UID MIN 1 MAX 7 ALL 1,3:4,6:7 COUNT 5")
	p.want("UID SORT RETURN (PARTIAL 2:3 SAVE) (REVERSE ARRIVAL) UTF-8 ALL", "UID PARTIAL (2:3 6,4)")
	p.want("UID SEARCH $", "* SEARCH 4 6\r\n")
	p.want("SORT RETURN (MIN MAX PARTIAL -3:-2 SAVE) (REVERSE ARRIVAL) UTF-8 ALL", "MIN 5 MAX 1 PARTIAL (-3:-2 3,2)")
	p.want("UID SEARCH $", "* SEARCH 1 3 4 7\r\n")
	p.want("UID SORT RETURN (ALL PARTIAL 1:2 SAVE) (DATE) UTF-8 ALL", "z0 BAD")
	p.want("UID SEARCH $", "* SEARCH 1 3 4 7\r\n")
	p.want("UID SORT RETURN (SAVE) (REVERSE DATE) OTHER ALL", "z0 NO")
	p.want("UID SEARCH $", "* SEARCH\r\n")
	// The first page does not require reading four more bodies.
	p.want("UID SEARCH RETURN (PARTIAL 1:1) BODY story", "PARTIAL (1:1 1)")
	if b.reads.Load() != 1 {
		t.Fatal("read beyond first page", b.reads.Load())
	}
	p.want("UID SEARCH RETURN (PARTIAL 1:1 COUNT) BODY story", "PARTIAL (1:1 1) COUNT 5")
	if b.reads.Load() != 6 {
		t.Fatal("wrong body count", b.reads.Load())
	}
	group := p.want("UID FETCH 2:7 (UID FLAGS) (PARTIAL -2:-1)", "* 4 FETCH (UID 6", "* 5 FETCH (UID 7")
	if strings.Count(group, " FETCH (") != 2 {
		t.Fatal(group)
	}
	group = p.want("UID FETCH 3:7 FLAGS (PARTIAL 2:3)", "* 3 FETCH (UID 4", "* 4 FETCH (UID 6")
	if strings.Count(group, " FETCH (") != 2 {
		t.Fatal(group)
	}
	if v := p.want("UID FETCH 1:* FAST (PARTIAL 7:9)", "z0 OK"); strings.Contains(v, " FETCH (") {
		t.Fatal(v)
	}
}

func TestPartialSyntax(t *testing.T) {
	p := connect(t, indexedRaw)
	p.want("SELECT INBOX", "z0 OK")
	for _, bad := range []string{"0:1", "1:*", "1:0", "+4:5", "-2:3", "-1:-0", "1:-1", "1:1:1", "2", "4:05", "01:2", "-1:-", "1:4294967296", "\"1:2\"", "()"} {
		p.want("UID SEARCH RETURN (PARTIAL "+bad+") ALL", "z0 BAD")
		p.want("UID FETCH 1 (FLAGS) (PARTIAL "+bad+")", "z0 BAD")
	}
	for _, args := range []string{"ALL ALL", "PARTIAL", "ALL PARTIAL 1:2", "PARTIAL 2:2 ALL", "PARTIAL 1:1 PARTIAL 1:3"} {
		p.want("SEARCH RETURN ("+args+") ALL", "z0 BAD")
	}
	for _, args := range []string{"UID FETCH 1 (FLAGS) (PARTIAL)", "UID FETCH 1 FLAGS ()", "UID FETCH 1 FLAGS (OTHER 1:2)", "UID FETCH 1 (FLAGS) (PARTIAL 1:3) (PARTIAL 1:2)", "FETCH 1 FLAGS (PARTIAL 1:2)"} {
		p.want(args, "z0 BAD")
	}
	p.want("UID SEARCH RETURN (SAVE MIN MAX PARTIAL -4294967295:-1) ALL", "MIN 1 MAX 1 PARTIAL (-4294967295:-1 1)")
	p.want("UID SEARCH RETURN (SAVE MIN MAX PARTIAL -4294967295:-10) ALL", "MIN 1 MAX 1 PARTIAL (-4294967295:-10 NIL)")
	p.want("UID SEARCH $", "* SEARCH 1\r\n")
	p.want("UID SORT RETURN (PARTIAL 1:2 COUNT) (FROM) UTF-8 NOT ALL", "UID PARTIAL (1:2 NIL) COUNT 0")
}

func FuzzPartialRange(f *testing.F) {
	for _, v := range []string{"1:3", "-1:-4", "2:3", "1:4294967295", "-9999:-8", "10:0", "1:"} {
		f.Add(v)
	}
	f.Fuzz(func(t *testing.T, s string) {
		p, e := parsePartial(token{kind: atom, value: s})
		if e != nil {
			return
		}
		ids := []uint32{1, 3, 4, 7, 8, 11, 12}
		page := p.selectIDs(ids)
		var want []uint32
		for i, id := range ids {
			n := uint32(i + 1)
			if p.last {
				n = uint32(len(ids) - i)
			}
			if n >= p.low && n <= p.high {
				want = append(want, id)
			}
		}
		if !slices.Equal(want, page) {
			t.Fatal(s, page, want)
		}
		for _, opt := range []searchOptions{{part: p}, {part: p, minimum: true}, {part: p, maximum: true}, {part: p, minimum: true, maximum: true}, {part: p, count: true}} {
			saved := opt.saved(ids)
			if !slices.IsSorted(saved) || len(slices.Compact(slices.Clone(saved))) != len(saved) {
				t.Fatal(s, saved)
			}
			for _, id := range ids {
				needed := opt.count || opt.minimum && id == 1 || opt.maximum && id == 12 || slices.Contains(page, id)
				if slices.Contains(saved, id) != needed {
					t.Fatal(s, ids, saved, opt)
				}
			}
		}
	})
}
