package wc

import (
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/svn/skel"
)

// Field order in libsvn_wc/old-and-busted.c:read_entry. XML uses the same
// names, but omits trailing defaults individually rather than by record.
var entryFields = strings.Fields("name kind revision url repos schedule text-time checksum committed-date committed-rev last-author has-props has-prop-mods cachable-props present-props prop-reject-file conflict-old conflict-new conflict-wrk copied copyfrom-url copyfrom-rev deleted absent incomplete uuid lock-token lock-owner lock-comment lock-creation-date changelist keep-local working-size depth tree-conflict-data file-external")

type oldEntry map[string]string

func readEntries(dir string) (map[string]oldEntry, error) {
	format, err := entriesFormat(dir)
	if err != nil {
		return nil, err
	}
	if format != 4 && (format < 8 || format > 10) {
		return nil, formatError(dir, format)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".svn", "entries"))
	if err != nil {
		return nil, err
	}
	var entries []oldEntry
	if format == 4 {
		var doc struct {
			Entries []struct {
				Attrs []xml.Attr `xml:",any,attr"`
			} `xml:"entry"`
		}
		if err := xml.Unmarshal(data, &doc); err != nil {
			return nil, err
		}
		for _, item := range doc.Entries {
			e := oldEntry{}
			for _, a := range item.Attrs {
				e[a.Name.Local] = a.Value
			}
			entries = append(entries, e)
		}
	} else {
		_, body, _ := strings.Cut(string(data), "\n")
		for body != "" {
			record, rest, ok := strings.Cut(body, "\f\n")
			if !ok {
				return nil, svn.ErrWCCorrupt
			}
			body = rest
			e := oldEntry{}
			for i, value := range strings.Split(strings.TrimSuffix(record, "\n"), "\n") {
				if i >= len(entryFields) {
					break
				}
				if strings.Contains(value, "\\") {
					var decoded strings.Builder
					for value != "" {
						head, tail, found := strings.Cut(value, "\\")
						decoded.WriteString(head)
						if !found {
							break
						}
						if len(tail) < 3 || tail[0] != 'x' {
							return nil, svn.ErrWCCorrupt
						}
						n, err := strconv.ParseUint(tail[1:3], 16, 8)
						if err != nil {
							return nil, err
						}
						decoded.WriteByte(byte(n))
						value = tail[3:]
					}
					value = decoded.String()
				}
				e[entryFields[i]] = value
			}
			entries = append(entries, e)
		}
	}
	result := make(map[string]oldEntry)
	for _, e := range entries {
		name := e["name"]
		if name != "" && !entryName(name) || result[name] != nil || e["kind"] != "file" && e["kind"] != "dir" {
			return nil, svn.ErrWCCorrupt
		}
		for _, k := range []string{"prop-reject-file", "conflict-old", "conflict-new", "conflict-wrk"} {
			if e[k] != "" && !entryName(e[k]) {
				return nil, svn.ErrWCCorrupt
			}
		}
		for _, k := range []string{"revision", "committed-rev", "copyfrom-rev"} {
			if e[k] != "" {
				if _, err := strconv.ParseUint(e[k], 10, 63); err != nil {
					return nil, svn.ErrWCCorrupt
				}
			}
		}
		result[name] = e
	}
	if result[""]["kind"] != "dir" || result[""]["url"] == "" || result[""]["revision"] == "" {
		return nil, svn.ErrWCCorrupt
	}
	return result, nil
}

func entryName(name string) bool {
	return validCopyName(name) && !strings.EqualFold(name, "_svn")
}

// Read a length-delimited svn_hash_write2 stream, including binary values.
func oldHash(data []byte) (svn.Props, []byte, error) {
	p := svn.Props{}
	for len(data) > 0 {
		if rest, ok := bytes.CutPrefix(data, []byte("END\n")); ok {
			return p, rest, nil
		}
		var key string
		for _, tag := range []string{"K ", "V "} {
			header, rest, ok := bytes.Cut(data, []byte("\n"))
			if !ok || !bytes.HasPrefix(header, []byte(tag)) {
				return nil, nil, svn.ErrWCCorrupt
			}
			n, err := strconv.Atoi(string(header[2:]))
			if err != nil || n < 0 || n >= len(rest) || rest[n] != '\n' {
				return nil, nil, svn.ErrWCCorrupt
			}
			if tag == "K " {
				key = string(rest[:n])
			} else {
				p[key] = rest[:n]
			}
			data = rest[n+1:]
		}
	}
	if len(p) > 0 {
		return nil, nil, svn.ErrWCCorrupt
	}
	return p, nil, nil
}

