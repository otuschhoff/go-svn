package svnproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

const (
	fileChunkSize        = 4096
	minGetDirFieldsParam = 5
	direntBaseItems      = 6
	direntNamedItems     = 7
	maxDateCacheHint     = 8
	epochDateString      = "1970-01-01T00:00:00.000000Z"
	committedDirentMask  = svn.DirentCreatedRev | svn.DirentTime | svn.DirentLastAuthor
)

//nolint:gochecknoglobals // process-wide sync.Pool for 4 KiB get-file streaming buffers (no pointers retained)
var fileChunkPool = sync.Pool{
	New: func() any {
		return new([fileChunkSize]byte)
	},
}

func acquireFileChunk() *[fileChunkSize]byte {
	if buf, ok := fileChunkPool.Get().(*[fileChunkSize]byte); ok && buf != nil {
		return buf
	}
	return new([fileChunkSize]byte)
}

func releaseFileChunk(buf *[fileChunkSize]byte) {
	if buf != nil {
		fileChunkPool.Put(buf)
	}
}

// serve.c: get_dated_rev, rev_proplist, rev_prop.
func (c *connection) dated(ctx context.Context, params []rasvn.Item) error {
	var raw string
	if err := rasvn.ParseTuple(params, "c", &raw); err != nil {
		return err
	}
	if err := c.trivialAuthRequest(); err != nil {
		return err
	}
	date, err := svn.ParseDate(raw)
	if err != nil {
		return c.failure(svn.ErrBadDate)
	}
	rev, err := c.session.DatedRevision(ctx, date)
	if err != nil {
		return c.failure(err)
	}
	return c.reply("w(r)", wireSuccess, rev)
}

func (c *connection) revProplist(ctx context.Context, params []rasvn.Item) error {
	var rev svn.Revnum
	if err := rasvn.ParseTuple(params, "r", &rev); err != nil {
		return err
	}
	if err := c.trivialAuthRequest(); err != nil {
		return err
	}
	props, err := c.session.RevProps(ctx, rev)
	if err != nil {
		return c.readFailure(err, rev, "")
	}
	return c.reply("w(l)", wireSuccess, propItems(props))
}

func (c *connection) revProp(ctx context.Context, params []rasvn.Item) error {
	var rev svn.Revnum
	var name string
	if err := rasvn.ParseTuple(params, "rc", &rev, &name); err != nil {
		return err
	}
	if err := c.trivialAuthRequest(); err != nil {
		return err
	}
	value, ok, err := c.session.RevProp(ctx, rev, name)
	if err != nil {
		return c.readFailure(err, rev, "")
	}
	if !ok {
		return c.reply("w(())", wireSuccess)
	}
	return c.reply("w((s))", wireSuccess, value)
}

func str(value string) rasvn.Item { return rasvn.String([]byte(value)) }

const stackPropNameSlots = 16

func propItems(props svn.Props) []rasvn.Item {
	if len(props) == 0 {
		return nil
	}
	var nameScratch [stackPropNameSlots]string
	var names []string
	if len(props) <= len(nameScratch) {
		names = nameScratch[:0]
	} else {
		names = make([]string, 0, len(props))
	}
	for name := range props {
		names = append(names, name)
	}
	slices.Sort(names)
	items := make([]rasvn.Item, 0, len(names))
	for _, name := range names {
		items = append(items, rasvn.List(str(name), rasvn.String(props[name])))
	}
	return items
}

func (c *connection) readFailure(err error, rev svn.Revnum, full string) error {
	return c.failure(readError(err, rev, full))
}

func readError(err error, rev svn.Revnum, full string) error {
	switch {
	case errors.Is(err, svn.ErrFSNoSuchRevision):
		err = svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("No such revision %d", rev))
	case errors.Is(err, svn.ErrFSNotFound):
		err = svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("File not found: revision %d, path '%s'", rev, full))
	case errors.Is(err, svn.ErrFSNotFile):
		err = svn.NewError(svn.ErrFSNotFile, "Attempted to get checksum of a *non*-file node")
	}
	return err
}

type readRequest struct {
	name, full              string
	rev                     svn.Revnum
	props, contents, iprops bool
	fields                  svn.DirentFields
}

// serve.c: parse_dirent_fields. An omitted list requests all fields, an
// empty list none. Committed revision/date/author are fetched as a group.
//
//nolint:gochecknoglobals // Read-only table.
var direntFields = map[string]svn.DirentFields{
	"kind": svn.DirentKind, "size": svn.DirentSize, "has-props": svn.DirentHasProps,
	"created-rev": svn.DirentCreatedRev, "time": svn.DirentTime, "last-author": svn.DirentLastAuthor,
}

