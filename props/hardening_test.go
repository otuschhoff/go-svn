package props

import (
	"bytes"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestKeywordsRejectsNULAndInvalidUTF8(t *testing.T) {
	t.Parallel()
	for _, bad := range [][]byte{
		[]byte("Id\x00Rev"),
		{0xff, 0xfe, 'I', 'd'},
	} {
		if _, err := Canonicalize(Keywords, bad, svn.NodeFile); err == nil {
			t.Errorf("Canonicalize(svn:keywords, %q) succeeded, want error", bad)
		}
	}
}

func TestExternalsRejectsEmptyQuotedFieldsAndNUL(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{
		`^/repo "" local`,
		`"" local`,
		`^/repo ''`,
		`^/repo ""''`,
		"^/repo bad\x00target",
	} {
		if _, err := Canonicalize(Externals, []byte(bad), svn.NodeDir); err == nil {
			t.Errorf("Canonicalize(svn:externals, %q) succeeded, want error", bad)
		}
	}
	if _, err := Canonicalize(Externals, []byte(`^/repo ""'vendor dir'`), svn.NodeDir); err != nil {
		t.Fatalf("Canonicalize adjacent quoted external target failed: %v", err)
	}
	if err := validateExternalLocalPath("dir\x00sub"); err == nil {
		t.Fatal("validateExternalLocalPath accepted NUL byte")
	}
}

func TestDetectMIMETypeSniffWindowConformity(t *testing.T) {
	t.Parallel()
	// Apache libsvn_subr/io.c:svn_io_detect_mimetype2 sniffs the first 1024 bytes.
	at1023 := bytes.Repeat([]byte("a"), mimeSniffBytes)
	at1023[mimeSniffBytes-1] = 0
	if got := DetectMIMEType("noext", at1023); got != mimeOctetStream {
		t.Fatalf("NUL at byte 1023: got %q, want %q", got, mimeOctetStream)
	}

	at1024 := append(bytes.Repeat([]byte("a"), mimeSniffBytes), 0)
	if got := DetectMIMEType("noext", at1024); got != mimeTextPlain {
		t.Fatalf("NUL at byte 1024: got %q, want %q", got, mimeTextPlain)
	}
}

func TestTranslateKeywordIntoConformity(t *testing.T) {
	t.Parallel()
	values := KeywordValues{"Rev": "42", "Author": "alice", "Empty": "", "Long": strings.Repeat("x", 300)}
	var buf [maxKeywordBytes + 2]byte

	cases := []struct {
		name   string
		in     string
		expand bool
		want   string
		ok     bool
	}{
		{"expand_basic", "$Rev$", true, "$Rev: 42 $", true},
		{"contract_basic", "$Rev: 42 $", false, "$Rev$", true},
		{"expand_empty", "$Empty$", true, "$Empty: $", true},
		{"fixed_pad", "$Rev::      $", true, "$Rev:: 42   $", true},
		{"fixed_truncate", "$Author::    $", true, "$Author:: al#$", true},
		{"fixed_contract", "$Author:: al#$", false, "$Author::    $", true},
		{"malformed_colon_no_spaces", "$Rev:42$", true, "$Rev:42$", false},
		{"unknown_keyword", "$Nope$", true, "$Nope$", false},
		{"long_value_capped", "$Long$", true, "$Long: " + strings.Repeat("x", maxKeywordNameBytes-len("Long")) + " $", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := translateKeywordInto(buf[:0], []byte(tc.in), values, tc.expand)
			if ok != tc.ok || string(got) != tc.want {
				t.Fatalf("translateKeywordInto(%q, expand=%v) = (%q, %v), want (%q, %v)",
					tc.in, tc.expand, string(got), ok, tc.want, tc.ok)
			}
		})
	}
}
