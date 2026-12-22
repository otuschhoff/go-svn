package authz

import (
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/otuschhoff/go-svn/svn"
)

func TestInvalid(t *testing.T) {
	for _, tc := range []struct{ rules, groups, msg string }{
		{"[Groups]", "", "Section is not valid"},
		{"[/]\n[/]", "", "more than once"},
		{"", "[groups]\n[groups]", "more than once"},
		{"", "[aliases]", "not valid in the global group file"},
		{"[groups]\ng=a", "[groups]", "cannot contain any groups"},
		{"[groups]\n@g=a", "", "Group name"},
		{"", "[groups]\n*g=a", "Global group name"},
		{"[groups]\ng=a\ng=b", "", "override definition of group"},
		{"", "[groups]\ng=a\ng=b", "override definition of global group"},
		{"[aliases]\n~x=a", "", "Alias name"},
		{"[aliases]\nx=a\nx=b", "", "override definition of alias"},
		{"[:/foo]", "", "Empty repository name"},
		{"[:glob::/]", "", "Empty repository name"},
		{"[:Glob:/]", "", "Invalid type token"},
		{"[repo:relative]", "", "Section is not valid"},
		{"[/foo//bar]", "", "empty name"},
		{"[/foo/]", "", "Non-canonical"},
		{"[/./foo]", "", "Found '.'"},
		{"[:glob:r:/foo/..]", "", "Found '..'"},
		{"[/abc]\n[:glob:/a\\bc]", "", "same rule"},
		{"[:glob:/**/*/**]\n[:glob:/*/**]", "", "same rule"},
		{"[/]\n~~x=r", "", "more than one inversion"},
		{"[/]\n**=r", "", "single '*'"},
		{"[/]\n~*=r", "", "never match"},
		{"[/]\n$Authenticated=r", "", "Access entry token"},
		{"[/]\n*=rx", "", "access mode 'x'"},
		{"[/]\nx=w", "", "Write-only"},
		{"[/]\n@g=r", "", "undefined group"},
		{"[/]\n~&x=r", "", "never defined"},
		{"[groups]\ng=&x", "", "never defined"},
		{"", "[groups]\ng=@x", "Undefined group"},
		{"[groups]\ng=@g", "", "Recursive definition"},
		{"[groups]\ng=@a\na=@b\nb=@a", "", "Recursive definition"},
	} {
		t.Run(tc.rules+tc.groups, func(t *testing.T) {
			var groups io.Reader
			if tc.groups != "" {
				groups = strings.NewReader(tc.groups)
			}
			a, err := Parse(strings.NewReader(tc.rules), groups)
			if a != nil || !errors.Is(err, svn.ErrAuthzInvalidConfig) || !strings.Contains(err.Error(), tc.msg) || !strings.Contains(err.Error(), "line ") {
				t.Fatalf("got %v, %v; want invalid config containing %q", a, err, tc.msg)
			}
		})
	}
}

func TestStreamErrors(t *testing.T) {
	for _, s := range []string{"x=r", "[/", " [/]", " #", "[/]\n x=r", "[/]\nx", "[/]\nx=r\n\n x"} {
		if a, err := Parse(strings.NewReader(s), nil); a != nil || !errors.Is(err, svn.ErrMalformedFile) {
			t.Errorf("%q: %v, %v", s, a, err)
		}
	}
	if a, err := Parse(strings.NewReader("[/]"), iotest.ErrReader(io.ErrUnexpectedEOF)); a != nil || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read error: %v, %v", a, err)
	}
}

func TestStreamContinuationErrorLocation(t *testing.T) {
	const want = "authz: line 2: The access mode 'x' in access entry 'alice' of rule [/] is not valid"
	for _, end := range []string{"", "\n[/next]"} {
		a, err := Parse(strings.NewReader("[/]\nalice = r\n x"+end), nil)
		if a != nil || !errors.Is(err, svn.ErrAuthzInvalidConfig) || err.Error() != want {
			t.Fatalf("got %v, %v; want %q", a, err, want)
		}
	}
}

