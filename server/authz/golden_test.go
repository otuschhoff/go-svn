package authz

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
)

func fixture(t testing.TB, name string) string {
	t.Helper()
	data, err := os.ReadFile("../../testdata/authz/" + name) //nolint:gosec // fixture names come from the authz test tables
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestAuthzParse(t *testing.T) {
	a, err := Parse(strings.NewReader(fixture(t, "authz.rules")), strings.NewReader(fixture(t, "authz.groups")))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := a.dump(), fixture(t, "parse.golden"); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func mode(x access) string {
	return map[access]string{0: "", read: "r", writeFlag: "w", write: "rw"}[x]
}

// Ported from subversion/tests/libsvn_repos/authz-test.c (1.15.0): rule_string, has_glob
func ruleString(path []segment) string {
	if len(path) == 0 {
		return "     [/]"
	}
	tag := "     "
	var b strings.Builder
	for _, s := range path {
		if s.kind != literal {
			tag = "glob:"
		}
		switch s.kind {
		case literal:
			b.WriteString("//" + s.pattern)
		case prefix:
			b.WriteString("/#" + s.pattern + "*")
		case suffix:
			p := []byte(s.pattern)
			slices.Reverse(p)
			b.WriteString("/#*" + string(p))
		case anySegment:
			b.WriteString("/*")
		case recursive:
			b.WriteString("/**")
		case fnmatch:
			b.WriteString("/%" + s.pattern)
		}
	}
	return tag + "[" + b.String() + "]"
}

// Ported from subversion/tests/libsvn_repos/authz-test.c (1.15.0): test_authz_parse
func (a *Authz) dump() string {
	const user, repo = "wunga", "bloop"
	var b strings.Builder
	printf := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }
	printf("Access check for ('%s', '%s')\n", user, repo)
	r, found := a.global(repo, user)
	status := "implicit"
	if found {
		status = "explicit"
	}
	printf("Global rights: min=%s, max=%s (%s)\n\n[rules]\n", mode(r.min), mode(r.max), status)
	groups := map[string]map[string]bool{}
	for _, c := range a.acls {
		if x := c.forUser(user); x.set && (c.repo == "" || c.repo == repo) {
			printf("Match = %s\n", mode(x.bits))
		}
		printf("   Sequence:   %d\n   Repository: [%s]\n   Rule:  %s\n", c.seq, c.repo, ruleString(c.path))
		all := c.anon.bits & c.authn.bits
		if c.anon.set && c.authn.set {
			printf("       * = %s\n", mode(all))
		}
		if c.anon.bits&^all != 0 {
			printf("       $anonymous = %s\n", mode(c.anon.bits))
		}
		if c.authn.bits&^all != 0 {
			printf("       $authenticated = %s\n", mode(c.authn.bits))
		}
		for _, e := range c.entries {
			sign := " "
			if e.inverted {
				sign = "~"
			}
			printf("      %s%s = %s\n", sign, e.name, mode(e.bits))
			if e.members != nil {
				groups[e.name] = e.members
			}
		}
		printf("\n\n")
	}
	printf("[groups]\n")
	for _, g := range slices.Sorted(maps.Keys(groups)) {
		printf("   %s = %s\n", g, strings.Join(slices.Sorted(maps.Keys(groups[g])), ", "))
	}
	printf("\n\n[users]\n")
	show := func(name string, g *globalRights) {
		if g == nil {
			return
		}
		printf("   %s\n", name)
		line := func(k string, r rights) { printf("      %s = all:%s  some:%s\n", k, mode(r.min), mode(r.max)) }
		line("[all]", g.all)
		line("[any]", g.any)
		for _, k := range slices.Sorted(maps.Keys(g.perRepo)) {
			line(k, g.perRepo[k])
		}
	}
	show("$anonymous", a.anon)
	show("$authenticated", a.authn)
	for _, u := range slices.Sorted(maps.Keys(a.users)) {
		show(u, a.users[u])
	}
	printf("\n\n")
	return b.String()
}