func oldProps(admin *os.Root, name string) (svn.Props, error) {
	data, err := admin.ReadFile(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p, rest, err := oldHash(data)
	if len(rest) > 0 {
		return nil, svn.ErrWCCorrupt
	}
	return p, err
}

type entriesUpgrade struct {
	db      *Database
	root    string
	dirs    []string
	skipped []string
	removed []string
}

func upgradeEntries(ctx context.Context, root string, format int, cb *ra.Callbacks, notify func(string, bool)) error {
	if parent, err := readEntries(filepath.Dir(root)); err == nil && parent[filepath.Base(root)] != nil {
		return svn.NewError(svn.ErrWCInvalidOpOnCwd, fmt.Sprintf("Can't upgrade '%s' as it is not a working copy root", root))
	}
	entries, err := readEntries(root)
	if err != nil {
		return err
	}
	self := entries[""]
	repos, uuid := self["repos"], self["uuid"]
	if repos == "" || uuid == "" {
		session, _, err := ra.Open(ctx, svnpath.URICanonicalize(self["url"]), cb)
		if err != nil {
			return err
		}
		defer session.Close()
		repos, err = session.RepositoryRoot(ctx)
		if err != nil {
			return err
		}
		if uuid == "" {
			uuid, err = session.UUID(ctx)
			if err != nil {
				return err
			}
		}
	}
	repos = svnpath.URICanonicalize(repos)
	rel, ok := svnpath.URISkipAncestor(repos, self["url"])
	if !ok {
		return svn.ErrWCCorrupt
	}
	stage, err := os.MkdirTemp(root, ".svn-upgrade-")
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(stage)
		}
	}()
	db, err := Create(ctx, stage, CreateOptions{RepositoryRoot: repos, RepositoryUUID: uuid, RepositoryPath: rel, Revision: 0, Format: format})
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	if _, err := db.sql.ExecContext(ctx, "DELETE FROM NODES"); err != nil {
		return err
	}
	u := entriesUpgrade{db: db, root: root}
	if err := u.directory(ctx, "", entries, oldLocation{}); err != nil {
		return err
	}
	if err := db.RefreshExternals(ctx, stage); err != nil {
		return err
	}
	if _, err := db.sql.ExecContext(ctx, markFileExternals+"; ANALYZE"); err != nil {
		return err
	}
	if err := db.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Publish only a complete WC. Preserve the original admin areas and roll
	// back renames on failure; never remove a stage holding original metadata.
	admin := filepath.Join(stage, ".svn")
	backup := filepath.Join(stage, "legacy")
	if err := os.Mkdir(backup, 0o700); err != nil {
		return err
	}
	cleanup = false
	var moves [][2]string
	rollback := func(err error) error {
		for i := len(moves) - 1; i >= 0; i-- {
			err = errors.Join(err, os.Rename(moves[i][1], moves[i][0]))
		}
		return err
	}
	for _, dir := range u.dirs {
		src, dst := filepath.Join(dir, ".svn"), filepath.Join(backup, strings.TrimPrefix(dir, root), ".svn")
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return rollback(err)
		}
		if err := os.Rename(src, dst); err != nil {
			return rollback(err)
		}
		moves = append(moves, [2]string{src, dst})
	}
	if err := os.Rename(admin, filepath.Join(root, ".svn")); err != nil {
		return rollback(err)
	}
	cleanup = true
	for i := len(u.removed) - 1; i >= 0; i-- {
		_ = removeDirectory(u.removed[i], false)
	}
	if notify != nil {
		for _, dir := range u.dirs {
			notify(dir, false)
		}
		for _, dir := range u.skipped {
			notify(dir, true)
		}
	}
	return nil
}

type oldLocation struct {
	origin         string
	depth, deleted int
	revision       string
}

