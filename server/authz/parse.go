package authz

import (
	"io"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/svn"
)

type parser struct {
	model   *Authz
	rules   map[string]string
	aliases map[string]string
	groups  map[string]*group
	merged  map[string]pendingACE
	order   []string
	pending []parsedACL
	keyBuf  []byte
}

type group struct {
	loc      location
	pending  []string
	visiting bool
	members  map[string]bool
}

type parsedACL struct {
	acl
	pending []pendingACE
}

type pendingACE struct {
	ace
	loc location
}

const (
	tokenAnonymous        = "$anonymous"
	tokenAuthenticated    = "$authenticated"
	reservedNameStarts    = "@$&*~"
	stackACEKeySlots      = 16
	maxReusableMergedACEs = 64
)

func isNilAuthzReader(r io.Reader) bool {
	if r == nil {
		return true
	}
	switch rv := reflect.ValueOf(r); rv.Kind() { //nolint:exhaustive // only nillable reflect.Kind values can wrap a typed nil
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

// Parse reads authorization rules and an optional separate global groups file.
// On any error it returns a nil model. The caller controls input size.
//
// Ported from subversion/libsvn_repos/authz_parse.c (1.15.0): svn_authz__parse, create_ctor_baton, insert_default_acl
func Parse(rules io.Reader, groups io.Reader) (*Authz, error) {
	if isNilAuthzReader(rules) {
		return nil, svn.ErrIncorrectParams
	}
	deny := grant{set: true}
	p := parser{
		model:   &Authz{users: make(map[string]*globalRights)},
		rules:   make(map[string]string),
		aliases: make(map[string]string),
		groups:  make(map[string]*group),
		pending: []parsedACL{{acl: acl{anon: deny, authn: deny, neg: deny}}},
	}
	if err := p.parseFile(rules, false); err != nil {
		return nil, err
	}
	if !isNilAuthzReader(groups) {
		if len(p.order) > 0 {
			return nil, p.groups[p.order[0]].loc.wrap(invalid("Authz file cannot contain any groups when global groups are being used."))
		}
		if err := p.parseFile(groups, true); err != nil {
			return nil, err
		}
	}
	for _, name := range p.order {
		if err := p.expandGroup(name); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(p.pending, compareACL)
	if len(p.pending) > 1 && len(p.pending[1].path) == 0 && p.pending[1].repo == "" {
		p.pending = p.pending[1:]
		p.pending[0].anon.set = true
		p.pending[0].authn.set = true
	}
	p.model.acls = make([]acl, len(p.pending))
	for i, c := range p.pending {
		if err := p.expandACL(&c); err != nil {
			return nil, err
		}
		p.model.acls[i] = c.acl
		p.model.accumulate(&c.acl)
	}
	return p.model, nil
}

// Ported from subversion/libsvn_repos/authz_parse.c (1.15.0): rules_add_value, groups_add_value, add_alias_definition
func (p *parser) add(section, name, value string, loc location, global bool) error {
	if section != sectionGroups && section != sectionAliases {
		return loc.wrap(p.addAccess(section, name, value, loc))
	}
	kind := "Group"
	if global {
		kind = "Global group"
	} else if section == sectionAliases {
		kind = "Alias"
	}
	if name == "" || strings.IndexByte(reservedNameStarts, name[0]) >= 0 {
		first := name[:min(1, len(name))]
		return loc.wrap(invalid("%s name '%s' may not begin with '%s'", kind, name, first))
	}
	value, _, _ = strings.Cut(value, "\x00")
	if section == sectionAliases {
		key := "&" + name
		if _, ok := p.aliases[key]; ok {
			return loc.wrap(invalid("Can't override definition of alias '%s'", key))
		}
		p.aliases[key] = value
		p.model.prepare(value)
		return nil
	}
	key := "@" + name
	if p.groups[key] != nil {
		return loc.wrap(invalid("Can't override definition of %s '%s'", strings.ToLower(kind), key))
	}
	g := &group{loc: loc}
	for part := range strings.SplitSeq(value, ",") {
		if member := strings.Trim(part, space); member != "" {
			g.pending = append(g.pending, member)
		}
	}
	p.groups[key] = g
	p.order = append(p.order, key)
	return nil
}

// Ported from subversion/libsvn_repos/authz_parse.c (1.15.0): add_access_entry
func (p *parser) addAccess(section, option, value string, loc location) error {
	c := &p.pending[len(p.pending)-1]
	name, inverted := strings.CutPrefix(option, "~")
	var anon, authn bool
	switch {
	case name == "":
		// Reject empty option names ("= r") and bare inversions ("~ = rw");
		// an inverted empty username would otherwise match every authenticated user.
		return invalid("Access entry '%s' in rule [%s] is not valid", option, section)
	case strings.HasPrefix(name, "~"):
		return invalid("Access entry '%s' has more than one inversion; double negatives are not permitted", option)
	case strings.HasPrefix(name, "*"):
		if name != "*" {
			return invalid("Access entry '%s' is not valid; it must be a single '*'", option)
		}
		if inverted {
			return invalid("Access entry '~*' will never match")
		}
		anon, authn = true, true
	case name == tokenAnonymous:
		anon, authn = !inverted, inverted
	case name == tokenAuthenticated:
		anon, authn = inverted, !inverted
	case strings.HasPrefix(name, "$"):
		return invalid("Access entry token '%s' is not valid; should be '$anonymous' or '$authenticated'", option)
	}
	bits, err := parseAccessMode(section, option, value)
	if err != nil {
		return err
	}
	if anon {
		c.anon.add(bits)
	}
	if authn {
		c.authn.add(bits)
	}
	if anon || authn {
		return nil
	}
	if inverted {
		c.neg.add(bits)
	}
	if !strings.HasPrefix(name, "@") && !strings.HasPrefix(name, "&") {
		p.model.prepare(name)
	}
	c.pending = append(c.pending, pendingACE{ace{name: name, inverted: inverted, bits: bits}, loc})
	return nil
}

func parseAccessMode(section, option, value string) (access, error) {
	var bits access
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case 'r':
			bits |= read
		case 'w':
			bits |= writeFlag
		case ' ', '\t', '\v', '\f', '\r', '\n':
		default:
			return 0, invalid("The access mode '%c' in access entry '%s' of rule [%s] is not valid", value[i], option, section)
		}
	}
	if bits == writeFlag {
		return 0, invalid("Write-only access entry '%s' of rule [%s] is not valid", option, section)
	}
	return bits, nil
}

// Ported from subversion/libsvn_repos/authz_parse.c (1.15.0): expand_group_callback, add_to_group
// Use an explicit DFS stack and reuse completed groups, including empty ones.
func (p *parser) expandGroup(name string) error {
	stack := []*group{p.groups[name]}
	for len(stack) > 0 {
		g := stack[len(stack)-1]
		if g.members == nil {
			g.members = make(map[string]bool)
		}
		if len(g.pending) == 0 {
			g.visiting = false
			stack = stack[:len(stack)-1]
			continue
		}
		g.visiting = true
		child, err := p.addMember(g, g.pending[0])
		if err != nil {
			return g.loc.wrap(err)
		}
		if child != nil {
			stack = append(stack, child)
			continue
		}
		g.pending = g.pending[1:]
	}
	return nil
}

// addMember returns a child to expand first if its members are not yet known.
func (p *parser) addMember(g *group, member string) (*group, error) {
	if member == "" {
		return nil, nil //nolint:nilnil // empty member requires no child expansion and is not an error
	}
	switch member[0] {
	case '@':
		child := p.groups[member]
		if child == nil {
			return nil, invalid("Undefined group '%s'", member)
		}
		if child.visiting {
			return nil, invalid("Recursive definition of group '%s'", member)
		}
		if child.members == nil {
			return child, nil
		}
		maps.Copy(g.members, child.members)
	case '&':
		user, ok := p.aliases[member]
		if !ok {
			return nil, invalid("Alias '%s' was never defined", member)
		}
		g.members[user] = true
	default:
		g.members[member] = true
		p.model.prepare(member)
	}
	return nil, nil
}

// Ported from subversion/libsvn_repos/authz_parse.c (1.15.0): merge_alias_ace
func (p *parser) mergeAlias(merged map[string]pendingACE, e pendingACE) error {
	if strings.HasPrefix(e.name, "&") {
		user, ok := p.aliases[e.name]
		if !ok {
			return e.loc.wrap(invalid("Alias '%s' was never defined", e.name))
		}
		e.name = user
	}
	key := e.name
	if e.inverted {
		key = "~" + key
	}
	if prev, ok := merged[key]; ok {
		if prev.inverted != e.inverted {
			return e.loc.wrap(svn.NewError(svn.ErrAssertionFail, "Conflicting alias inversion"))
		}
		e.bits |= prev.bits
	}
	merged[key] = e
	return nil
}

// Ported from subversion/libsvn_repos/authz_parse.c (1.15.0): expand_acl_callback, array_insert_ace
func (p *parser) expandACL(c *parsedACL) error {
	if len(c.pending) == 0 {
		return nil
	}
	// Reuse p.merged only for typical-sized ACLs so a single large early ACL
	// never leaves p.merged oversized for subsequent small ACLs.
	var merged map[string]pendingACE
	if len(c.pending) <= maxReusableMergedACEs {
		if p.merged == nil {
			p.merged = make(map[string]pendingACE, len(c.pending))
		} else {
			clear(p.merged)
		}
		merged = p.merged
	} else {
		merged = make(map[string]pendingACE, len(c.pending))
	}
	for _, e := range c.pending {
		if err := p.mergeAlias(merged, e); err != nil {
			return err
		}
	}
	var keyStack [stackACEKeySlots]string
	keys := keyStack[:0]
	if len(merged) > len(keyStack) {
		keys = make([]string, 0, len(merged))
	}
	for key := range merged {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	c.entries = make([]ace, 0, len(keys))
	for _, key := range keys {
		e := merged[key]
		if strings.HasPrefix(e.name, "@") {
			g := p.groups[e.name]
			if g == nil {
				return e.loc.wrap(invalid("Access entry refers to undefined group '%s'", e.name))
			}
			if len(g.members) == 0 {
				continue
			}
			e.members = g.members
		}
		c.entries = append(c.entries, e.ace)
	}
	return nil
}
