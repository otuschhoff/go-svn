package authz

import (
	"slices"
	"strings"
	"sync"

	"github.com/otuschhoff/go-svn/internal/apr"
)

// Access specifies required permissions. Write implies Read; Recursive also
// requires the permission on all possible descendants.
type Access uint8

// Access flags can be combined to request a recursive read or write check.
const (
	None      Access = 0
	Read      Access = 1
	Write     Access = 2
	Recursive Access = 4
)

// Check reports whether user has required access in repo. An empty user is
// anonymous; an empty repo selects only unqualified rules. An empty path asks
// for access anywhere, ignoring Recursive. Other paths must be canonical
// absolute fspaths; relative paths, empty or dot components, trailing slashes
// (except root), and NULs are denied. Check is safe for concurrent use.
//
// Ported from subversion/libsvn_repos/authz.c (1.15.0): svn_repos_authz_check_access
func (a *Authz) Check(repo, path, user string, required Access) bool {
	// Zero-value &Authz{} (not constructed via Parse) has no default root deny
	// ACL; without len(a.acls) == 0 here, global()'s initial min=write would
	// fail open and grant access.
	if a == nil || len(a.acls) == 0 {
		return false
	}
	if path != "" && !canonical(path) {
		return false
	}
	if required & ^(Read|Write|Recursive) != 0 {
		return false
	}
	var need access
	if required&Read != 0 {
		need = read
	}
	if required&Write != 0 {
		need = write
	}
	limits, _ := a.global(repo, user)
	if limits.min&need == need {
		return true
	}
	if limits.max&need != need {
		return false
	}
	if path == "" {
		return true
	}
	return a.tree(repo, user).lookup(path[1:], need, required&Recursive != 0)
}

