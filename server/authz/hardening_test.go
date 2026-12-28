package authz

import (
	"bytes"
	"errors"
	"io"
	"path"
	"strings"
	"sync"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

// TestZeroValueAuthzFailsClosed verifies that an unparsed zero-value &Authz{}
// denies all access rather than failing open through global()'s min=write init.
func TestZeroValueAuthzFailsClosed(t *testing.T) {
	t.Parallel()
	var zero Authz
	for _, repo := range []string{"", "repo"} {
		for _, p := range []string{"", "/", "/trunk", "/trunk/secret"} {
			for _, user := range []string{"", "alice"} {
				for _, acc := range []Access{None, Read, Write, Read | Recursive, Write | Recursive} {
					if zero.Check(repo, p, user, acc) {
						t.Fatalf("(&Authz{}).Check(%q, %q, %q, %d) = true, want false", repo, p, user, acc)
					}
				}
			}
		}
	}
}

// TestCanonicalPathConformity verifies that our single-pass zero-alloc
// canonical() matches stdlib path.IsAbs && !NUL && path.Clean(p) == p across
// valid, borderline, and malicious path inputs.
func TestCanonicalPathConformity(t *testing.T) {
	t.Parallel()
	cases := []string{
		"", "/", "//", "///", "/a", "/a/", "/a/b", "/a/b/", "/a//b",
		"a", "a/b", ".", "..", "/.", "/..", "/./a", "/../a", "/a/.", "/a/..",
		"/a/./b", "/a/../b", "/.hidden", "/..hidden", "/a..b", "/a.b", "/...",
		"/a\x00b", "/\x00", "/trunk/üñîçødé/file.txt",
	}
	for _, p := range cases {
		want := path.IsAbs(p) && !strings.ContainsRune(p, 0) && path.Clean(p) == p
		if got := canonical(p); got != want {
			t.Errorf("canonical(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestDefensiveRuleAndMemberGuards(t *testing.T) {
	t.Parallel()
	var c acl
	if err := c.parsePath("", "bad", false); err == nil {
		t.Fatal("parsePath(\"\") succeeded, want error")
	}
	if err := c.parsePath("relative", "bad", false); err == nil {
		t.Fatal("parsePath(\"relative\") succeeded, want error")
	}
	if seg := globSegment("*"); seg.kind != anySegment {
		t.Fatalf("globSegment(\"*\") = %+v, want anySegment", seg)
	}
	if seg := globSegment(`\*`); seg.kind != literal || seg.pattern != "*" {
		t.Fatalf("globSegment(`\\*`) = %+v, want literal '*'", seg)
	}
	var p parser
	if child, err := p.addMember(&group{}, ""); child != nil || err != nil {
		t.Fatalf("addMember(\"\") = (%v, %v), want (nil, nil)", child, err)
	}
}

// TestConcurrentSuffixGlobLookup verifies that pooled lookupScratch.revBuf is
// isolated across concurrent goroutines evaluating suffix glob rules.
func TestConcurrentSuffixGlobLookup(t *testing.T) {
	t.Parallel()
	model, err := Parse(strings.NewReader(`
[/]
* = r
[:glob:/**/*secret.txt]
alice = rw
bob =
`), nil)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 200 {
				if !model.Check("r", "/a/b/my-secret.txt", "alice", Write) {
					t.Error("alice denied write on suffix-glob path")
					return
				}
				if model.Check("r", "/a/b/my-secret.txt", "bob", Read) {
					t.Error("bob allowed read on denied suffix-glob path")
					return
				}
				if !model.Check("r", "/a/b/public.txt", "bob", Read) {
					t.Error("bob denied read on non-matching path")
					return
				}
			}
		})
	}
	wg.Wait()
}

type endlessRepeatReader struct {
	b byte
}

func (r endlessRepeatReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = r.b
	}
	return len(p), nil
}

func TestParseBoundsNewlineFreeAndOversizedStreams(t *testing.T) {
	t.Parallel()
	// A newline-free stream exceeding maxAuthzStreamBytes must fail cleanly with ErrMalformedFile.
	_, err := Parse(io.LimitReader(endlessRepeatReader{b: 'a'}, maxAuthzStreamBytes+4096), nil)
	if !errors.Is(err, svn.ErrMalformedFile) {
		t.Fatalf("Parse(oversized newline-free rules) = %v, want ErrMalformedFile", err)
	}

	// Global groups stream is bounded identically.
	_, err = Parse(strings.NewReader("[/]\n* = r\n"), io.LimitReader(endlessRepeatReader{b: '#'}, maxAuthzStreamBytes+4096))
	if !errors.Is(err, svn.ErrMalformedFile) {
		t.Fatalf("Parse(oversized global groups) = %v, want ErrMalformedFile", err)
	}
}