func (u *entriesUpgrade) directory(ctx context.Context, rel string, entries map[string]oldEntry, parent oldLocation) error {
	dir := filepath.Join(u.root, filepath.FromSlash(rel))
	adminPath := filepath.Join(dir, ".svn")
	st, err := os.Lstat(adminPath)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return svn.ErrWCCorrupt
	}
	admin, err := os.OpenRoot(adminPath)
	if err != nil {
		return err
	}
	defer admin.Close()
	if _, err := admin.Lstat("log"); err == nil {
		return svn.NewError(svn.ErrWCUnsupportedFormat, "Cannot upgrade with existing logs; run a cleanup operation on this working copy using a client version which is compatible with this working copy's format (such as the version you are upgrading from), then retry the upgrade with the current version")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	u.dirs = append(u.dirs, dir)
	self := entries[""]
	if rel != "" && self["schedule"] == "delete" && self["keep-local"] == "" {
		u.removed = append(u.removed, dir)
	}
	loc, err := u.node(ctx, admin, rel, self, parent, false)
	if err != nil {
		return err
	}
	var names []string
	for name := range entries {
		if name != "" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		e := entries[name]
		child := svnpath.RelpathJoin(rel, name)
		if e["revision"] == "" {
			e["revision"] = self["revision"]
		}
		if e["url"] == "" {
			e["url"] = svnpath.URIJoin(self["url"], name)
		}
		missing := false
		if e["kind"] == "dir" && e["depth"] != "exclude" && e["absent"] == "" && (e["deleted"] == "" || e["schedule"] == "add") {
			p := filepath.Join(dir, name)
			st, err := os.Lstat(p)
			if err == nil && st.IsDir() {
				sub, err := readEntries(p)
				if err == nil {
					for _, k := range []string{"deleted", "schedule", "copyfrom-url", "copyfrom-rev", "url", "revision"} {
						if sub[""][k] == "" {
							sub[""][k] = e[k]
						}
					}
					if err := u.directory(ctx, child, sub, loc); err != nil {
						return err
					}
					continue
				}
				if !errors.Is(err, os.ErrNotExist) {
					return err
				}
			} else if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			missing = true
			u.skipped = append(u.skipped, p)
		}
		if _, err := u.node(ctx, admin, child, e, loc, missing); err != nil {
			return err
		}
	}
	if raw := self["tree-conflict-data"]; raw != "" {
		trees, err := skel.Parse([]byte(raw))
		if err != nil {
			return err
		}
		for _, tree := range trees.Children {
			if len(tree.Children) != 8 || !entryName(string(tree.Children[1].Atom)) {
				return svn.ErrWCCorrupt
			}
			child := svnpath.RelpathJoin(rel, string(tree.Children[1].Atom))
			data, err := tree.MarshalBinary()
			if err != nil {
				return err
			}
			conflict, err := oldConflict("", "", "", "", data)
			if err != nil {
				return err
			}
			if _, err := u.db.sql.ExecContext(ctx, `INSERT INTO ACTUAL_NODE(wc_id,local_relpath,parent_relpath,conflict_data) VALUES(?,?,?,?) ON CONFLICT(wc_id,local_relpath) DO UPDATE SET conflict_data=excluded.conflict_data`, u.db.wcID, child, rel, conflict); err != nil {
				return err
			}
		}
	}
	data, err := admin.ReadFile("all-wcprops")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for name := ""; len(data) > 0; {
		p, rest, err := oldHash(data)
		if err != nil {
			return err
		}
		if _, err := u.db.sql.ExecContext(ctx, "UPDATE NODES SET dav_cache=? WHERE wc_id=? AND local_relpath=? AND op_depth=0", propertyBytes(p), u.db.wcID, svnpath.RelpathJoin(rel, name)); err != nil {
			return err
		}
		if len(rest) == 0 {
			break
		}
		line, rest, ok := bytes.Cut(rest, []byte("\n"))
		if !ok || !entryName(string(line)) {
			return svn.ErrWCCorrupt
		}
		name, data = string(line), rest
	}
	return nil
}

// An entry's layers share paths and metadata but can have different origins.
type entryNode struct {
	upgrade              *entriesUpgrade
	admin                *os.Root
	entry                oldEntry
	rel, dir, base, path string
	parent               oldLocation
	changed              any
}

func (u *entriesUpgrade) node(ctx context.Context, admin *os.Root, rel string, e oldEntry, parent oldLocation, missing bool) (oldLocation, error) {
	path, ok := svnpath.URISkipAncestor(u.db.repository.Root, e["url"])
	if !ok {
		return parent, svn.NewError(svn.ErrWCCorrupt, e["url"])
	}
	if e["file-external"] != "" {
		parts := strings.SplitN(e["file-external"], ":", 3)
		if len(parts) != 3 {
			return parent, svn.ErrWCCorrupt
		}
		path = strings.TrimPrefix(parts[2], "/")
	}
	dir, base := svnpath.RelpathSplit(rel)
	n := entryNode{upgrade: u, admin: admin, entry: e, rel: rel, dir: dir, base: base, path: path, parent: parent}
	loc, lower, err := n.locations()
	if err != nil {
		return loc, err
	}
	props, work, revert, err := e.properties(admin)
	if err != nil {
		return loc, err
	}
	if err := n.datesAndLock(ctx); err != nil {
		return loc, err
	}
	if err := n.insertLayers(ctx, loc, lower, missing, props, revert); err != nil {
		return loc, err
	}
	return loc, n.actual(ctx, work, props)
}

