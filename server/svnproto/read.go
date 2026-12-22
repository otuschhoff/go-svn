package svnproto

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// serve.c: get_dated_rev, rev_proplist, rev_prop.
func (c *connection) dated(ctx context.Context, params []rasvn.Item) error {
	var raw string
	if err := rasvn.ParseTuple(params, "c", &raw); err != nil {
		return errctx.Wrap("parse get-dated-rev", err)
	}
	if err := c.trivialAuthRequest(); err != nil {
		return err
	}
	date, err := svn.ParseDate(raw)
	if err != nil {
		return c.failure(err)
	}
	rev, err := c.session.DatedRevision(ctx, date)
	if err != nil {
		return c.failure(err)
	}
	return c.reply("w(r)", "success", rev)
}

func (c *connection) revProplist(ctx context.Context, params []rasvn.Item) error {
	var rev svn.Revnum
	if err := rasvn.ParseTuple(params, "r", &rev); err != nil {
		return errctx.Wrap("parse rev-proplist", err)
	}
	if err := c.trivialAuthRequest(); err != nil {
		return err
	}
	props, err := c.session.RevProps(ctx, rev)
	if err != nil {
		return c.readFailure(err, rev, "")
	}
	return c.reply("w(l)", "success", propItems(props))
}

func (c *connection) revProp(ctx context.Context, params []rasvn.Item) error {
	var rev svn.Revnum
	var name string
	if err := rasvn.ParseTuple(params, "rc", &rev, &name); err != nil {
		return errctx.Wrap("parse rev-prop", err)
	}
	if err := c.trivialAuthRequest(); err != nil {
		return err
	}
	value, ok, err := c.session.RevProp(ctx, rev, name)
	if err != nil {
		return c.readFailure(err, rev, "")
	}
	if !ok {
		return c.reply("w(())", "success")
	}
	return c.reply("w((s))", "success", value)
}

func str(value string) rasvn.Item { return rasvn.String([]byte(value)) }

func propItems(props svn.Props) []rasvn.Item {
	items := make([]rasvn.Item, 0, len(props))
	for name, value := range props {
		items = append(items, rasvn.List(str(name), rasvn.String(value)))
	}
	return items
}

func (c *connection) readFailure(err error, rev svn.Revnum, full string) error {
	return c.failure(readError(err, rev, full))
}

func readError(err error, rev svn.Revnum, full string) error {
	switch {
	case errors.Is(err, svn.ErrFSNoSuchRevision):
		return &svn.Error{Code: svn.ErrFSNoSuchRevision, Message: fmt.Sprintf("No such revision %d", rev)}
	case errors.Is(err, svn.ErrFSNotFound):
		return &svn.Error{Code: svn.ErrFSNotFound, Message: fmt.Sprintf("File not found: revision %d, path '%s'", rev, full)}
	case errors.Is(err, svn.ErrFSNotFile):
		return &svn.Error{Code: svn.ErrFSNotFile, Message: "Attempted to get checksum of a *non*-file node"}
	}
	return err
}

type readRequest struct {
	name, full              string
	rev                     svn.Revnum
	props, contents, iprops bool
	fields                  svn.DirentFields
}

// An omitted fields list requests all fields, an empty list none.
// Committed revision/date/author are fetched as a group.
func parseRead(params []rasvn.Item, kind svn.NodeKind) (readRequest, error) {
	var r readRequest
	var fields []rasvn.Item
	var err error
	switch kind {
	case svn.NodeFile:
		err = rasvn.ParseTuple(params, "c(?r)bb?b", &r.name, &r.rev, &r.props, &r.contents, &r.iprops)
	case svn.NodeDir:
		err = rasvn.ParseTuple(params, "c(?r)bb?lb", &r.name, &r.rev, &r.props, &r.contents, &fields, &r.iprops)
		if len(params) < 5 {
			r.fields = svn.DirentAll
		}
	case svn.NodeNone, svn.NodeUnknown, svn.NodeSymlink:
		err = rasvn.ParseTuple(params, "c(?r)", &r.name, &r.rev)
	}
	if err != nil {
		return r, errctx.Wrap("parse node read", err)
	}
	if r.fields == 0 {
		r.fields, err = parseFields(fields)
		if err != nil {
			return r, err
		}
	}
	const committed = svn.DirentCreatedRev | svn.DirentTime | svn.DirentLastAuthor
	if r.fields&committed != 0 {
		r.fields |= committed
	}
	r.name, err = readName(r.name)
	return r, err
}

// serve.c: parse_dirent_fields. Ignore field names from newer clients.
func parseFields(fields []rasvn.Item) (svn.DirentFields, error) {
	var result svn.DirentFields
	for _, field := range fields {
		if field.Kind != rasvn.WordKind {
			return 0, svn.ErrRASvnMalformedData
		}
		switch field.Word {
		case "kind":
			result |= svn.DirentKind
		case "size":
			result |= svn.DirentSize
		case "has-props":
			result |= svn.DirentHasProps
		case "created-rev":
			result |= svn.DirentCreatedRev
		case "time":
			result |= svn.DirentTime
		case "last-author":
			result |= svn.DirentLastAuthor
		}
	}
	return result, nil
}