func TestDoubleSuffixReversalParityWithApacheAuthz(t *testing.T) {
	t.Parallel()
	// Two active nodes with suffix sub-patterns on the same segment flip the
	// shared segment to reversed on the first node and back to forward on the
	// second, matching Apache Subversion 1.15.0 authz.c in-place reversal.
	model, err := Parse(strings.NewReader(`
[/]
* =
[:glob:/a/*.txt/leaf]
alice = r
[:glob:/*/*.log/leaf]
alice = rw
[:glob:/a/cba/after]
alice = r
`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !model.Check("r", "/a/doc.txt/leaf", "alice", Read) {
		t.Fatal("expected single suffix rule to grant read")
	}
	// globSegment("*.log") stores the byte-reversed prefix "gol.".
	// On "/a/gol.x/leaf": first node (/a) reverses "gol.x" -> "x.log", then
	// second node (/*) reverses "x.log" back -> "gol.x", which has prefix "gol."
	// and therefore matches; "/a/x.log/leaf" double-reverses back to "x.log"
	// (no "gol." prefix) and therefore does NOT match.
	if !model.Check("r", "/a/gol.x/leaf", "alice", Write) {
		t.Fatal("expected second suffix node to observe double-reversed segment matching reversed prefix 'gol.'")
	}
	if model.Check("r", "/a/x.log/leaf", "alice", Write) {
		t.Fatal("unexpected match when double-reversed segment returns to forward 'x.log'")
	}
}

func TestReversedSegmentMultipleComplexGlobs(t *testing.T) {
	t.Parallel()
	// First active node (/a) has a suffix rule and reverses the segment; second
	// active node (/*) has multiple complex globs matching the reversed segment.
	model, err := Parse(strings.NewReader(`
[/]
* =
[:glob:/a/*.suffix/end]
alice = r
[:glob:/*/x?y*z/end]
alice = r
[:glob:/*/dcba*1234/end]
alice = rw
`), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Long segment whose reverse starts with "dcba" and ends with "1234".
	seg := "4321" + strings.Repeat("m", 80) + "abcd"
	if !model.Check("r", "/a/"+seg+"/end", "alice", Write) {
		t.Fatal("expected complex glob on reversed long segment to grant write")
	}
	if model.Check("r", "/a/nonmatching-segment/end", "alice", Read) {
		t.Fatal("unexpected read grant on non-matching reversed segment")
	}
}

func TestParserKeyBufReuseDetectsDuplicateRules(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	b.WriteString("[/]\n* = r\n")
	for i := range 32 {
		b.WriteString("[/dir")
		b.WriteString(strings.Repeat("x", i+1))
		b.WriteString("]\nalice = r\n")
	}
	// Duplicate of an earlier rule must still be caught after keyBuf has been reused many times.
	b.WriteString("[:glob:/dirxxx]\nalice = rw\n")
	if _, err := Parse(strings.NewReader(b.String()), nil); err == nil {
		t.Fatal("expected duplicate rule error after keyBuf reuse")
	}
}

func TestSectionHeaderStopsAtFirstClosingBracket(t *testing.T) {
	t.Parallel()
	// Matching Apache svn_config section-header parsing, startLine ends the
	// section name at the first ']', so [:glob:/[abc]] becomes the literal
	// path "/[abc" rather than a bracket character class matching "/a".
	model, err := Parse(strings.NewReader("[/]\n* =\n[:glob:/[abc]]\nalice = r\n"), nil)
	if err != nil {
		t.Fatalf("Parse([:glob:/[abc]]): %v", err)
	}
	if !model.Check("r", "/[abc", "alice", Read) {
		t.Fatal("expected literal path \"/[abc\" to match truncated section header")
	}
	if model.Check("r", "/a", "alice", Read) {
		t.Fatal("unexpected character-class match for \"/a\"")
	}
}

func TestParseTypedNilReadersAndConcurrentReaderPoolReuse(t *testing.T) {
	t.Parallel()
	var typedNilRules *bytes.Reader
	var rulesIface io.Reader = typedNilRules
	if _, err := Parse(rulesIface, nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("Parse(typed-nil rules) = %v, want ErrIncorrectParams", err)
	}

	var typedNilGroups *bytes.Reader
	var groupsIface io.Reader = typedNilGroups
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 25 {
				az, err := Parse(strings.NewReader("[groups]\ndevs = alice\n[/]\n@devs = rw\n"), groupsIface)
				if err != nil {
					t.Errorf("Parse(valid rules, typed-nil groups) = %v, want nil", err)
					return
				}
				if !az.Check("", "/trunk", "alice", Write) {
					t.Error("expected alice write access when groups reader is typed-nil")
					return
				}
			}
		})
	}
	wg.Wait()

	// Long (> 4 KiB) comment, section, and group lines spill cleanly across ReadSlice chunks,
	// and >16 ACEs in one rule exercise the heap-fallback key sort in expandACL.
	longComment := "# " + strings.Repeat("c", 10_000) + "\n"
	longGroupLine := "devs = " + strings.Repeat("u,", 2500) + "alice\n"
	var manyACEs strings.Builder
	manyACEs.WriteString("\ufeff")
	manyACEs.WriteString(longComment)
	manyACEs.WriteString("[groups]\n")
	manyACEs.WriteString(longGroupLine)
	manyACEs.WriteString("[/]\n@devs = rw\n* = r\n")
	for i := range 20 {
		manyACEs.WriteString("user")
		manyACEs.WriteByte(byte('a' + i))
		manyACEs.WriteString(" = r\n")
	}
	azLong, err := Parse(strings.NewReader(manyACEs.String()), nil)
	if err != nil {
		t.Fatalf("Parse(>4KiB lines + >16 ACEs): %v", err)
	}
	if !azLong.Check("", "/trunk", "alice", Write) || azLong.Check("", "/trunk", "bob", Write) {
		t.Fatal("unexpected access result after >4KiB line spill")
	}
}
