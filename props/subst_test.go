package props

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/svn"
)

func TestTranslateKeywordsAndEOL(t *testing.T) {
	values := KeywordValues{"Rev": "42", "Author": "alice"}
	input := "one\r\n$Rev$\rtwo $Author: old $\nthree"
	var output bytes.Buffer
	if err := Translate(strings.NewReader(input), &output, "LF", values, true, true); err != nil {
		t.Fatal(err)
	}
	want := "one\n$Rev: 42 $\ntwo $Author: alice $\nthree"
	if output.String() != want {
		t.Fatalf("output = %q, want %q", output.String(), want)
	}
	var detranslated bytes.Buffer
	if err := DetranslateFile(bytes.NewReader(output.Bytes()), &detranslated, "LF", values, true); err != nil {
		t.Fatal(err)
	}
	if detranslated.String() != "one\n$Rev$\ntwo $Author$\nthree" {
		t.Fatalf("detranslated = %q", detranslated.String())
	}
}

func TestKeywordLimits(t *testing.T) {
	values := KeywordValues{"Rev": strings.Repeat("x", 300)}
	for _, tc := range []struct {
		input  string
		expand bool
		want   string
	}{
		{"$Rev$", true, "$Rev: " + strings.Repeat("x", 247) + " $"},
		{"$Rev::  $", true, "$Rev::  $"},
		{"$Rev:: xx#$", false, "$Rev::    $"},
	} {
		got, _ := translateKeywordInto(nil, []byte(tc.input), values, tc.expand)
		if string(got) != tc.want {
			t.Errorf("%q: %q", tc.input, got)
		}
	}
}

func TestTranslateAdjacentDollarKeywordsAndNilIO(t *testing.T) {
	values := KeywordValues{"Rev": "42"}
	for _, tc := range []struct {
		input string
		want  string
	}{
		{"$$Rev$", "$$Rev: 42 $"},
		{"$foo$Rev$", "$foo$Rev: 42 $"},
		{"$Rev: bad$Rev$", "$Rev: bad$Rev: 42 $"},
		{"$foo$", "$foo$"},
		{"$$$", "$$$"},
	} {
		var out bytes.Buffer
		if err := Translate(strings.NewReader(tc.input), &out, "LF", values, true, true); err != nil {
			t.Fatalf("%q: %v", tc.input, err)
		}
		if out.String() != tc.want {
			t.Errorf("%q: got %q, want %q", tc.input, out.String(), tc.want)
		}
	}

	// With no keywords enabled, $Rev$ after an EOL must pass through untouched.
	var noKw bytes.Buffer
	if err := Translate(strings.NewReader("a\r\n$Rev$\r\n"), &noKw, "LF", nil, true, true); err != nil {
		t.Fatal(err)
	}
	if noKw.String() != "a\n$Rev$\n" {
		t.Fatalf("no-keyword output = %q", noKw.String())
	}

	// Nil reader or writer returns ErrIncorrectParams without panicking.
	if err := Translate(nil, &noKw, "LF", values, true, true); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("Translate(nil reader) = %v, want ErrIncorrectParams", err)
	}
	if err := Translate(strings.NewReader("a"), nil, "LF", values, true, true); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("Translate(nil writer) = %v, want ErrIncorrectParams", err)
	}

	// Empty custom keyword name ("=foo") must be ignored so "$$" is never expanded.
	kwCtx := KeywordContext{Author: "alice", Date: time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC), Revision: 7, URL: "https://host/repo/f"}
	parsed := ParseKeywords("=foo revision lastchangeddate lastchangedby headurl", kwCtx)
	if _, hasEmpty := parsed[""]; hasEmpty {
		t.Fatalf("empty custom keyword should be ignored: %#v", parsed)
	}
	for _, alias := range []string{"Rev", "Revision", "LastChangedRevision", "Date", "LastChangedDate", "Author", "LastChangedBy", "URL", "HeadURL"} {
		if _, ok := parsed[alias]; !ok {
			t.Errorf("missing case-insensitive alias %q in %#v", alias, parsed)
		}
	}
	var dollarOut bytes.Buffer
	if err := Translate(strings.NewReader("$$ $unclosed\n"), &dollarOut, "CRLF", parsed, true, true); err != nil {
		t.Fatal(err)
	}
	if dollarOut.String() != "$$ $unclosed\r\n" {
		t.Fatalf("unexpected output = %q, want %q", dollarOut.String(), "$$ $unclosed\r\n")
	}

	// Short candidates must not panic in translateKeywordInto.
	for _, short := range [][]byte{nil, {}, {'$'}} {
		if got, matched := translateKeywordInto(nil, short, values, true); matched || !bytes.Equal(got, short) {
			t.Errorf("translateKeywordInto(%q) = (%q, %v), want (%q, false)", short, got, matched, short)
		}
	}
}

func TestTranslateFixedWidthKeyword(t *testing.T) {
	input := "$Rev::        $"
	var output bytes.Buffer
	if err := Translate(strings.NewReader(input), &output, "LF", KeywordValues{"Rev": "123456789"}, true, false); err != nil {
		t.Fatal(err)
	}
	if output.Len() != len(input) || output.String() != "$Rev:: 123456#$" {
		t.Fatalf("output = %q", output.String())
	}
}