func readName(name string) (string, error) {
	name = svnpath.RelpathCanonicalize(name)
	if strings.ContainsRune(name, 0) || strings.Contains("/"+name+"/", "/../") {
		return "", svn.ErrRASvnMalformedData
	}
	return name, nil
}

func (c *connection) readPath(ctx context.Context, params []rasvn.Item, kind svn.NodeKind) (readRequest, error) {
	r, err := parseRead(params, kind)
	if err != nil {
		return r, err
	}
	r.full, err = c.fullPath(r.name)
	if err != nil {
		return r, err
	}
	return r, c.mustHaveAccess(ctx, r.full, false, false)
}

func (c *connection) fullPath(name string) (string, error) {
	base, ok := svnpath.URISkipAncestor(c.root, c.session.URL())
	if !ok {
		return "", svn.ErrRAIllegalURL
	}
	return path.Join("/", base, name), nil
}

// serve.c: check_path, stat_cmd.
func (c *connection) checkPath(ctx context.Context, params []rasvn.Item) error {
	r, err := c.readPath(ctx, params, svn.NodeNone)
	if err != nil {
		return err
	}
	kind, err := c.session.CheckPath(ctx, r.name, r.rev)
	if errors.Is(err, svn.ErrFSNotDirectory) {
		kind, err = svn.NodeNone, nil
	}
	if err != nil {
		return c.readFailure(err, r.rev, r.full)
	}
	return c.reply("w(w)", "success", kind.String())
}

func (c *connection) stat(ctx context.Context, params []rasvn.Item) error {
	r, err := c.readPath(ctx, params, svn.NodeNone)
	if err != nil {
		return err
	}
	entry, err := c.session.Stat(ctx, r.name, r.rev)
	if errors.Is(err, svn.ErrFSNotDirectory) {
		entry, err = nil, nil
	}
	if err != nil {
		return c.readFailure(err, r.rev, r.full)
	}
	if entry == nil {
		return c.reply("w(())", "success")
	}
	return c.reply("w((l))", "success", direntItems(*entry, false))
}

func direntItems(entry svn.Dirent, named bool) []rasvn.Item {
	var items, date, author []rasvn.Item
	if named {
		items = append(items, str(entry.Path))
		if entry.Kind == svn.NodeUnknown {
			entry.Kind = svn.NodeNone
		}
		if !entry.CreatedRev.IsValid() {
			entry.CreatedRev = 0
		}
		if entry.Time.IsZero() {
			entry.Time = time.Unix(0, 0)
		}
	}
	if !entry.Time.IsZero() {
		date = append(date, str(svn.FormatDate(entry.Time)))
	}
	if entry.LastAuthor != "" {
		author = append(author, str(entry.LastAuthor))
	}
	return append(items, rasvn.Word(entry.Kind.String()), wireNumber(entry.Size),
		rasvn.Word(strconv.FormatBool(entry.HasProps)), wireNumber(int64(entry.CreatedRev)), rasvn.List(date...), rasvn.List(author...))
}

// serve.c: get_file, get_dir.
func (c *connection) get(ctx context.Context, params []rasvn.Item, kind svn.NodeKind) error {
	r, err := c.readPath(ctx, params, kind)
	if err != nil {
		return err
	}
	if !r.rev.IsValid() || (kind == svn.NodeDir && !r.props && !r.contents && !r.iprops) {
		// Even when no node data is requested, the revision must exist.
		youngest, latestRevisionErr := c.session.LatestRevision(ctx)
		if latestRevisionErr != nil {
			return c.failure(latestRevisionErr)
		}
		if !r.rev.IsValid() {
			r.rev = youngest
		} else if r.rev > youngest {
			return c.readFailure(svn.ErrFSNoSuchRevision, r.rev, r.full)
		}
	}
	rev := r.rev
	file := kind == svn.NodeFile
	var reply []rasvn.Item
	if file {
		sum, fileChecksumErr := c.session.FileChecksum(ctx, r.name, rev, svn.ChecksumMD5)
		if fileChecksumErr != nil {
			return c.readFailure(fileChecksumErr, rev, r.full)
		}
		reply = append(reply, rasvn.List(str(sum.Hex())))
	}
	data, err := c.getMetadata(ctx, r, file)
	if err != nil {
		return c.failure(err)
	}
	return c.sendNode(ctx, r, file, reply, data)
}

type nodeMetadata struct {
	props   svn.Props
	entries []svn.Dirent
	parents []ra.InheritedProps
}