// canonical reports whether p is a canonical absolute fspath without NUL bytes,
// empty segments, trailing slashes (except "/"), or "." / ".." segments.
// Single-pass and zero-allocation.
func canonical(p string) bool {
	if len(p) == 0 || p[0] != '/' {
		return false
	}
	if len(p) == 1 {
		return true
	}
	if p[len(p)-1] == '/' || strings.IndexByte(p, 0) >= 0 {
		return false
	}
	for part := range strings.SplitSeq(p[1:], "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func (r *rights) combine(other rights) { r.min &= other.min; r.max |= other.max }

// Ported from subversion/libsvn_repos/authz_info.c (1.15.0): resolve_global_rights, svn_authz__get_global_rights.
// Returns the effective global min/max rights and whether repo-specific rules were found.
func (a *Authz) global(repo, user string) (rights, bool) {
	g := a.users[user]
	if user == "" {
		g = a.anon
	} else if g == nil {
		g = a.neg
	}
	result := rights{min: write}
	found := false
	if g != nil {
		result.combine(g.any)
		if r, ok := g.perRepo[repo]; ok {
			result.combine(r)
			found = true
		}
	}
	if user != "" && a.authn != nil {
		result.combine(a.authn.any)
		if r, ok := a.authn.perRepo[repo]; ok {
			result.combine(r)
			found = true
		}
	}
	return result, found || repo == ""
}

type filteredTree struct {
	root      node
	hasSuffix bool
}

type localRule struct {
	seq  int
	bits access
}

type node struct {
	segment
	localRule
	limits                      rights
	literals                    map[string]*node
	any, starstar               *node
	prefixes, suffixes, complex []*node
}

const maxFilteredTrees = 256

// Ported from subversion/libsvn_repos/authz.c (1.15.0): get_user_rules, filter_tree, create_user_authz, process_acl, insert_path
func (a *Authz) tree(repo, user string) *filteredTree {
	// authz.c:filter_tree also caches filtered rules by repository and user.
	key := [2]string{repo, user}
	tree, err := a.filtered.Do(key, maxFilteredTrees, func() (*filteredTree, int, error) {
		built := a.buildFilteredTree(repo, user)
		return built, 1, nil
	})
	if err != nil || tree == nil {
		// Safe fail-closed fallback if the leader panicked while building.
		return &filteredTree{}
	}
	return tree
}

func (a *Authz) buildFilteredTree(repo, user string) *filteredTree {
	t := &filteredTree{}
	var branch []*node
	for index := range a.acls {
		c := &a.acls[index]
		if c.repo != "" && c.repo != repo {
			continue
		}
		g := c.forUser(user)
		if !g.set {
			continue
		}
		n := &t.root
		// Sorted ACLs keep each subtree contiguous. Reuse the common
		// prefix and append only children that have never been seen.
		i := 0
		for i < len(branch) && i < len(c.path) && branch[i].segment == c.path[i] {
			n = branch[i]
			i++
		}
		branch = branch[:i]
		for _, s := range c.path[i:] {
			if s.kind == suffix {
				t.hasSuffix = true
			}
			n = n.insert(s)
			branch = append(branch, n)
		}
		// ACLs are sorted global first, so a matching repository-specific
		// rule replaces the global one even when defined earlier in the file.
		n.localRule = localRule{c.seq, g.bits}
	}
	t.root.finish(-1)
	return t
}

// Ported from subversion/libsvn_repos/authz.c (1.15.0): ensure_node, ensure_node_in_array
func (n *node) insert(s segment) *node {
	c := &node{segment: s, localRule: localRule{seq: -1}}
	switch s.kind {
	case literal:
		if n.literals == nil {
			n.literals = make(map[string]*node)
		}
		n.literals[s.pattern] = c
	case anySegment:
		n.any = c
	case recursive:
		n.starstar = c
	case prefix:
		n.prefixes = append(n.prefixes, c)
	case suffix:
		n.suffixes = append(n.suffixes, c)
	case fnmatch:
		n.complex = append(n.complex, c)
	}
	return c
}

// Ported from subversion/libsvn_repos/authz.c (1.15.0): trim_tree, finalize_tree
func (n *node) finish(latest int) bool {
	if n.starstar != nil {
		latest = max(latest, n.starstar.seq)
	}
	n.limits.min = write
	if n.seq < latest {
		n.seq = -1
	}
	if n.seq >= 0 {
		n.limits.add(n.bits)
	}
	nonempty := n.seq >= 0
	keep := func(c *node) bool {
		if c == nil || !c.finish(latest) {
			return false
		}
		nonempty = true
		n.limits.combine(c.limits)
		return true
	}
	for key, c := range n.literals {
		if !keep(c) {
			delete(n.literals, key)
		}
	}
	if !keep(n.any) {
		n.any = nil
	}
	if !keep(n.starstar) {
		n.starstar = nil
	}
	drop := func(c *node) bool { return !keep(c) }
	n.prefixes = slices.DeleteFunc(n.prefixes, drop)
	n.suffixes = slices.DeleteFunc(n.suffixes, drop)
	n.complex = slices.DeleteFunc(n.complex, drop)
	return nonempty
}

type level struct {
	nodes []*node
	localRule
	limits rights
}

// Ported from subversion/libsvn_repos/authz.c (1.15.0): add_next_node, combine_access, combine_right_limits
func (l *level) add(n *node) {
	for ; n != nil; n = n.starstar { // ** also matches zero segments.
		l.nodes = append(l.nodes, n)
		if l.seq < n.seq {
			l.localRule = n.localRule
		}
		l.limits.combine(n.limits)
	}
}

const (
	defaultLookupCap     = 8
	maxPooledLookupNodes = 256
	maxPooledRepeated    = 64
	maxPooledRevBuf      = 256
)

type lookupScratch struct {
	current  []*node
	next     []*node
	repeated recursiveVisits
	revBuf   []byte
}

func newLookupScratch() *lookupScratch {
	return &lookupScratch{
		current: make([]*node, 0, defaultLookupCap),
		next:    make([]*node, 0, defaultLookupCap),
	}
}

//nolint:gochecknoglobals // process-wide sync.Pool for authz tree traversal scratch buffers
var lookupScratchPool = sync.Pool{
	New: func() any { return newLookupScratch() },
}

func acquireLookupScratch() *lookupScratch {
	if s, ok := lookupScratchPool.Get().(*lookupScratch); ok && s != nil {
		return s
	}
	return newLookupScratch()
}

func releaseLookupScratch(s *lookupScratch) {
	if s == nil {
		return
	}
	clear(s.current[:cap(s.current)])
	clear(s.next[:cap(s.next)])
	if cap(s.current) > maxPooledLookupNodes {
		s.current = nil
	} else {
		s.current = s.current[:0]
	}
	if cap(s.next) > maxPooledLookupNodes {
		s.next = nil
	} else {
		s.next = s.next[:0]
	}
	if len(s.repeated) > maxPooledRepeated {
		s.repeated = nil
	} else {
		clear(s.repeated)
	}
	if cap(s.revBuf) > maxPooledRevBuf {
		s.revBuf = nil
	} else {
		s.revBuf = s.revBuf[:0]
	}
	lookupScratchPool.Put(s)
}

// Ported from subversion/libsvn_repos/authz.c (1.15.0): init_lockup_state, lookup, next_segment, add_complex_matches
func (t *filteredTree) lookup(path string, need access, recurse bool) bool {
	scratch := acquireLookupScratch()
	current := level{nodes: scratch.current[:0], localRule: localRule{seq: -1}, limits: rights{min: write}}
	current.add(&t.root)
	next := level{nodes: scratch.next[:0]}
	repeated := scratch.repeated
	revBuf := scratch.revBuf[:0]
	defer func() {
		scratch.current = current.nodes
		scratch.next = next.nodes
		scratch.repeated = repeated
		scratch.revBuf = revBuf
		releaseLookupScratch(scratch)
	}()
	// Apache consumes one empty segment when looking up the root.
	for part := range strings.SplitSeq(path, "/") {
		if current.limits.max&need != need {
			return false
		}
		if current.limits.min&need == need {
			return true
		}
		next = level{nodes: next.nodes[:0], localRule: localRule{seq: -1}, limits: rights{min: write}}
		clear(repeated)
		reversed := false
		for _, n := range current.nodes {
			if repeated.skip(n, t.hasSuffix) {
				continue
			}
			reversed, revBuf = next.matchChildren(n, part, reversed, revBuf)
		}
		if next.seq < 0 {
			next.localRule = current.localRule
			next.limits.add(current.bits)
		}
		current, next = next, current
		if len(current.nodes) == 0 {
			break
		}
	}
	if recurse {
		return current.limits.min&need == need
	}
	return current.bits&need == need
}

// Nested ** can reach the same state combinatorially. Coalesce repeats
// unless suffix reversal makes visit order observable.
type recursiveVisits map[*node]bool

func (v *recursiveVisits) skip(n *node, hasSuffix bool) bool {
	if n.kind != recursive || hasSuffix {
		return false
	}
	if (*v)[n] {
		return true
	}
	if *v == nil {
		*v = make(recursiveVisits)
	}
	(*v)[n] = true
	return false
}

func (l *level) matchChildren(n *node, origPart string, reversed bool, revBuf []byte) (bool, []byte) {
	if reversed {
		return l.matchReversedChildren(n, origPart, revBuf), revBuf
	}
	if len(n.literals) > 0 {
		l.add(n.literals[origPart])
	}
	l.add(n.any)
	if n.kind == recursive {
		l.add(n)
	}
	l.matchPrefixes(n.prefixes, origPart)
	for _, p := range n.complex {
		if apr.Match(p.pattern, origPart) {
			l.add(p)
		}
	}
	// Apache reverses the shared segment in place for suffix lookup; track the
	// reversed state against pooled revBuf so suffix lookups do not allocate.
	if len(n.suffixes) > 0 {
		revBuf = append(revBuf[:0], origPart...)
		slices.Reverse(revBuf)
		l.matchPrefixesBytes(n.suffixes, revBuf)
		return true, revBuf
	}
	return false, revBuf
}

func (l *level) matchReversedChildren(n *node, origPart string, revBuf []byte) bool {
	if len(n.literals) > 0 {
		l.add(n.literals[string(revBuf)])
	}
	l.add(n.any)
	if n.kind == recursive {
		l.add(n)
	}
	l.matchPrefixesBytes(n.prefixes, revBuf)
	if len(n.complex) > 0 {
		// Convert revBuf once for all complex patterns on this node instead of
		// allocating a string per pattern on long segments.
		revPart := string(revBuf)
		for _, p := range n.complex {
			if apr.Match(p.pattern, revPart) {
				l.add(p)
			}
		}
	}
	if len(n.suffixes) > 0 {
		l.matchPrefixes(n.suffixes, origPart)
		return false
	}
	return true
}

// Ported from subversion/libsvn_repos/authz.c (1.15.0): add_prefix_matches
func (l *level) matchPrefixes(patterns []*node, part string) {
	// Apache visits the longest matching prefix first.
	for _, p := range slices.Backward(patterns) {
		if strings.HasPrefix(part, p.pattern) {
			l.add(p)
		}
	}
}

func (l *level) matchPrefixesBytes(patterns []*node, part []byte) {
	for _, p := range slices.Backward(patterns) {
		if len(part) >= len(p.pattern) && string(part[:len(p.pattern)]) == p.pattern {
			l.add(p)
		}
	}
}