func (n *entryNode) locations() (oldLocation, oldLocation, error) {
	e, parent := n.entry, n.parent
	loc := parent
	loc.origin = n.path
	loc.revision = e["revision"]
	if parent.depth > 0 {
		loc.origin = svnpath.RelpathJoin(parent.origin, n.base)
		loc.revision = parent.revision
	}
	lower := loc
	depth := relpathDepth(n.rel)
	switch e["schedule"] {
	case "delete":
		if parent.depth > 0 && parent.deleted == 0 && e["copied"] != "" {
			loc = oldLocation{origin: n.path, revision: e["revision"], deleted: parent.depth}
		}
		if loc.deleted == 0 {
			loc.deleted = depth
		}
	case "add", "replace":
		loc.depth = depth
		loc.revision = e["copyfrom-rev"]
		if e["copyfrom-url"] == "" {
			loc.origin = ""
			break
		}
		var ok bool
		loc.origin, ok = svnpath.URISkipAncestor(n.upgrade.db.repository.Root, e["copyfrom-url"])
		if !ok {
			return loc, lower, svn.ErrWCCorrupt
		}
		if parent.depth > 0 && loc.origin == lower.origin && loc.revision == lower.revision {
			loc.depth = parent.depth
		}
	case "", "normal":
	default:
		return loc, lower, svn.ErrWCCorrupt
	}
	return loc, lower, nil
}

func (e oldEntry) presence(missing bool) string {
	switch {
	case e["depth"] == "exclude":
		return "excluded"
	case e["absent"] != "":
		return "server-excluded"
	case e["deleted"] != "" && e["schedule"] != "add":
		return "not-present"
	case missing || e["incomplete"] != "":
		return "incomplete"
	}
	return "normal"
}

func (e oldEntry) properties(admin *os.Root) (svn.Props, svn.Props, svn.Props, error) {
	name := e["name"]
	if e["kind"] != "file" && name != "" {
		return nil, nil, nil, nil
	}
	base, work, revert := "dir-prop-base", "dir-props", "dir-prop-revert"
	if e["kind"] == "file" {
		base = "prop-base/" + name + ".svn-base"
		work = "props/" + name + ".svn-work"
		revert = "prop-base/" + name + ".svn-revert"
	}
	props, err := oldProps(admin, base)
	if err != nil {
		return nil, nil, nil, err
	}
	working, err := oldProps(admin, work)
	if err != nil {
		return nil, nil, nil, err
	}
	reverted, err := oldProps(admin, revert)
	return props, working, reverted, err
}

func (n *entryNode) datesAndLock(ctx context.Context) error {
	e, db := n.entry, n.upgrade.db
	var locked any
	for k, dst := range map[string]*any{"committed-date": &n.changed, "lock-creation-date": &locked} {
		if v := e[k]; v != "" {
			t, err := svn.ParseDate(v)
			if err != nil {
				return err
			}
			*dst = t.UnixMicro()
		}
	}
	if e["lock-token"] != "" {
		if _, err := db.sql.ExecContext(ctx, "INSERT INTO LOCK VALUES(?,?,?,?,?,?)", db.repository.ID, n.path, e["lock-token"], e["lock-owner"], e["lock-comment"], locked); err != nil {
			return sqlError("store migrated lock", err)
		}
	}
	return nil
}

func (n *entryNode) insert(ctx context.Context, layer oldLocation, state string, p svn.Props, suffix string) error {
	db, e, rel := n.upgrade.db, n.entry, n.rel
	kind, parentRel := e["kind"], nullableParent(rel, n.dir)
	depthWord := cmp.Or(e["depth"], "infinity")
	if kind == "file" {
		depthWord = ""
	}
	var sum, repoID, repoPath, revision, properties, external, iprops any
	if layer.revision != "" && state != "base-deleted" {
		repoID, repoPath, revision = db.repository.ID, layer.origin, layer.revision
		if layer.depth == 0 && layer.origin != "" && (rel == "" || layer.origin != svnpath.RelpathJoin(n.parent.origin, n.base)) {
			iprops = []byte("()")
		}
	}
	if layer.revision != "" && kind == "file" && state == "normal" {
		checksum, err := n.pristine(ctx, suffix)
		if err != nil {
			return err
		}
		sum = checksum
	}
	if e["file-external"] != "" {
		external = 1
	}
	if state == "normal" || state == "incomplete" {
		properties = propertyBytes(p)
	}
	_, err := db.sql.ExecContext(ctx, `INSERT INTO NODES(wc_id,local_relpath,parent_relpath,op_depth,repos_id,repos_path,revision,presence,kind,properties,depth,checksum,changed_revision,changed_date,changed_author,file_external,inherited_props)
 VALUES(?,?,?,?,?,?,?,?,?,?,NULLIF(?,''),?,NULLIF(?,''),?,NULLIF(?,''),?,?)`, db.wcID, rel, parentRel, layer.depth, repoID, repoPath, revision, state, kind, properties, depthWord, sum, e["committed-rev"], n.changed, e["last-author"], external, iprops)
	return sqlError("insert migrated node layer", err)
}

