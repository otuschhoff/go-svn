package authz

import (
	"path"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/internal/apr"
)

// Access specifies required permissions. Write implies Read; Recursive also
// requires the permission on all possible descendants.
type Access uint8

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

func canonical(p string) bool {
	return path.IsAbs(p) && !strings.ContainsRune(p, 0) && path.Clean(p) == p
}

func (r *rights) combine(other rights) { r.min &= other.min; r.max |= other.max }

// Ported from subversion/libsvn_repos/authz_info.c (1.15.0): resolve_global_rights, svn_authz__get_global_rights
func (a *Authz) global(repo, user string) (rights, bool) {
	g := a.users[user]
	if user == "" {
		g = a.anon
	} else if g == nil {
		g = a.neg
	}
	result := rights{min: write}
	found := false
	resolve := func(g *globalRights) {
		if g == nil {
			return
		}
		result.combine(g.any)
		if r, ok := g.perRepo[repo]; ok {
			result.combine(r)
			found = true
		}
	}
	resolve(g)
	if user != "" {
		resolve(a.authn)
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

func (a *Authz) pushFront(e *filteredEntry) {
	e.prev = nil
	e.next = a.lruHead
	if a.lruHead != nil {
		a.lruHead.prev = e
	} else {
		a.lruTail = e
	}
	a.lruHead = e
}

func (a *Authz) unlink(e *filteredEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		a.lruHead = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		a.lruTail = e.prev
	}
	e.prev, e.next = nil, nil
}

// Ported from subversion/libsvn_repos/authz.c (1.15.0): get_user_rules, filter_tree, create_user_authz, process_acl, insert_path
func (a *Authz) tree(repo, user string) *filteredTree {
	// authz.c:filter_tree also caches filtered rules by repository and user.
	key := [2]string{repo, user}
	a.mu.Lock()
	if cached := a.filtered[key]; cached != nil {
		if cached != a.lruHead {
			a.unlink(cached)
			a.pushFront(cached)
		}
		tree := cached.tree
		a.mu.Unlock()
		return tree
	}
	if call := a.inflight[key]; call != nil {
		a.mu.Unlock()
		<-call.done
		if call.failed || call.tree == nil {
			// Safe fail-closed fallback if the leader panicked while building.
			return &filteredTree{}
		}
		return call.tree
	}
	if a.inflight == nil {
		a.inflight = make(map[[2]string]*treeCall)
	}
	call := &treeCall{done: make(chan struct{})}
	a.inflight[key] = call
	a.mu.Unlock()

	completed := false
	defer func() {
		a.mu.Lock()
		delete(a.inflight, key)
		if completed && call.tree != nil {
			a.storeFilteredLocked(key, call.tree)
		} else {
			call.failed = true
		}
		a.mu.Unlock()
		close(call.done)
	}()

	call.tree = a.buildFilteredTree(repo, user)
	completed = true
	return call.tree
}

func (a *Authz) storeFilteredLocked(key [2]string, tree *filteredTree) {
	if a.filtered == nil {
		a.filtered = make(map[[2]string]*filteredEntry)
	}
	if existing := a.filtered[key]; existing != nil {
		a.unlink(existing)
	}
	for len(a.filtered) >= maxFilteredTrees && a.lruTail != nil {
		old := a.lruTail
		a.unlink(old)
		delete(a.filtered, old.key)
	}
	entry := &filteredEntry{key: key, tree: tree}
	a.pushFront(entry)
	a.filtered[key] = entry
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

// Ported from subversion/libsvn_repos/authz.c (1.15.0): init_lockup_state, lookup, next_segment, add_complex_matches
func (t *filteredTree) lookup(path string, need access, recurse bool) bool {
	current := level{localRule: localRule{seq: -1}, limits: rights{min: write}}
	current.add(&t.root)
	var repeated map[*node]bool
	var next level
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
		for _, n := range current.nodes {
			// Nested ** can reach the same state combinatorially. Coalesce
			// repeats unless suffix reversal makes visit order observable.
			if n.kind == recursive && !t.hasSuffix {
				if repeated[n] {
					continue
				}
				if repeated == nil {
					repeated = make(map[*node]bool)
				}
				repeated[n] = true
			}
			next.add(n.literals[part])
			next.add(n.any)
			if n.kind == recursive {
				next.add(n)
			}
			next.matchPrefixes(n.prefixes, part)
			for _, p := range n.complex {
				if apr.Match(p.pattern, part) {
					next.add(p)
				}
			}
			// Apache reverses the shared segment in place for suffix lookup.
			if len(n.suffixes) > 0 {
				b := []byte(part)
				slices.Reverse(b)
				part = string(b)
				next.matchPrefixes(n.suffixes, part)
			}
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

// Ported from subversion/libsvn_repos/authz.c (1.15.0): add_prefix_matches
func (l *level) matchPrefixes(patterns []*node, part string) {
	// Apache visits the longest matching prefix first.
	for _, p := range slices.Backward(patterns) {
		if strings.HasPrefix(part, p.pattern) {
			l.add(p)
		}
	}
}
