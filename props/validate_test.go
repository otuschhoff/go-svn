package props

import (
	"errors"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestCanonicalize(t *testing.T) {
	tests := []struct {
		name  string
		prop  string
		value string
		kind  svn.NodeKind
		want  string
		code  svn.Code
	}{
		{"executable", Executable, "yes", svn.NodeFile, "*", 0},
		{"needs lock", NeedsLock, "anything", svn.NodeFile, "*", 0},
		{"special", Special, "", svn.NodeSymlink, "*", 0},
		{"eol native", EOLStyle, " Native ", svn.NodeFile, "native", 0},
		{"eol crlf", EOLStyle, "crlf", svn.NodeFile, "CRLF", 0},
		{"bad eol", EOLStyle, "mixed", svn.NodeFile, "", svn.ErrIOUnknownEol},
		{"keywords", Keywords, "Rev  Author\tURL", svn.NodeFile, "Rev Author URL", 0},
		{"mime", MIMEType, "Text/Plain; charset=utf-8", svn.NodeFile, "text/plain; charset=utf-8", 0},
		{"bad mime", MIMEType, "not a mime", svn.NodeFile, "", svn.ErrBadMimeType},
		{"directory ignore", Ignore, "one\r\ntwo\r", svn.NodeDir, "one\ntwo\n", 0},
		{"date", Date, "2026-01-02T03:04:05.6Z", svn.NodeNone, "2026-01-02T03:04:05.600000Z", 0},
		{"invalid date", Date, "bad", svn.NodeNone, "", svn.ErrBadDate},
		{"date on file", Date, "bad", svn.NodeFile, "", svn.ErrBadPropKind},
		{"mergeinfo on file", Mergeinfo, "/path:1,2", svn.NodeFile, "/path:1-2", 0},
		{"bad mergeinfo", Mergeinfo, "/path:2-1", svn.NodeDir, "", svn.ErrMergeinfoParseError},
		{"log", Log, "message\r\n", svn.NodeNone, "message\n", 0},
		{"log adds newline", Log, "message", svn.NodeNone, "message\n", 0},
		{"file prop on dir", Executable, "*", svn.NodeDir, "", svn.ErrBadPropKind},
		{"dir prop on file", Ignore, "x", svn.NodeFile, "", svn.ErrBadPropKind},
		{"revision prop on node", Log, "x", svn.NodeFile, "", svn.ErrBadPropKind},
		{"unknown reserved", "svn:not-real", "x", svn.NodeFile, "", svn.ErrClientPropertyName},
		{"custom binary", "custom", "\x00", svn.NodeFile, "\x00", 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := Canonicalize(test.prop, []byte(test.value), test.kind)
			if test.code != 0 {
				if !errors.Is(err, test.code) {
					t.Fatalf("error = %v, want %s", err, test.code)
				}
				return
			}
			if err != nil || string(got) != test.want {
				t.Fatalf("got %q, error %v, want %q", got, err, test.want)
			}
		})
	}
}

func TestDetectMIMEType(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		want string
	}{
		{"readme.txt", []byte("hello"), "text/plain"},
		{"unknown", []byte("hello\nworld"), "text/plain"},
		{"unknown", []byte{'a', 0, 'b'}, "application/octet-stream"},
	}
	for _, test := range tests {
		if got := DetectMIMEType(test.name, test.data); got != test.want {
			t.Errorf("DetectMIMEType(%q) = %q, want %q", test.name, got, test.want)
		}
	}
	for _, value := range []string{"application/octet-stream", "application/xml", "application/json", "image/svg+xml", "image/png"} {
		if !IsBinaryMIMEType(value) {
			t.Errorf("%q should be binary", value)
		}
	}
	for _, value := range []string{"", "text/plain", "TEXT/PLAIN", "text/plain; charset=utf-8", "image/x-xbitmap", "IMAGE/X-XPIXMAP"} {
		if IsBinaryMIMEType(value) {
			t.Errorf("%q should be textual", value)
		}
	}
}