func (n *entryNode) pristine(ctx context.Context, suffix string) (string, error) {
	e := n.entry
	data, err := n.admin.ReadFile("text-base/" + e["name"] + ".svn-" + suffix)
	if err != nil {
		return "", fmt.Errorf("read legacy pristine text: %w", err)
	}
	if suffix == "base" && e["checksum"] != "" && !strings.EqualFold(e["checksum"], svn.Sum(svn.ChecksumMD5, data).Hex()) {
		return "", svn.NewError(svn.ErrChecksumMismatch, n.rel)
	}
	hash, err := n.upgrade.db.installPristineBytes(ctx, data)
	if err != nil {
		return "", err
	}
	return hash.Serialize(), nil
}

func (n *entryNode) replacedPresence(missing bool, revert svn.Props) (string, error) {
	e := n.entry
	switch {
	case e["deleted"] != "":
		return "not-present", nil
	case missing:
		return "incomplete", nil
	case revert == nil && e["copyfrom-url"] != "":
		format, err := entriesFormat(filepath.Dir(n.admin.Name()))
		if err != nil {
			return "", err
		}
		if format > 4 {
			return "", svn.NewError(svn.ErrWCCorrupt, fmt.Sprintf("The properties of '%s' are in an indeterminate state and cannot be upgraded. See issue #2530.", filepath.Join(n.upgrade.root, n.rel)))
		}
	}
	return "normal", nil
}

func (n *entryNode) insertLayers(ctx context.Context, loc, lower oldLocation, missing bool, props, revert svn.Props) error {
	e := n.entry
	schedule := e["schedule"]
	if schedule == "replace" || e["deleted"] != "" && schedule == "add" {
		state, err := n.replacedPresence(missing, revert)
		if err != nil {
			return err
		}
		if lower.depth == loc.depth {
			lower.depth = 0
			lower.origin = n.path
			lower.revision = e["revision"]
		}
		if err := n.insert(ctx, lower, state, revert, "revert"); err != nil {
			return err
		}
	}
	if loc.revision == "" {
		e["committed-rev"] = ""
		e["last-author"] = ""
		n.changed = nil
	}
	presence := e.presence(missing)
	if err := n.insert(ctx, loc, presence, props, "base"); err != nil {
		return err
	}
	if loc.deleted != 0 && presence != "excluded" {
		return n.insert(ctx, oldLocation{depth: loc.deleted}, "base-deleted", nil, "")
	}
	return nil
}

func (n *entryNode) actual(ctx context.Context, work, props svn.Props) error {
	e, db := n.entry, n.upgrade.db
	var err error
	var actual, conflict []byte
	if work != nil && !propsEqual(work, props) {
		actual = propertyBytes(work)
	}
	marker := func(k string) string {
		if e[k] == "" {
			return ""
		}
		return svnpath.RelpathJoin(n.dir, e[k])
	}
	if e["conflict-old"] != "" || e["prop-reject-file"] != "" || e["conflict-wrk"] != "" || e["conflict-new"] != "" {
		conflict, err = oldConflict(marker("conflict-old"), marker("conflict-wrk"), marker("conflict-new"), marker("prop-reject-file"), nil)
		if err != nil {
			return err
		}
	}
	if actual != nil || conflict != nil || e["changelist"] != "" {
		_, err = db.sql.ExecContext(ctx, `INSERT INTO ACTUAL_NODE(wc_id,local_relpath,parent_relpath,properties,changelist,conflict_data) VALUES(?,?,?,?,NULLIF(?,''),?)`, db.wcID, n.rel, nullableParent(n.rel, n.dir), actual, e["changelist"], conflict)
	}
	return sqlError("store migrated working node", err)
}
