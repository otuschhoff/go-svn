package authz

import (
	"path"
	"strings"
	"sync"
	"testing"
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