func TestComplexPropertyValidation(t *testing.T) {
	valid := []struct{ name, value string }{
		{Mergeinfo, "/trunk:1-4,7*"},
		{Externals, "-r 12 https://example.com/repo@14 vendor/repo"},
		{Externals, "# comment\n-r12 vendor https://example.com/repo@14"},
		{Externals, "^/library@HEAD vendor/dir@v2"},
		{Externals, `"^/my lib" "vendor/my lib"`},
		{Externals, "vendor/lib -r 5 https://user@example.com/repo@14"},
		{Externals, "-r {2026-01-02} ^/lib vendor/lib"},
		{AutoProps, "*.sh = svn:executable; ;"},
		{AutoProps, "*.txt = svn:eol-style=native;svn:mime-type=text/plain"},
		{Ignore, "*.o\nbuild"},
	}
	for _, test := range valid {
		kind := svn.NodeDir
		if _, err := Canonicalize(test.name, []byte(test.value), kind); err != nil {
			t.Errorf("%s (%q): %v", test.name, test.value, err)
		}
	}
	invalid := []struct{ name, value string }{
		{Mergeinfo, "/trunk:4-1"},
		{Externals, "only-one-field"},
		{Externals, "-r nope https://example.com/repo target"},
		{Externals, "-r1 -r"},
		{Externals, "vendor https://example.com/repo@bad"},
		{Externals, "vendor https:/repo"},
		{Externals, "https://example.com/repo ../escape"},
		{Externals, "https://example.com/repo /abs/target"},
		{Externals, "https://example.com/repo .svn/sub"},
		{Externals, `"^/unterminated vendor/lib`},
		{AutoProps, "*.txt"},
		{AutoProps, "*.txt = ok; bad name=value"},
		{AutoProps, "*.txt = svn:mime-type=not-a-mime"},
	}
	for _, test := range invalid {
		if _, err := Canonicalize(test.name, []byte(test.value), svn.NodeDir); err == nil {
			t.Errorf("%s accepted %q", test.name, test.value)
		}
	}
	if _, err := Canonicalize("svn:inheritable-anything", []byte("x"), svn.NodeDir); err == nil || !strings.Contains(err.Error(), "reserved property") {
		t.Fatalf("unknown inheritable property error = %v", err)
	}
}

func TestPropertyNameValidation(t *testing.T) {
	for _, name := range []string{"custom:name", "_private", "a-b.c_1"} {
		if _, err := Canonicalize(name, []byte("value"), svn.NodeFile); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
	for _, name := range []string{"", "1name", "bad name", "ümlaut", "bad/name"} {
		if _, err := Canonicalize(name, []byte("value"), svn.NodeFile); !errors.Is(err, svn.ErrClientPropertyName) {
			t.Errorf("%q error = %v", name, err)
		}
	}
}

func TestCanonicalizeAuthorAndNormalizeText(t *testing.T) {
	got, err := Canonicalize(Author, []byte("alice"), svn.NodeNone)
	if err != nil || string(got) != "alice" {
		t.Fatalf("Canonicalize(Author) = (%q, %v), want (\"alice\", nil)", got, err)
	}
	if _, kindErr := Canonicalize(Author, []byte("alice"), svn.NodeFile); !errors.Is(kindErr, svn.ErrBadPropKind) {
		t.Fatalf("Canonicalize(Author on file) = %v, want ErrBadPropKind", kindErr)
	}
	src := []byte("line1\nline2")
	norm, err := Canonicalize(Log, src, svn.NodeNone)
	if err != nil || string(norm) != "line1\nline2\n" {
		t.Fatalf("Canonicalize(Log) = (%q, %v)", norm, err)
	}
	mixed, err := Canonicalize(Log, []byte("a\r\nb\rc"), svn.NodeNone)
	if err != nil || string(mixed) != "a\nb\nc\n" {
		t.Fatalf("Canonicalize(Log mixed CR/CRLF) = (%q, %v)", mixed, err)
	}
}

func TestValidate(t *testing.T) {
	t.Parallel()
	if err := Validate(MIMEType, []byte("text/plain"), svn.NodeFile); err != nil {
		t.Fatalf("Validate valid mime-type: %v", err)
	}
	if err := Validate("invalid name!", []byte("v"), svn.NodeFile); err == nil {
		t.Fatal("Validate accepted invalid property name")
	}
	if err := Validate(Executable, []byte("*"), svn.NodeDir); err == nil {
		t.Fatal("Validate accepted svn:executable on directory")
	}
}