// Fetch directory entries with properties when possible. Otherwise read
// inherited properties first, preserving svnserve's error precedence.
func (c *connection) getMetadata(ctx context.Context, r readRequest, file bool) (nodeMetadata, error) {
	var data nodeMetadata
	var err error
	rev := r.rev
	switch {
	case r.props && file:
		_, data.props, err = c.session.GetFile(ctx, r.name, rev, nil, true)
	case r.props && r.contents:
		data.entries, _, data.props, err = c.session.GetDir(ctx, r.name, rev, r.fields)
	case r.props:
		data.props, err = nodeProps(ctx, c.session, r.name, rev)
	}
	if err != nil {
		return data, readError(err, rev, r.full)
	}
	if r.iprops {
		failedPath := r.full
		data.parents, err = c.session.GetInheritedProps(ctx, r.name, rev)
		if !file && !r.props && (errors.Is(err, svn.ErrFSNotFound) || errors.Is(err, svn.ErrFSNotDirectory)) {
			data.parents, failedPath, err = c.missingInherited(ctx, r.full, rev)
		}
		if err != nil {
			return data, readError(err, rev, failedPath)
		}
	}
	if !file && r.contents && !r.props {
		data.entries, _, _, err = c.session.GetDir(ctx, r.name, rev, r.fields)
		if err != nil {
			return data, readError(err, rev, r.full)
		}
	}
	return data, nil
}

func (c *connection) sendNode(ctx context.Context, r readRequest, file bool, reply []rasvn.Item, data nodeMetadata) error {
	reply = append(reply, wireNumber(int64(r.rev)), rasvn.List(propItems(data.props)...))
	if !file {
		var children []rasvn.Item
		for _, entry := range data.entries {
			children = append(children, rasvn.List(direntItems(entry, true)...))
		}
		reply = append(reply, rasvn.List(children...))
	}
	if r.iprops {
		reply = append(reply, rasvn.List(inheritedItems(data.parents)...))
	}
	if err := c.reply("wl", "success", reply); err != nil || !file || !r.contents {
		return err
	}
	return c.sendContents(ctx, r)
}

func (c *connection) sendContents(ctx context.Context, r readRequest) error {
	chunks := fileChunks{writer: c.writer}
	_, _, err := c.session.GetFile(ctx, r.name, r.rev, &chunks, false)
	if chunks.err != nil {
		return chunks.err
	}
	if err == nil && chunks.used > 0 {
		if e := c.writer.Encode(rasvn.String(chunks.buf[:chunks.used])); e != nil {
			return errctx.Wrap("write final file chunk", e)
		}
	}
	if e := c.writer.Encode(rasvn.String(nil)); e != nil {
		return errctx.Wrap("end file contents", e)
	}
	if err != nil {
		return c.readFailure(err, r.rev, r.full)
	}
	return c.reply("w()", "success")
}

// serve.c:get_props accepts files even for a get-dir without entries.
func nodeProps(ctx context.Context, session ra.Session, name string, rev svn.Revnum) (svn.Props, error) {
	kind, err := session.CheckPath(ctx, name, rev)
	if err == nil && kind == svn.NodeFile {
		_, props, fileErr := session.GetFile(ctx, name, rev, nil, true)
		return props, errctx.Wrap("read file properties", fileErr)
	}
	if err != nil && !errors.Is(err, svn.ErrFSNotDirectory) {
		return nil, errctx.Wrap("check property target", err)
	}
	_, _, props, err := session.GetDir(ctx, name, rev, 0)
	return props, errctx.Wrap("read directory properties", err)
}

// libsvn_repos/fs-wrap.c: svn_repos_fs_get_inherited_props starts at the
// parent even when the target doesn't exist. Keep the connection URL intact.
func (c *connection) missingInherited(ctx context.Context, full string, rev svn.Revnum) ([]ra.InheritedProps, string, error) {
	session := *c.session
	if err := session.Reparent(ctx, c.root); err != nil {
		return nil, full, errctx.Wrap("select root for inherited properties", err)
	}
	for full != "/" {
		full = path.Dir(full)
		name := full[1:]
		parents, err := session.GetInheritedProps(ctx, name, rev)
		if errors.Is(err, svn.ErrRANotAuthorized) {
			continue
		}
		if err != nil {
			return nil, full, errctx.Wrap("read inherited properties of ancestor", err)
		}
		props, err := nodeProps(ctx, &session, name, rev)
		if err != nil {
			return nil, full, err
		}
		for key := range props {
			if !svn.IsRegularProp(key) {
				delete(props, key)
			}
		}
		if len(props) > 0 {
			parents = append(parents, ra.InheritedProps{Path: name, Props: props})
		}
		return parents, full, nil
	}
	return nil, full, nil
}

// svn_stream_read_full emits 4096-byte strings regardless of FS write sizes.
type fileChunks struct {
	writer *rasvn.Writer
	buf    [4096]byte
	used   int
	err    error
}

func (w *fileChunks) Write(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		copied := copy(w.buf[w.used:], p[n:])
		n += copied
		w.used += copied
		if w.used == len(w.buf) {
			w.err = w.writer.Encode(rasvn.String(w.buf[:]))
			if w.err != nil {
				return n, w.err
			}
			w.used = 0
		}
	}
	return n, nil
}
