// Package authz parses Subversion path-based authorization files.
// Derived from Apache Subversion 1.15.0 (Apache License 2.0).
package authz

import "sync"

type treeCall struct {
	done   chan struct{}
	tree   *filteredTree
	failed bool
}

type filteredEntry struct {
	prev, next *filteredEntry
	key        [2]string
	tree       *filteredTree
}

// Authz is an immutable authorization model. ACLs are sorted by path and
// repository; seq preserves definition order for resolving equivalent matches.
type Authz struct {
	acls             []acl
	anon, authn, neg *globalRights
	users            map[string]*globalRights
	mu               sync.Mutex
	lruHead, lruTail *filteredEntry
	filtered         map[[2]string]*filteredEntry
	inflight         map[[2]string]*treeCall
}

type acl struct {
	seq              int
	repo             string
	path             []segment
	anon, authn, neg grant
	entries          []ace
}

type ace struct {
	name     string
	members  map[string]bool // nil for a concrete user
	inverted bool
	bits     access
}

type access byte

const (
	read      access = 0x20
	writeFlag access = 0x40
	write            = read | writeFlag
)

// An explicit denial is different from an absent selector.
type grant struct {
	bits access
	set  bool
}

func (g *grant) add(x access) { g.set = true; g.bits |= x }

type rights struct{ min, max access }
type globalRights struct {
	all, any rights
	perRepo  map[string]rights
}

// Ported from subversion/libsvn_repos/authz_parse.c (1.15.0): init_rights, init_global_rights
func newRights() *globalRights {
	return &globalRights{all: rights{min: write}, any: rights{min: write}, perRepo: make(map[string]rights)}
}

// Ported from subversion/libsvn_repos/authz_parse.c (1.15.0): prepare_global_rights
func (a *Authz) prepare(user string) {
	if a.users[user] == nil {
		a.users[user] = newRights()
	}
}

// Ported from subversion/libsvn_repos/authz_parse.c (1.15.0): update_rights
func (r *rights) add(bits access) { r.min &= bits; r.max |= bits }

// Ported from subversion/libsvn_repos/authz_parse.c (1.15.0): update_global_rights
func (g *globalRights) add(repo string, bits access) {
	g.all.add(bits)
	if repo == "" {
		g.any.add(bits)
		return
	}
	r, ok := g.perRepo[repo]
	if !ok {
		r.min = write
	}
	r.add(bits)
	g.perRepo[repo] = r
}

// Ported from subversion/libsvn_repos/authz_info.c (1.15.0): svn_authz__get_acl_access
// The caller already knows the ACL applies to the repository.
func (c *acl) forUser(user string) grant {
	if user == "" {
		return c.anon
	}
	g := c.authn
	for _, e := range c.entries {
		match := e.name == user
		if e.members != nil {
			match = e.members[user]
		}
		if match != e.inverted {
			g.add(e.bits)
		}
	}
	return g
}

// Ported from subversion/libsvn_repos/authz_parse.c (1.15.0): expand_acl_callback, update_user_rights
func (a *Authz) accumulate(c *acl) {
	update := func(dst **globalRights, g grant) {
		if g.set {
			if *dst == nil {
				*dst = newRights()
			}
			(*dst).add(c.repo, g.bits)
		}
	}
	update(&a.anon, c.anon)
	update(&a.authn, c.authn)
	update(&a.neg, c.neg)
	for user, r := range a.users {
		if g := c.forUser(user); g.set {
			r.add(c.repo, g.bits)
		}
	}
}