func parseRead(params []rasvn.Item, kind svn.NodeKind) (readRequest, error) {
	var r readRequest
	var fields []rasvn.Item
	var err error
	switch kind { //nolint:exhaustive // NodeNone selects a request for either kind.
	case svn.NodeFile:
		err = rasvn.ParseTuple(params, "c(?r)bb?b", &r.name, &r.rev, &r.props, &r.contents, &r.iprops)
	case svn.NodeDir:
		err = rasvn.ParseTuple(params, "c(?r)bb?lb", &r.name, &r.rev, &r.props, &r.contents, &fields, &r.iprops)
		if len(params) < minGetDirFieldsParam {
			r.fields = svn.DirentAll
		}
	default:
		err = rasvn.ParseTuple(params, "c(?r)", &r.name, &r.rev)
	}
	if err != nil {
		return r, err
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

func parseFields(fields []rasvn.Item) (svn.DirentFields, error) {
	var result svn.DirentFields
	for _, field := range fields {
		if field.Kind != rasvn.WordKind {
			return 0, svn.ErrRASvnMalformedData
		}
		result |= direntFields[field.Word]
	}
	return result, nil
}

func hasDotDotRelpath(name string) bool {
	return name == ".." || strings.HasPrefix(name, "../") || strings.HasSuffix(name, "/..") || strings.Contains(name, "/../")
}

func readName(name string) (string, error) {
	name = svnpath.RelpathCanonicalize(name)
	if strings.IndexByte(name, 0) >= 0 || hasDotDotRelpath(name) {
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
	return c.reply("w(w)", wireSuccess, kind.String())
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
		return c.reply("w(())", wireSuccess)
	}
	dateStr, err := c.formatParsedDirentDate(ctx, nil, *entry)
	if err != nil {
		return c.readFailure(err, r.rev, r.full)
	}
	return c.reply("w((l))", wireSuccess, direntItems(*entry, false, dateStr))
}

// formatParsedDirentDate formats entry.Time as a canonical Subversion
// timestamp. When entry.Time.IsZero(), it checks whether svn:date is actually
// present on entry.CreatedRev so an explicit "0001-01-01T00:00:00.000000Z"
// property is preserved while an absent svn:date maps to Unix epoch
// ("1970-01-01T00:00:00.000000Z", matching C dirent->time == apr_time_t(0)).
func (c *connection) formatParsedDirentDate(ctx context.Context, hasDateCache map[svn.Revnum]bool, entry svn.Dirent) (string, error) {
	if !entry.Time.IsZero() {
		return svn.FormatDate(entry.Time), nil
	}
	if !entry.CreatedRev.IsValid() {
		return epochDateString, nil
	}
	hasDate, cached := hasDateCache[entry.CreatedRev]
	if !cached {
		var err error
		_, hasDate, err = c.rawCommittedDate(ctx, entry.CreatedRev)
		if err != nil {
			return "", err
		}
		if hasDateCache != nil {
			hasDateCache[entry.CreatedRev] = hasDate
		}
	}
	if hasDate {
		return svn.FormatDate(entry.Time), nil
	}
	return epochDateString, nil
}

func direntItems(entry svn.Dirent, named bool, dateStr string) []rasvn.Item {
	capHint := direntBaseItems
	if named {
		capHint = direntNamedItems
	}
	items := make([]rasvn.Item, 0, capHint)
	if named {
		items = append(items, str(entry.Path))
		if entry.Kind == svn.NodeUnknown {
			entry.Kind = svn.NodeNone
		}
		if !entry.CreatedRev.IsValid() {
			entry.CreatedRev = 0
		}
	}
	var opt [2]rasvn.Item
	opt[0] = str(dateStr)
	date := opt[0:1]
	var author []rasvn.Item
	if entry.LastAuthor != "" {
		opt[1] = str(entry.LastAuthor)
		author = opt[1:2]
	}
	return append(items, rasvn.Word(entry.Kind.String()),
		rasvn.Number(uint64(entry.Size)), //nolint:gosec // serve.c uses the same cast.
		boolean(entry.HasProps),
		rasvn.Number(uint64(entry.CreatedRev)), //nolint:gosec // serve.c uses the same cast.
		rasvn.Item{Kind: rasvn.ListKind, List: date},
		rasvn.Item{Kind: rasvn.ListKind, List: author})
}

// serve.c: get_file, get_dir.
func (c *connection) get(ctx context.Context, params []rasvn.Item, kind svn.NodeKind) error {
	r, err := c.readPath(ctx, params, kind)
	if err != nil {
		return err
	}
	file := kind == svn.NodeFile
	r.rev, err = c.readRevision(ctx, r, file)
	if err != nil {
		return c.failure(err)
	}
	reply, err := c.readNode(ctx, r, file)
	if err != nil {
		return c.failure(err)
	}
	if err = c.reply("wl", wireSuccess, reply); err != nil || !file || !r.contents {
		return err
	}
	return c.sendContents(ctx, r)
}

// readRevision resolves an omitted revision. Even when no node data is requested, the revision
// must exist.
func (c *connection) readRevision(ctx context.Context, r readRequest, file bool) (svn.Revnum, error) {
	if r.rev.IsValid() && (file || r.props || r.contents || r.iprops) {
		return r.rev, nil
	}
	youngest, err := c.session.LatestRevision(ctx)
	if err != nil {
		return 0, err
	}
	if !r.rev.IsValid() {
		return youngest, nil
	}
	if r.rev > youngest {
		return 0, readError(svn.ErrFSNoSuchRevision, r.rev, r.full)
	}
	return r.rev, nil
}

// readNode returns the items of a get-file or get-dir reply.
func (c *connection) readNode(ctx context.Context, r readRequest, file bool) ([]rasvn.Item, error) {
	var reply []rasvn.Item
	if file {
		sum, err := c.session.FileChecksum(ctx, r.name, r.rev, svn.ChecksumMD5)
		if err != nil {
			return nil, readError(err, r.rev, r.full)
		}
		reply = append(reply, rasvn.List(str(sum.Hex())))
	}
	props, entries, err := c.readProps(ctx, r, file)
	if err != nil {
		return nil, readError(err, r.rev, r.full)
	}
	var parents []ra.InheritedProps
	if r.iprops {
		parents, err = c.readInherited(ctx, r, file)
		if err != nil {
			return nil, err
		}
	}
	if !file && r.contents && !r.props {
		entries, _, _, err = c.session.GetDir(ctx, r.name, r.rev, r.fields)
		if err != nil {
			return nil, readError(err, r.rev, r.full)
		}
	}
	reply = append(reply, rasvn.Number(uint64(r.rev)), rasvn.List(propItems(props)...)) //nolint:gosec // readRevision returns a valid revision.
	if !file {
		children, dirErr := c.buildGetDirChildren(ctx, entries, r.fields)
		if dirErr != nil {
			return nil, readError(dirErr, r.rev, r.full)
		}
		reply = append(reply, rasvn.List(children...))
	}
	if r.iprops {
		ipropsItems, ipropsErr := inheritedItems(ctx, parents)
		if ipropsErr != nil {
			return nil, ipropsErr
		}
		reply = append(reply, rasvn.List(ipropsItems...))
	}
	return reply, nil
}

// buildGetDirChildren encodes get-dir dirent tuples matching serve.c:1857-1880:
// whenever any committed-info field (created-rev, time, or last-author) is
// requested, get_dir transmits the raw svn:date revprop string (cdate) verbatim
// and falls back to epoch ("1970-01-01T00:00:00.000000Z") only when cdate is NULL.
func (c *connection) buildGetDirChildren(ctx context.Context, entries []svn.Dirent, fields svn.DirentFields) ([]rasvn.Item, error) {
	children := make([]rasvn.Item, 0, len(entries))
	wantCommitted := fields&committedDirentMask != 0
	var revDates map[svn.Revnum]string
	if wantCommitted && len(entries) > 0 {
		revDates = make(map[svn.Revnum]string, min(len(entries), maxDateCacheHint))
	}
	for _, entry := range entries {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		dateStr := epochDateString
		if wantCommitted && entry.CreatedRev.IsValid() {
			var err error
			dateStr, err = c.cachedCommittedDate(ctx, revDates, entry.CreatedRev)
			if err != nil {
				return nil, err
			}
		}
		children = append(children, rasvn.List(direntItems(entry, true, dateStr)...))
	}
	return children, nil
}

type rawRevPropReader interface {
	RevisionProps(ctx context.Context, revision svn.Revnum) (svn.Props, error)
}

// rawCommittedDate fetches the raw svn:date revision property for rev and
// truncates at the first NUL byte so (?c) C-string serialization matches
// Apache libsvn_ra_svn/marshal.c:write_tuple_cstring_opt.
func (c *connection) rawCommittedDate(ctx context.Context, rev svn.Revnum) (string, bool, error) {
	var raw []byte
	var found bool
	if rr, ok := c.repository.(rawRevPropReader); ok && rr != nil {
		rp, err := rr.RevisionProps(ctx, rev)
		if err != nil {
			return "", false, err
		}
		raw, found = rp[props.Date]
	} else {
		var err error
		raw, found, err = c.session.RevProp(ctx, rev, props.Date)
		if err != nil {
			return "", false, err
		}
	}
	if !found {
		return "", false, nil
	}
	if nul := bytes.IndexByte(raw, 0); nul >= 0 {
		raw = raw[:nul]
	}
	return string(raw), true, nil
}

func (c *connection) cachedCommittedDate(ctx context.Context, cache map[svn.Revnum]string, rev svn.Revnum) (string, error) {
	if cached, ok := cache[rev]; ok {
		return cached, nil
	}
	rawStr, found, err := c.rawCommittedDate(ctx, rev)
	if err != nil {
		return "", err
	}
	cdate := epochDateString
	if found {
		cdate = rawStr
	}
	cache[rev] = cdate
	return cdate, nil
}

// readProps returns the requested properties, and the entries when both come from one read.
func (c *connection) readProps(ctx context.Context, r readRequest, file bool) (svn.Props, []svn.Dirent, error) {
	switch {
	case !r.props:
		return nil, nil, nil
	case file:
		_, props, err := c.session.GetFile(ctx, r.name, r.rev, nil, true)
		return props, nil, err
	case r.contents:
		entries, _, props, err := c.session.GetDir(ctx, r.name, r.rev, r.fields)
		return props, entries, err
	default:
		props, err := nodeProps(ctx, c.session, r.name, r.rev)
		return props, nil, err
	}
}

func (c *connection) readInherited(ctx context.Context, r readRequest, file bool) ([]ra.InheritedProps, error) {
	failedPath := r.full
	parents, err := c.session.GetInheritedProps(ctx, r.name, r.rev)
	if !file && !r.props && (errors.Is(err, svn.ErrFSNotFound) || errors.Is(err, svn.ErrFSNotDirectory)) {
		parents, failedPath, err = c.missingInherited(ctx, r.full, r.rev)
	}
	if err != nil {
		return nil, readError(err, r.rev, failedPath)
	}
	return parents, nil
}

func (c *connection) sendContents(ctx context.Context, r readRequest) error {
	buf := acquireFileChunk()
	defer releaseFileChunk(buf)
	chunks := fileChunks{writer: c.writer, buf: buf, ctxErr: ctx.Err}
	_, _, err := c.session.GetFile(ctx, r.name, r.rev, &chunks, false)
	if chunks.err != nil {
		return chunks.err
	}
	if err == nil && chunks.used > 0 {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if e := c.writer.Encode(rasvn.String(chunks.buf[:chunks.used])); e != nil {
			return e
		}
	}
	if e := c.writer.Encode(rasvn.String(nil)); e != nil {
		return e
	}
	if err != nil {
		return c.readFailure(err, r.rev, r.full)
	}
	return c.reply("w()", wireSuccess)
}

// serve.c:get_props accepts files even for a get-dir without entries.
func nodeProps(ctx context.Context, session ra.Session, name string, rev svn.Revnum) (svn.Props, error) {
	kind, err := session.CheckPath(ctx, name, rev)
	if err == nil && kind == svn.NodeFile {
		_, props, fileErr := session.GetFile(ctx, name, rev, nil, true)
		return props, fileErr
	}
	if err != nil && !errors.Is(err, svn.ErrFSNotDirectory) {
		return nil, err
	}
	_, _, props, err := session.GetDir(ctx, name, rev, 0)
	return props, err
}

// libsvn_repos/fs-wrap.c: svn_repos_fs_get_inherited_props starts at the
// parent even when the target doesn't exist. Keep the connection URL intact
// without copying ralocal.Session by value.
func (c *connection) missingInherited(ctx context.Context, full string, rev svn.Revnum) ([]ra.InheritedProps, string, error) {
	origURL := c.session.URL()
	if err := c.session.Reparent(ctx, c.root); err != nil {
		return nil, full, err
	}
	defer func() { _ = c.session.Reparent(context.WithoutCancel(ctx), origURL) }()
	for full != "/" {
		if err := ctx.Err(); err != nil {
			return nil, full, err
		}
		full = path.Dir(full)
		name := full[1:]
		parents, err := c.session.GetInheritedProps(ctx, name, rev)
		if errors.Is(err, svn.ErrRANotAuthorized) {
			continue
		}
		if err != nil {
			return nil, full, err
		}
		props, err := nodeProps(ctx, c.session, name, rev)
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
	buf    *[fileChunkSize]byte
	ctxErr func() error
	used   int
	err    error
}

func (w *fileChunks) Write(p []byte) (int, error) {
	if w.buf == nil {
		w.buf = new([fileChunkSize]byte)
	}
	n := 0
	for n < len(p) {
		if w.ctxErr != nil {
			if err := w.ctxErr(); err != nil {
				w.err = err
				return n, err
			}
		}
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
