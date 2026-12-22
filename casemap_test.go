package imap

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestUnicodeCasemap(t *testing.T) {
	tests := map[string]string{
		"":                           "",
		"Re: 123":                    "RE: 123",
		"\u01c4":                     "Dz\u030c",
		"\u01c6":                     "Dz\u030c",
		"\u00e9cole":                 "E\u0301COLE",
		"e\u0301cole":                "E\u0301COLE",
		"\u043a\u0438\u0457\u0432":   "\u041a\u0418\u0406\u0308\u0412",
		"\ufb03":                     "ffi",
		"\uac01":                     "\u1100\u1161\u11a8",
		"x\u0315\u0300":              "X\u0315\u0300",
		"abc\xff":                    "abc\xff",
		strings.Repeat("\u0300", 43): strings.Repeat("\u0300", 43),
	}
	for original, want := range tests {
		if got := UnicodeCasemap(original); got != want {
			t.Errorf("%q: got %q want %q", original, got, want)
		}
	}
}

func FuzzUnicodeCasemap(f *testing.F) {
	for _, in := range []string{"From", "a\u01c4", "\u00e9", "prefix\xff"} {
		f.Add(in)
	}
	f.Fuzz(func(t *testing.T, v string) {
		if len(v) > 65536 {
			t.Skip()
		}
		key := UnicodeCasemap(v)
		if !utf8.ValidString(v) {
			if key != v {
				t.Fatal("binary fallback")
			}
			return
		}
		if !utf8.ValidString(key) {
			t.Fatal("invalid output")
		}
		mid := len(v) / 2
		for mid > 0 && !utf8.RuneStart(v[mid]) {
			mid--
		}
		if key != UnicodeCasemap(v[:mid])+UnicodeCasemap(v[mid:]) {
			t.Fatal("changed across code point boundary")
		}
	})
}