func TestTranslateRejectsMixedEOLWithoutRepair(t *testing.T) {
	var output bytes.Buffer
	err := Translate(strings.NewReader("a\nb\r\n"), &output, "LF", nil, true, false)
	if !errors.Is(err, svn.ErrIOInconsistentEol) {
		t.Fatalf("error = %v", err)
	}
}

func TestTranslatePreservesEOLWithoutStyle(t *testing.T) {
	input := "one\r\ntwo\rthree\n"
	var output bytes.Buffer
	if err := Translate(strings.NewReader(input), &output, "", nil, true, false); err != nil {
		t.Fatal(err)
	}
	if output.String() != input {
		t.Fatalf("output = %q, want %q", output.String(), input)
	}
}

func TestParseKeywordsCustomFormats(t *testing.T) {
	context := KeywordContext{Author: "alice", Basename: "f", Date: time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC), Path: "trunk/f", Revision: 7, RootURL: "https://host/repo", URL: "https://host/repo/trunk/f"}
	if got := ParseKeywords(" \t ", context); got != nil {
		t.Fatalf("empty ParseKeywords = %#v, want nil", got)
	}
	values := ParseKeywords("Rev Id Custom=%a%_%r%_%%", context)
	if values["Rev"] != "7" || values["LastChangedRevision"] != "7" || values["Revision"] != "7" || values["Custom"] != "alice 7 %" || !strings.HasPrefix(values["Id"], "f 7 ") {
		t.Fatalf("values = %#v", values)
	}
}

// The expected forms are those of svn 1.15.0: %d is short UTC, %D is long local time.
func TestParseKeywordsDates(t *testing.T) {
	t.Parallel()
	date := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	context := KeywordContext{Basename: "f", Date: date, Path: "trunk/f", Revision: 7, URL: "file:///r/trunk/f"}
	values := ParseKeywords("Id Header Date Short=%d Long=%D H=%H I=%I", context)
	const short = "2020-01-02 03:04:05Z"
	long := date.Local().Format("2006-01-02 15:04:05 -0700 (Mon, 02 Jan 2006)")
	for name, want := range map[string]string{
		"Id": "f 7 " + short + " ", "Header": "file:///r/trunk/f 7 " + short + " ", "Date": long, "LastChangedDate": long,
		"Short": short, "Long": long, "H": "trunk/f 7 " + short + " ", "I": "f 7 " + short + " ",
	} {
		if values[name] != want {
			t.Errorf("%s = %q, want %q", name, values[name], want)
		}
	}
}

func BenchmarkParseKeywordsAndTranslate(b *testing.B) {
	ctx := KeywordContext{Author: "alice", Basename: "file.go", Date: time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC), Revision: 42}
	b.Run("ParseEmpty", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = ParseKeywords("", ctx)
		}
	})
	b.Run("TranslateEOL64KiB", func(b *testing.B) {
		payload := []byte(strings.Repeat("package main // plain source line without keywords\r\n", 1280))
		b.SetBytes(int64(len(payload)))
		b.ReportAllocs()
		var reader bytes.Reader
		for b.Loop() {
			reader.Reset(payload)
			if err := Translate(&reader, io.Discard, "LF", nil, true, true); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestSpecialConversion(t *testing.T) {
	encoded := EncodeSpecial("../target")
	got, err := DecodeSpecial(encoded)
	if err != nil || got != "../target" {
		t.Fatalf("decoded = %q, error %v", got, err)
	}
	if _, err := DecodeSpecial([]byte("ordinary")); !errors.Is(err, svn.ErrBadPropertyValue) {
		t.Fatalf("error = %v", err)
	}
}

func TestKeywordNames(t *testing.T) {
	t.Parallel()
	got := KeywordNames(KeywordValues{"Rev": "12", "Author": "alice", "Date": "2026-01-01"})
	want := []string{"Author", "Date", "Rev"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("KeywordNames = %v, want %v", got, want)
	}
	if len(KeywordNames(nil)) != 0 {
		t.Fatal("KeywordNames(nil) should be empty")
	}
}

func FuzzTranslateRoundTrip(f *testing.F) {
	f.Add("line\n$Rev$\n")
	f.Add("mixed\r\n$Author: old $\r")
	f.Fuzz(func(t *testing.T, input string) {
		values := KeywordValues{"Rev": "12", "Author": "user"}
		var expanded bytes.Buffer
		if err := Translate(strings.NewReader(input), &expanded, "LF", values, true, true); err != nil {
			return
		}
		var collapsed bytes.Buffer
		if err := DetranslateFile(bytes.NewReader(expanded.Bytes()), &collapsed, "LF", values, true); err != nil {
			t.Fatal(err)
		}
		var normalized bytes.Buffer
		if err := Translate(strings.NewReader(input), &normalized, "LF", values, false, true); err != nil {
			t.Fatal(err)
		}
		if collapsed.String() != normalized.String() {
			t.Fatalf("round trip differs: %q != %q", collapsed.String(), normalized.String())
		}
	})
}