func TestAliasInversionCollision(t *testing.T) {
	// merge_alias_ace asserts that equal keys have equal inversion flags.
	a, err := Parse(strings.NewReader("[aliases]\nx=~u\n[/]\n~u=r\n&x=rw"), nil)
	if a != nil || !errors.Is(err, svn.ErrAssertionFail) {
		t.Fatalf("collision: %v, %v", a, err)
	}
}

func TestMerge(t *testing.T) {
	a, err := Parse(strings.NewReader("[/]\n*=\n$authenticated=r\nuser=rw\nuser=\n~user=r\n~user=rw\n[/z]\n*=rw\n[/a]\n*=r"), nil)
	if err != nil {
		t.Fatal(err)
	}
	root := a.acls[0]
	if root.anon != (grant{set: true}) || root.authn.bits != read || root.neg.bits != write || len(root.entries) != 2 || root.entries[0].bits != write || root.entries[1].bits != write || a.acls[1].seq != 3 {
		t.Fatalf("%+v", a.acls)
	}
}

func TestSelectors(t *testing.T) {
	a, err := Parse(strings.NewReader("\ufeff[/A] ignored\r\n@G:r\n~@empty=r\n&x=\nA B=w r r\n~&x=r\na b=r\n[groups]\nG=, $authenticated,\n &x, @empty,\nempty=\n[aliases]\nx=A B"), nil)
	if err != nil {
		t.Fatal(err)
	}
	root, c := a.acls[0], a.acls[1]
	if root.seq != 0 || !root.anon.set || !root.authn.set || !root.neg.set || c.neg.bits != read || len(c.entries) != 4 {
		t.Fatalf("%+v", a.acls)
	}
	e := c.entries
	if !e[0].members["$authenticated"] || !e[0].members["A B"] || e[1].bits != write || e[2].name != "a b" || !e[3].inverted || e[3].name != "A B" {
		t.Fatalf("%+v", e)
	}
}

func TestPaths(t *testing.T) {
	a, err := Parse(strings.NewReader(`[groups]
[:glob:R:/a\*/x*/ *a/*é/**/**/*/a\?b?/a\]
[/A:*]
[//ignored]`), strings.NewReader("[groups]"))
	if err != nil {
		t.Fatal(err)
	}
	want := []segment{{literal, "a*"}, {prefix, "x"}, {fnmatch, " *a"}, {suffix, "\xa9\xc3"}, {anySegment, ""}, {recursive, ""}, {fnmatch, `a\?b?`}, {literal, `a\`}}
	if len(a.acls) != 3 || a.acls[0].seq != 3 || a.neg != nil || a.acls[1].path[0] != (segment{literal, "A:*"}) || !slices.Equal(a.acls[2].path, want) {
		t.Fatalf("%+v", a.acls)
	}
}

func FuzzParse(f *testing.F) {
	f.Add(fixture(f, "authz.rules"), fixture(f, "authz.groups"))
	f.Add("[groups]\ng=@g", "")
	f.Add("[/]\n*=r", "")
	f.Fuzz(func(t *testing.T, r, g string) {
		parse := func() (*Authz, error) {
			var groups io.Reader
			if g != "" {
				groups = strings.NewReader(g)
			}
			return Parse(strings.NewReader(r), groups)
		}
		a, err := parse()
		if err != nil {
			if a != nil {
				t.Fatal("partial model")
			}
			return
		}
		b, err := parse()
		if err != nil || a == nil || b == nil {
			t.Fatalf("inconsistent parse: %v", err)
		}
		// Compare the parsed policy, not the mutable filtered-tree cache.
		if !reflect.DeepEqual(a.acls, b.acls) || !reflect.DeepEqual(a.users, b.users) ||
			!reflect.DeepEqual(a.anon, b.anon) || !reflect.DeepEqual(a.authn, b.authn) || !reflect.DeepEqual(a.neg, b.neg) {
			t.Fatal("inconsistent authorization policy")
		}
	})
}
