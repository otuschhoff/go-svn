package authz

import (
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/apr"
)

// Ported from subversion/tests/libsvn_repos/authz-test.c (1.15.0): test_global_rights
func TestGlobalRights(t *testing.T) {
	const first = `[/public]
* = r
[greek:/A]
userA = rw
[repo:/A]
userA = r
[repo:/B]
userA = rw
[greek:/B]
userB = rw
`
	const second = `[/]
userA = r
[/public]
userB = rw
[repo:/]
userA = rw
`
	const third = `[/]
userA = r
[greek:/public]
userB = rw
[repo:/users]
$authenticated = rw
`
	for _, tc := range []struct {
		rules, repo string
		max         [4]access
		found       [4]bool
	}{
		{first, "", [4]access{read, read, read, read}, [4]bool{true, true, true, true}},
		{first, "greek", [4]access{read, write, write, read}, [4]bool{false, true, true, false}},
		{first, "repo", [4]access{read, write, read, read}, [4]bool{false, true}},
		{first, "X", [4]access{read, read, read, read}, [4]bool{}},
		{second, "", [4]access{0, read, write, 0}, [4]bool{true, true, true, true}},
		{second, "greek", [4]access{0, read, write, 0}, [4]bool{}},
		{third, "", [4]access{0, read, 0, 0}, [4]bool{true, true, true, true}},
		{third, "greek", [4]access{0, read, write, 0}, [4]bool{false, false, true}},
		{third, "repo", [4]access{0, write, write, write}, [4]bool{false, true, true, true}},
	} {
		a, err := Parse(strings.NewReader(tc.rules), nil)
		if err != nil {
			t.Fatal(err)
		}
		for i, user := range []string{"", "userA", "userB", "userC"} {
			got, found := a.global(tc.repo, user)
			if got != (rights{max: tc.max[i]}) || found != tc.found[i] {
				t.Errorf("%q %q got %+v %t want min=0 max=%d %t", tc.repo, user, got, found, tc.max[i], tc.found[i])
			}
		}
	}
}

// Ported from subversion/tests/libsvn_repos/authz-test.c (1.15.0): issue_4741_groups, reposful_reposless_stanzas_inherit
func TestCheckAccess(t *testing.T) {
	const groups = `[groups]
g1 = userA
g2 = userB
g = @g1, @g2
[/]
* =
@g = rw
`
	const inherit = `[groups]
company = user1, user2, user3
customer = customer1, customer2
[/]
@company = rw
[project1:/]
@customer = r
[project2:/]
`
	for _, tc := range []struct {
		rules, repo, path, user string
		required                Access
	}{
		{groups, "repo", "/", "userA", Write},
		{groups, "repo", "/", "userB", Write},
		{inherit, "project1", "/foo", "user1", Write | Recursive},
	} {
		a, err := Parse(strings.NewReader(tc.rules), nil)
		if err != nil {
			t.Fatal(err)
		}
		if !a.Check(tc.repo, tc.path, tc.user, tc.required) {
			t.Errorf("denied %+v", tc)
		}
	}
}

func TestCheckCanonical(t *testing.T) {
	a, err := Parse(strings.NewReader("[/]\n* = rw\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"a", "//", "/a//b", "/a/.", "/./b", "/a/../b", "/..", "/a/", "/a\x00b"} {
		if a.Check("", path, "", Read) {
			t.Errorf("accepted %q", path)
		}
	}
}

func TestConcurrentCheck(t *testing.T) {
	a, err := Parse(strings.NewReader(fixture(t, "eval/repos.authz")), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		repo, user string
		want       bool
	}{
		{"proj", "alice", false}, {"", "alice", true}, {"proj", "bob", true}, {"proj", "", true},
	} {
		t.Run(tc.repo+"-"+tc.user, func(t *testing.T) {
			t.Parallel()
			for range 100 {
				if a.Check(tc.repo, "/src", tc.user, Read) != tc.want {
					t.Fatal("wrong filtered tree")
				}
			}
		})
	}
}

func TestLookupSharesReversedSegment(t *testing.T) {
	// The literal branch's suffix lookup reverses the segment before the * branch sees it.
	a, err := Parse(strings.NewReader("[:glob:/alpha/*zz]\n* = r\n[:glob:/*/ba]\n* = rw\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !a.Check("", "/alpha/ab", "", Write) || a.Check("", "/alpha/ba", "", Write) {
		t.Fatal("suffix search did not preserve Apache's shared segment order")
	}
}

func TestNestedRecursive(t *testing.T) {
	rules := "[:glob:" + strings.Repeat("/**/x", 12) + "/end]\n* = r\n"
	a, err := Parse(strings.NewReader(rules), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !a.Check("", strings.Repeat("/x", 48)+"/end", "", Read) {
		t.Fatal("nested ** did not match")
	}
}

func TestAPRMatch(t *testing.T) {
	for _, tc := range []struct {
		pattern, name string
		want          bool
	}{
		{"[abc]", "b", true},
		{"[!a-c]", "b", false},
		{"[^a-c]", "d", true},
		{"[]a]", "]", true},
		{`[\]]`, "]", true},
		{"[ab?", "[abc", true},
		{`a\`, `a\`, true},
		{`\*?`, "*a", true},
		{"?", "é", false},
		{"??", "é", true},
		{"*a*b?", ".aabz", true},
		{"a*b", "aB", false},
	} {
		if apr.Match(tc.pattern, tc.name) != tc.want {
			t.Errorf("%q vs %q want %t", tc.pattern, tc.name, tc.want)
		}
	}
}
