package svnutf

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"unicode/utf8"

	"github.com/otuschhoff/go-svn/svn"
)

func TestSearchKeyScalars(t *testing.T) {
	// SHA-256 of (one-byte length, UTF-8 result) for each scalar in order,
	// from Apache's bundled utf8proc_decompose + utf8proc_reencode with
	// the flags in libsvn_subr/utf8proc.c:102,159-169 (explicit lengths).
	h := sha256.New()
	for r := rune(0); r <= utf8.MaxRune; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		key, ok := SearchKey(string(r))
		if !ok {
			t.Fatalf("rejected %U", r)
		}
		h.Write([]byte{byte(len(key))}) //nolint:gosec // The key of a single rune is a few bytes long.
		h.Write([]byte(key))
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != "8e29d4a0d6f1cec242efaf1afd14fbbbcfd2e6cfda64b2ca2062545e92b0df66" {
		t.Fatalf("scalar digest %s", got)
	}
}

func TestLogSearchNilEntry(t *testing.T) {
	var nilSearch *LogSearch
	if err := nilSearch.Add("needle", false); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil LogSearch.Add = %v, want ErrIncorrectParams", err)
	}
	var search LogSearch
	if err := search.Add("needle", false); err != nil {
		t.Fatal(err)
	}
	if search.Match(nil, true, false) {
		t.Fatal("expected nil log entry not to match non-empty search")
	}
}

func TestHangul(t *testing.T) {
	// Inverse of utf8proc/utf8proc.c:407-419, including syllables without a final.
	for s := range rune(11172) {
		jamo := []rune{0x1100 + s/(21*28), 0x1161 + s/28%21}
		if tail := s % 28; tail != 0 {
			jamo = append(jamo, 0x11a7+tail)
		}
		if got, ok := SearchKey(string(jamo)); !ok || got != string(0xac00+s) {
			t.Fatalf("%U: got %q", jamo, got)
		}
	}
}

func TestListSearch(t *testing.T) {
	for _, tc := range []struct {
		pattern, name string
		want          bool
	}{
		{"café", "cafe\u0301", true},
		{"cafe\u0301", "CAFÉ", true},
		{"STRASSE", "Straße", true},
		{"Straße", "strasse", true},
		{"한글", "한글", true},
		{"한글", "한글", true},
		{"한글", "한ᄀ\u0301ᅳᆯ", true},
		{"한글", "ㅎㅏㄴㄱㅡㄹ", false},
		{"Σ*한글Ж", "dir/ςCafé한글ж", true},
		{"?", "한", false},
		{"???", "한", true},
		{"[!a]", "B", true},
		{"dir/*", "dir/file", false},
		{"*", "\xff", false},
		{"*", "\ufffd", true},
	} {
		key, ok := SearchKey(tc.pattern)
		if !ok || Matches([]string{key}, tc.name) != tc.want {
			t.Errorf("pattern %q (key %q), name %q: want %t", tc.pattern, key, tc.name, tc.want)
		}
	}
	if Matches([]string{"CAFÉ"}, "café") {
		t.Error("server transformed wire pattern")
	}
	for _, invalid := range []string{"\xff", "\xe2\x82", "\xc0\x80", "\xed\xa0\x80"} {
		if _, ok := SearchKey(invalid); ok {
			t.Errorf("accepted %q", invalid)
		}
	}
}

func BenchmarkSearchKeyASCII(b *testing.B) {
	b.Run("Lowercase", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = SearchKey("handler_test.go")
		}
	})
	b.Run("MixedCase", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = SearchKey("README.md")
		}
	})
}
