package rasvn

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

// Session accesses a Subversion repository over one negotiated ra_svn connection.
type Session struct {
	conn          *connection
	user          *url.Userinfo
	url           string
	repositoryURL string
	uuid          string
	capabilities  map[string]bool
}

func init() {
	ra.Register("svn", openSession)
	ra.Register("svn+*", openSession)
}

func openSession(ctx context.Context, parsed *url.URL, callbacks *ra.Callbacks) (ra.Session, string, error) {
	var conn *connection
	var err error
	if parsed.Scheme == "svn" {
		conn, err = dialConnection(ctx, parsed, callbacks)
	} else {
		conn, err = tunnelConnection(ctx, parsed, callbacks)
	}
	if err != nil {
		return nil, "", err
	}
	wireURL := *parsed
	wireURL.User = nil
	info, err := conn.handshake(ctx, wireURL.String())
	if err != nil {
		_ = conn.Close()
		return nil, "", err
	}
	repositoryURL := info.repositoryURL
	if repository, parseErr := url.Parse(repositoryURL); parseErr == nil {
		repository.User = nil
		repositoryURL = repository.String()
	}
	session := &Session{
		conn: conn, user: parsed.User, url: wireURL.String(), repositoryURL: repositoryURL,
		uuid: info.uuid, capabilities: info.capabilities,
	}
	return session, session.url, nil
}

// Reopen starts an independent session with the original credentials and callbacks.
func (session *Session) Reopen(ctx context.Context) (ra.Session, error) {
	parsed, err := url.Parse(session.url)
	if err != nil {
		return nil, errctx.Wrap("parse session URL", err)
	}
	parsed.User = session.user
	fresh, _, err := openSession(ctx, parsed, session.conn.callbacks)
	return fresh, err
}

// URL returns the current session anchor.
func (session *Session) URL() string { return session.url }

// Reparent moves the session anchor without opening a new connection.
func (session *Session) Reparent(ctx context.Context, rawURL string) error {
	parsed, err := url.Parse(rawURL)
	current, currentErr := url.Parse(session.url)
	if err != nil || currentErr != nil || parsed.Scheme != current.Scheme || parsed.Host == "" || parsed.Host != current.Host {
		return fmt.Errorf("%w: %q", svn.ErrRAIllegalURL, rawURL)
	}
	if _, err := session.conn.command(ctx, "reparent", String([]byte(rawURL))); err != nil {
		return err
	}
	session.url = rawURL
	return nil
}

// RepositoryRoot returns the root URL reported by the server at handshake.
func (session *Session) RepositoryRoot(context.Context) (string, error) {
	return session.repositoryURL, nil
}

// UUID returns the repository identifier from the handshake.
func (session *Session) UUID(context.Context) (string, error) { return session.uuid, nil }

// HasCapability reports whether the server advertised the requested capability.
func (session *Session) HasCapability(_ context.Context, capability ra.Capability) (bool, error) {
	wireName := string(capability)
	if capability == ra.CapabilitySvndiff2 {
		wireName = "accepts-svndiff2"
	}
	return session.capabilities[wireName], nil
}

// LatestRevision asks the server for the youngest repository revision.
func (session *Session) LatestRevision(ctx context.Context) (svn.Revnum, error) {
	items, err := session.conn.command(ctx, "get-latest-rev")
	if err != nil {
		return svn.InvalidRevnum, err
	}
	if len(items) != 1 {
		return svn.InvalidRevnum, malformed("invalid latest revision response")
	}
	return parseItemRevnum(items[0])
}

// DatedRevision finds the youngest revision committed at or before date.
func (session *Session) DatedRevision(ctx context.Context, date time.Time) (svn.Revnum, error) {
	items, err := session.conn.command(ctx, "get-dated-rev", String([]byte(svn.FormatDate(date))))
	if err != nil {
		return svn.InvalidRevnum, err
	}
	if len(items) != 1 {
		return svn.InvalidRevnum, malformed("invalid dated revision response")
	}
	return parseItemRevnum(items[0])
}

// RevProps fetches all revision properties for revision.
func (session *Session) RevProps(ctx context.Context, revision svn.Revnum) (svn.Props, error) {
	items, err := session.conn.command(ctx, "rev-proplist", revisionItem(revision))
	if err != nil {
		return nil, err
	}
	if len(items) != 1 || items[0].Kind != ListKind {
		return nil, malformed("invalid revision properties response")
	}
	return parseProps(items[0].List)
}

// RevProp fetches one revision property and reports whether it exists.
func (session *Session) RevProp(ctx context.Context, revision svn.Revnum, name string) ([]byte, bool, error) {
	items, err := session.conn.command(ctx, "rev-prop", revisionItem(revision), String([]byte(name)))
	if err != nil {
		return nil, false, err
	}
	optional, err := parseOptional(items)
	if err != nil {
		return nil, false, err
	}
	if len(optional) == 0 {
		return nil, false, nil
	}
	if len(optional) != 1 || optional[0].Kind != StringKind {
		return nil, false, malformed("invalid revision property response")
	}
	return optional[0].String, true, nil
}

// CheckPath returns the node kind at path in revision.
func (session *Session) CheckPath(ctx context.Context, path string, revision svn.Revnum) (svn.NodeKind, error) {
	items, err := session.conn.command(ctx, "check-path", String([]byte(path)), optionalRevision(revision))
	if err != nil {
		return svn.NodeUnknown, err
	}
	if len(items) != 1 || items[0].Kind != WordKind {
		return svn.NodeUnknown, malformed("invalid check-path response")
	}
	kind, err := svn.ParseNodeKind(items[0].Word)
	return kind, errctx.Wrap("check path kind", err)
}

// Stat fetches metadata for path, returning nil for a missing node.
func (session *Session) Stat(ctx context.Context, path string, revision svn.Revnum) (*svn.Dirent, error) {
	items, err := session.conn.command(ctx, "stat", String([]byte(path)), optionalRevision(revision))
	if err != nil {
		return nil, err
	}
	optional, err := parseOptional(items)
	if err != nil {
		return nil, err
	}
	if len(optional) == 0 {
		return nil, nil
	}
	if len(optional) != 1 || optional[0].Kind != ListKind {
		return nil, malformed("invalid stat response")
	}
	return parseDirent(optional[0].List, "")
}

// GetLock returns the lock on path, or nil if the path is unlocked.
func (session *Session) GetLock(ctx context.Context, path string) (*svn.Lock, error) {
	items, err := session.conn.command(ctx, "get-lock", String([]byte(path)))
	if err != nil {
		return nil, err
	}
	optional, err := parseOptional(items)
	if err != nil {
		return nil, err
	}
	if len(optional) == 0 {
		return nil, nil
	}
	if len(optional) != 1 || optional[0].Kind != ListKind {
		return nil, malformed("invalid get-lock response")
	}
	return parseLock(optional[0].List)
}

// GetFile writes file contents to destination and checks the server checksum
// when supplied. A nil destination skips the contents.
func (session *Session) GetFile(ctx context.Context, path string, revision svn.Revnum, destination io.Writer, wantProps bool) (svn.Revnum, svn.Props, error) {
	resultRevision := svn.InvalidRevnum
	var resultProps svn.Props
	wantContents := destination != nil
	err := session.conn.streamCommand(ctx, "get-file", func() error {
		items, err := session.conn.readResponse()
		if err != nil {
			return err
		}
		if len(items) < 3 || items[0].Kind != ListKind || items[2].Kind != ListKind {
			return malformed("invalid get-file response")
		}
		expectedChecksum, checksumErr := optionalItemString(items[0])
		if checksumErr != nil {
			return malformed("invalid file checksum")
		}
		resultRevision, err = parseItemRevnum(items[1])
		if err != nil {
			return err
		}
		resultProps, err = parseProps(items[2].List)
		if err != nil || !wantContents {
			return err
		}
		return session.conn.readFileContents(destination, expectedChecksum)
	}, String([]byte(path)), optionalRevision(revision), Word(boolWord(wantProps)), Word(boolWord(wantContents)))
	return resultRevision, resultProps, err
}

func (conn *connection) readFileContents(destination io.Writer, expectedChecksum string) error {
	checksum := md5.New()
	destination = io.MultiWriter(destination, checksum)
	for {
		chunk, err := conn.reader.Decode()
		if err != nil {
			return err
		}
		if chunk.Kind != StringKind {
			return malformed("file chunk is not a string")
		}
		if len(chunk.String) == 0 {
			break
		}
		if _, err := destination.Write(chunk.String); err != nil {
			return err //nolint:wrapcheck // Preserve the exact error supplied by the caller’s destination writer.
		}
	}
	if _, err := conn.readResponse(); err != nil {
		return err
	}
	if expectedChecksum != "" && !equalHex(expectedChecksum, checksum.Sum(nil)) {
		return fmt.Errorf("%w: expected MD5 %s, got %x", svn.ErrChecksumMismatch, expectedChecksum, checksum.Sum(nil))
	}
	return nil
}

// GetDir returns entries sorted by path, the resolved revision and directory properties.
func (session *Session) GetDir(ctx context.Context, path string, revision svn.Revnum, fields svn.DirentFields) ([]svn.Dirent, svn.Revnum, svn.Props, error) {
	fieldItems := direntFieldItems(fields)
	items, err := session.conn.command(ctx, "get-dir", String([]byte(path)), optionalRevision(revision), Word("true"), Word("true"), List(fieldItems...))
	if err != nil {
		return nil, svn.InvalidRevnum, nil, err
	}
	if len(items) < 3 || items[0].Kind != NumberKind || items[1].Kind != ListKind || items[2].Kind != ListKind {
		return nil, svn.InvalidRevnum, nil, malformed("invalid get-dir response")
	}
	props, err := parseProps(items[1].List)
	if err != nil {
		return nil, svn.InvalidRevnum, nil, err
	}
	entries := make([]svn.Dirent, 0, len(items[2].List))
	for _, item := range items[2].List {
		if item.Kind != ListKind || len(item.List) == 0 || item.List[0].Kind != StringKind {
			return nil, svn.InvalidRevnum, nil, malformed("invalid get-dir entry")
		}
		entry, parseDirentErr := parseDirent(item.List[1:], string(item.List[0].String))
		if parseDirentErr != nil {
			return nil, svn.InvalidRevnum, nil, parseDirentErr
		}
		filterDirent(entry, fields)
		entries = append(entries, *entry)
	}
	dirRev, err := parseItemRevnum(items[0])
	if err != nil {
		return nil, svn.InvalidRevnum, nil, err
	}
	sort.Slice(entries, func(left, right int) bool { return entries[left].Path < entries[right].Path })
	return entries, dirRev, props, nil
}

func filterDirent(entry *svn.Dirent, fields svn.DirentFields) {
	if fields&svn.DirentKind == 0 {
		entry.Kind = svn.NodeUnknown
	}
	if fields&svn.DirentSize == 0 {
		entry.Size = 0
	}
	if fields&svn.DirentHasProps == 0 {
		entry.HasProps = false
	}
	if fields&svn.DirentCreatedRev == 0 {
		entry.CreatedRev = svn.InvalidRevnum
	}
	if fields&svn.DirentTime == 0 {
		entry.Time = time.Time{}
	}
	if fields&svn.DirentLastAuthor == 0 {
		entry.LastAuthor = ""
	}
}

// GetLocks fetches locks under path up to the requested depth.
func (session *Session) GetLocks(ctx context.Context, path string, depth svn.Depth) (map[string]*svn.Lock, error) {
	items, err := session.conn.command(ctx, "get-locks", String([]byte(path)), List(Word(depth.String())))
	if err != nil {
		return nil, err
	}
	if len(items) != 1 || items[0].Kind != ListKind {
		return nil, malformed("invalid get-locks response")
	}
	locks := make(map[string]*svn.Lock, len(items[0].List))
	for _, item := range items[0].List {
		if item.Kind != ListKind {
			return nil, malformed("invalid lock entry")
		}
		lock, err := parseLock(item.List)
		if err != nil {
			return nil, err
		}
		locks[lock.Path] = lock
	}
	return locks, nil
}

// GetDeletedRev finds the deletion of path after pegRevision, or returns svn.InvalidRevnum if none was found.
func (session *Session) GetDeletedRev(ctx context.Context, path string, pegRevision, endRevision svn.Revnum) (svn.Revnum, error) {
	items, err := session.conn.command(ctx, "get-deleted-rev", String([]byte(path)), revisionItem(pegRevision), revisionItem(endRevision))
	if errors.Is(err, svn.ErrEntryMissingRevision) {
		return svn.InvalidRevnum, nil
	}
	if err != nil {
		return svn.InvalidRevnum, err
	}
	if len(items) != 1 || items[0].Kind != NumberKind {
		return svn.InvalidRevnum, malformed("invalid deleted revision response")
	}
	if items[0].Number == ^uint64(0) {
		return svn.InvalidRevnum, nil
	}
	return parseItemRevnum(items[0])
}

// GetMergeinfo fetches merge tracking data for the requested paths and inheritance mode.
func (session *Session) GetMergeinfo(ctx context.Context, paths []string, revision svn.Revnum, inheritance mergeinfo.Inheritance, descendants bool) (map[string]mergeinfo.Mergeinfo, error) {
	pathItems := make([]Item, 0, len(paths))
	for _, path := range paths {
		pathItems = append(pathItems, String([]byte(path)))
	}
	items, err := session.conn.command(ctx, "get-mergeinfo", List(pathItems...), optionalRevision(revision), Word(inheritanceWord(inheritance)), Word(boolWord(descendants)))
	if err != nil {
		return nil, err
	}
	if len(items) != 1 || items[0].Kind != ListKind {
		return nil, malformed("invalid mergeinfo response")
	}
	result := make(map[string]mergeinfo.Mergeinfo, len(items[0].List))
	for _, item := range items[0].List {
		if item.Kind != ListKind || len(item.List) != 2 || item.List[0].Kind != StringKind || item.List[1].Kind != StringKind {
			return nil, malformed("invalid mergeinfo entry")
		}
		parsed, err := mergeinfo.Parse(string(item.List[1].String))
		if err != nil {
			return nil, errctx.Wrap("parse mergeinfo", err)
		}
		result[string(item.List[0].String)] = parsed
	}
	return result, nil
}

// GetInheritedProps returns the ancestor properties inherited by path in revision.
func (session *Session) GetInheritedProps(ctx context.Context, path string, revision svn.Revnum) ([]ra.InheritedProps, error) {
	items, err := session.conn.command(ctx, "get-iprops", String([]byte(path)), optionalRevision(revision))
	if err != nil {
		return nil, err
	}
	if len(items) != 1 || items[0].Kind != ListKind {
		return nil, malformed("invalid inherited properties response")
	}
	result := make([]ra.InheritedProps, 0, len(items[0].List))
	for _, item := range items[0].List {
		if item.Kind != ListKind || len(item.List) != 2 || item.List[0].Kind != StringKind || item.List[1].Kind != ListKind {
			return nil, malformed("invalid inherited properties entry")
		}
		props, err := parseProps(item.List[1].List)
		if err != nil {
			return nil, err
		}
		result = append(result, ra.InheritedProps{Path: string(item.List[0].String), Props: props})
	}
	return result, nil
}

// List visits matching entries in server order using the negotiated list command.
func (session *Session) List(ctx context.Context, path string, revision svn.Revnum, patterns []string, depth svn.Depth, fields svn.DirentFields, handler func(string, *svn.Dirent) error) error {
	if !session.capabilities[string(ra.CapabilityList)] {
		return fmt.Errorf("%w: server does not support list", svn.ErrUnsupportedFeature)
	}
	patternItems := make([]Item, 0, len(patterns))
	for _, pattern := range patterns {
		patternItems = append(patternItems, String([]byte(pattern)))
	}
	parameters := []Item{String([]byte(path)), optionalRevision(revision), Word(depth.String()), List(direntFieldItems(fields)...)}
	if patterns != nil {
		parameters = append(parameters, List(patternItems...))
	}
	return session.conn.streamItems(ctx, "list", func(item Item) error {
		entryPath, entry, err := parseListDirent(item, fields)
		if err != nil {
			return err
		}
		if handler != nil {
			return handler(entryPath, entry)
		}
		return nil
	}, parameters...)
}

// Log delivers log entries with the revision properties requested by options.
func (session *Session) Log(ctx context.Context, options ra.LogOptions, handler func(*svn.LogEntry) error) error {
	paths := make([]Item, 0, len(options.Paths))
	for _, path := range options.Paths {
		paths = append(paths, String([]byte(path)))
	}
	parameters := []Item{
		List(paths...), optionalRevision(options.Start), optionalRevision(options.End), Word(boolWord(options.DiscoverChangedPaths)),
		Word(boolWord(options.StrictNodeHistory)), Number(uint64(options.Limit)), //nolint:gosec // Preserve the unsigned wire value even for negative limits.
		Word(boolWord(options.IncludeMerged)),
	}
	if options.RevProps == nil {
		parameters = append(parameters, Word("all-revprops"), List())
	} else {
		revprops := make([]Item, 0, len(options.RevProps))
		for _, name := range options.RevProps {
			revprops = append(revprops, String([]byte(name)))
		}
		parameters = append(parameters, Word("revprops"), List(revprops...))
	}
	return session.conn.streamItems(ctx, "log", func(item Item) error {
		entry, err := parseLogEntry(item)
		if err != nil {
			return err
		}
		populateLogRevProps(entry, options.RevProps)
		if handler != nil {
			return handler(entry)
		}
		return nil
	}, parameters...)
}

func populateLogRevProps(entry *svn.LogEntry, names []string) {
	if names == nil || slices.Contains(names, "svn:author") {
		entry.RevProps["svn:author"] = []byte(entry.Author)
	}
	if (names == nil || slices.Contains(names, "svn:date")) && !entry.Date.IsZero() {
		entry.RevProps["svn:date"] = []byte(svn.FormatDate(entry.Date))
	}
	if names == nil || slices.Contains(names, "svn:log") {
		entry.RevProps["svn:log"] = []byte(entry.Message)
	}
}

// GetLocations traces path at pegRevision to its locations in the requested revisions.
func (session *Session) GetLocations(ctx context.Context, path string, pegRevision svn.Revnum, revisions []svn.Revnum) (map[svn.Revnum]string, error) {
	revisionItems := make([]Item, 0, len(revisions))
	for _, revision := range revisions {
		revisionItems = append(revisionItems, revisionItem(revision))
	}
	result := make(map[svn.Revnum]string)
	err := session.conn.streamItems(ctx, "get-locations", func(item Item) error {
		if item.Kind != ListKind || len(item.List) != 2 || item.List[1].Kind != StringKind {
			return malformed("invalid location entry")
		}
		locRev, revErr := parseItemRevnum(item.List[0])
		if revErr != nil {
			return revErr
		}
		result[locRev] = string(item.List[1].String)
		return nil
	}, String([]byte(path)), revisionItem(pegRevision), List(revisionItems...))
	return result, err
}

// GetLocationSegments visits revision ranges over which the location of path was unchanged.
func (session *Session) GetLocationSegments(ctx context.Context, path string, pegRevision, startRevision, endRevision svn.Revnum, handler func(ra.LocationSegment) error) error {
	return session.conn.streamItems(ctx, "get-location-segments", func(item Item) error {
		if item.Kind != ListKind || len(item.List) != 3 || item.List[2].Kind != ListKind {
			return malformed("invalid location segment")
		}
		rangeStart, startErr := parseItemRevnum(item.List[0])
		rangeEnd, endErr := parseItemRevnum(item.List[1])
		if startErr != nil || endErr != nil {
			return malformed("invalid location segment")
		}
		segmentPath, err := optionalItemString(item.List[2])
		if err != nil {
			return malformed("invalid location segment path")
		}
		segment := ra.LocationSegment{RangeStart: rangeStart, RangeEnd: rangeEnd, Path: segmentPath}
		if handler != nil {
			return handler(segment)
		}
		return nil
	}, String([]byte(path)), optionalRevision(pegRevision), optionalRevision(startRevision), optionalRevision(endRevision))
}

// GetFileRevs streams file revisions and drains unread delta chunks between callbacks.
func (session *Session) GetFileRevs(ctx context.Context, path string, startRevision, endRevision svn.Revnum, includeMerged bool, handler ra.FileRevHandler) error {
	return session.conn.streamItems(ctx, "get-file-revs", func(item Item) error {
		revision, err := parseFileRevision(item)
		if err != nil {
			return err
		}
		firstChunk, err := session.conn.readRevisionChunk()
		if err != nil {
			return err
		}
		if len(firstChunk) != 0 {
			return session.streamFileRevisionDelta(ctx, revision, firstChunk, handler)
		}
		if handler != nil {
			return handler(ctx, revision)
		}
		return nil
	}, String([]byte(path)), optionalRevision(startRevision), optionalRevision(endRevision), Word(boolWord(includeMerged)))
}

func (conn *connection) readRevisionChunk() ([]byte, error) {
	chunk, err := conn.reader.Decode()
	if err != nil {
		return nil, err
	}
	if chunk.Kind != StringKind {
		return nil, malformed("file revision delta chunk is not a string")
	}
	return chunk.String, nil
}

func (session *Session) streamFileRevisionDelta(ctx context.Context, revision ra.FileRevision, first []byte, handler ra.FileRevHandler) error {
	if handler == nil {
		return session.conn.pipeRevisionChunks(nil, first)
	}
	pipeReader, pipeWriter := io.Pipe()
	result := make(chan error, 1)
	go func() {
		var err error
		defer func() {
			if recover() != nil {
				err = errors.New("rasvn: file revision handler panic")
			}
			_ = pipeReader.CloseWithError(err)
			result <- err
		}()
		windows, openErr := delta.NewSvndiffReader(pipeReader)
		err = openErr
		if err == nil {
			revision.Delta = windows
			err = handler(ctx, revision)
		}
	}()
	if err := session.conn.pipeRevisionChunks(pipeWriter, first); err != nil {
		return errors.Join(err, <-result)
	}
	return <-result
}

// Drain through the empty chunk even when the handler stops reading early.
func (conn *connection) pipeRevisionChunks(writer *io.PipeWriter, chunk []byte) error {
	for {
		if writer != nil {
			if _, err := writer.Write(chunk); err != nil {
				_ = writer.Close()
				writer = nil
			}
		}
		var err error
		chunk, err = conn.readRevisionChunk()
		if err != nil || len(chunk) == 0 {
			if writer != nil {
				_ = writer.CloseWithError(err)
			}
			return err
		}
	}
}

func parseListDirent(item Item, fields svn.DirentFields) (string, *svn.Dirent, error) {
	if item.Kind != ListKind || len(item.List) < 2 || item.List[0].Kind != StringKind || item.List[1].Kind != WordKind {
		return "", nil, malformed("invalid list entry")
	}
	path := string(item.List[0].String)
	kind, err := svn.ParseNodeKind(item.List[1].Word)
	if err != nil {
		return "", nil, errctx.Wrap("parse list entry kind", err)
	}
	entry := &svn.Dirent{Path: path, Kind: kind, Size: -1, CreatedRev: svn.InvalidRevnum}
	index := 2
	for _, field := range []svn.DirentFields{svn.DirentSize, svn.DirentHasProps, svn.DirentCreatedRev, svn.DirentTime, svn.DirentLastAuthor} {
		if fields&field == 0 {
			continue
		}
		if index >= len(item.List) || item.List[index].Kind != ListKind || len(item.List[index].List) > 1 {
			return "", nil, malformed("invalid optional list field")
		}
		optional := item.List[index].List
		index++
		if len(optional) == 0 {
			continue
		}
		if fieldErr := parseListField(entry, field, optional[0]); fieldErr != nil {
			return "", nil, fieldErr
		}
	}
	return path, entry, nil
}

func parseListField(entry *svn.Dirent, field svn.DirentFields, value Item) error {
	switch field {
	case svn.DirentKind, svn.DirentAll:
		return malformed("invalid optional list field")
	case svn.DirentSize:
		size, sizeErr := parseItemInt64(value)
		if sizeErr != nil {
			return malformed("invalid list entry size")
		}
		entry.Size = size
	case svn.DirentHasProps:
		if value.Kind != WordKind || (value.Word != "true" && value.Word != "false") {
			return malformed("invalid list entry property flag")
		}
		entry.HasProps = value.Word == "true"
	case svn.DirentCreatedRev:
		createdRev, revErr := parseItemRevnum(value)
		if revErr != nil {
			return malformed("invalid list entry revision")
		}
		entry.CreatedRev = createdRev
	case svn.DirentTime:
		if value.Kind != StringKind {
			return malformed("invalid list entry date")
		}
		parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(value.String)))
		if err != nil {
			return malformedCause(err, "invalid list entry date")
		}
		entry.Time = parsed
	case svn.DirentLastAuthor:
		if value.Kind != StringKind {
			return malformed("invalid list entry author")
		}
		entry.LastAuthor = string(value.String)
	}
	return nil
}

func parseLogEntry(item Item) (*svn.LogEntry, error) {
	if item.Kind != ListKind || len(item.List) < 5 || item.List[0].Kind != ListKind {
		return nil, malformed("invalid log entry")
	}
	logRev, err := parseItemRevnum(item.List[1])
	if err != nil {
		return nil, malformed("invalid log entry")
	}
	entry := &svn.LogEntry{Revision: logRev, RevProps: make(svn.Props)}
	if err := parseLogProperties(entry, item.List[2:5]); err != nil {
		return nil, err
	}
	for _, changed := range item.List[0].List {
		parsed, err := parseChangedPath(changed)
		if err != nil {
			return nil, err
		}
		entry.ChangedPaths = append(entry.ChangedPaths, parsed)
	}
	if err := parseLogFlags(entry, item.List); err != nil {
		return nil, err
	}
	return entry, nil
}

func parseLogProperties(entry *svn.LogEntry, items []Item) error {
	for index, target := range []*string{&entry.Author, nil, &entry.Message} {
		value, err := optionalItemString(items[index])
		if err != nil {
			return malformed("invalid log revision property")
		}
		if len(items[index].List) == 0 {
			continue
		}
		if target != nil {
			*target = value
			continue
		}
		entry.Date, err = time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
		if err != nil {
			return malformedCause(err, "invalid log date")
		}
	}
	return nil
}

func parseLogFlags(entry *svn.LogEntry, items []Item) error {
	if len(items) > 5 && items[5].Kind == WordKind {
		entry.HasChildren = items[5].Word == "true"
	}
	if len(items) > 6 && items[6].Kind == WordKind && items[6].Word == "true" {
		entry.Revision = svn.InvalidRevnum
	}
	if len(items) > 8 && items[8].Kind == ListKind {
		props, err := parseProps(items[8].List)
		if err != nil {
			return err
		}
		entry.RevProps = props
	}
	if len(items) > 9 && items[9].Kind == WordKind {
		entry.SubtractiveMerge = items[9].Word == "true"
	}
	return nil
}

func parseChangedPath(item Item) (svn.ChangedPath, error) {
	if item.Kind != ListKind || len(item.List) < 2 || item.List[0].Kind != StringKind || item.List[1].Kind != WordKind || len(item.List[1].Word) != 1 {
		return svn.ChangedPath{}, malformed("invalid changed path")
	}
	changed := svn.ChangedPath{Path: string(item.List[0].String), Action: svn.LogChangeAction(item.List[1].Word[0]), CopyfromRev: svn.InvalidRevnum}
	if len(item.List) > 2 && item.List[2].Kind == ListKind && len(item.List[2].List) == 2 {
		copyRev, copyErr := parseItemRevnum(item.List[2].List[1])
		if copyErr != nil {
			return svn.ChangedPath{}, copyErr
		}
		changed.CopyfromPath = string(item.List[2].List[0].String)
		changed.CopyfromRev = copyRev
	}
	if len(item.List) <= 3 || item.List[3].Kind != ListKind {
		return changed, nil
	}
	flags := item.List[3].List
	if len(flags) > 0 {
		nodeKind := flags[0].Word
		if flags[0].Kind == StringKind {
			nodeKind = string(flags[0].String)
		} else if flags[0].Kind != WordKind {
			return svn.ChangedPath{}, malformed("invalid changed path node kind")
		}
		changed.NodeKind, _ = svn.ParseNodeKind(nodeKind)
	}
	if len(flags) > 1 {
		changed.TextModified = parseTristate(flags[1])
	}
	if len(flags) > 2 {
		changed.PropsModified = parseTristate(flags[2])
	}
	return changed, nil
}

func parseTristate(item Item) svn.Tristate {
	if item.Kind != WordKind {
		return svn.TristateUnknown
	}
	if item.Word == "true" {
		return svn.TristateTrue
	}
	if item.Word == "false" {
		return svn.TristateFalse
	}
	return svn.TristateUnknown
}

func parseFileRevision(item Item) (ra.FileRevision, error) {
	if item.Kind != ListKind || len(item.List) < 4 || item.List[0].Kind != StringKind || item.List[2].Kind != ListKind || item.List[3].Kind != ListKind {
		return ra.FileRevision{}, malformed("invalid file revision")
	}
	revNum, err := parseItemRevnum(item.List[1])
	if err != nil {
		return ra.FileRevision{}, malformed("invalid file revision")
	}
	revision := ra.FileRevision{Path: string(item.List[0].String), Revision: revNum}
	revision.RevProps, err = parseProps(item.List[2].List)
	if err != nil {
		return ra.FileRevision{}, err
	}
	revision.PropDiffs, err = parsePropDiffs(item.List[3].List)
	if err != nil {
		return ra.FileRevision{}, err
	}
	if len(item.List) > 4 && item.List[4].Kind == WordKind {
		revision.Merged = item.List[4].Word == "true"
	}
	return revision, nil
}

func parsePropDiffs(items []Item) (svn.Props, error) {
	props := make(svn.Props, len(items))
	for _, item := range items {
		if item.Kind != ListKind || len(item.List) != 2 || item.List[0].Kind != StringKind || item.List[1].Kind != ListKind || len(item.List[1].List) > 1 {
			return nil, malformed("invalid property delta")
		}
		var value []byte
		if len(item.List[1].List) == 1 {
			value = append([]byte{}, item.List[1].List[0].String...)
		}
		props[string(item.List[0].String)] = value
	}
	return props, nil
}

func boolWord(value bool) string {
	if value {
		return "true"
	}
	return "false"
}

func inheritanceWord(inheritance mergeinfo.Inheritance) string {
	switch inheritance {
	case mergeinfo.InheritanceExplicit:
		return "explicit"
	case mergeinfo.InheritanceInherited:
		return "inherited"
	case mergeinfo.InheritanceNearestAncestor:
		fallthrough
	default:
		return "nearest-ancestor"
	}
}

func direntFieldItems(fields svn.DirentFields) []Item {
	values := []struct {
		field svn.DirentFields
		word  string
	}{{svn.DirentKind, "kind"}, {svn.DirentSize, "size"}, {svn.DirentHasProps, "has-props"}, {svn.DirentCreatedRev, "created-rev"}, {svn.DirentTime, "time"}, {svn.DirentLastAuthor, "last-author"}}
	items := make([]Item, 0, len(values))
	for _, value := range values {
		if fields&value.field != 0 {
			items = append(items, Word(value.word))
		}
	}
	return items
}

func equalHex(value string, digest []byte) bool {
	decoded, err := hex.DecodeString(value)
	if err != nil || len(decoded) != len(digest) {
		return false
	}
	var difference byte
	for index := range decoded {
		difference |= decoded[index] ^ digest[index]
	}
	return difference == 0
}

func parseOptional(items []Item) ([]Item, error) {
	if len(items) != 1 || items[0].Kind != ListKind {
		return nil, malformed("invalid optional response")
	}
	return items[0].List, nil
}

func optionalRevision(revision svn.Revnum) Item {
	if revision == svn.InvalidRevnum {
		return List()
	}
	return List(revisionItem(revision))
}

func parseProps(items []Item) (svn.Props, error) {
	props := make(svn.Props, len(items))
	for _, item := range items {
		if item.Kind != ListKind || len(item.List) != 2 || item.List[0].Kind != StringKind || item.List[1].Kind != StringKind {
			return nil, malformed("invalid property list")
		}
		props[string(item.List[0].String)] = append([]byte(nil), item.List[1].String...)
	}
	return props, nil
}

func parseDirent(items []Item, path string) (*svn.Dirent, error) {
	if len(items) < 4 || items[0].Kind != WordKind || items[2].Kind != WordKind {
		return nil, malformed("invalid directory entry %#v", items)
	}
	size, sizeErr := parseItemInt64(items[1])
	createdRev, revErr := parseItemRevnum(items[3])
	if sizeErr != nil || revErr != nil {
		return nil, malformed("invalid directory entry %#v", items)
	}
	kind, err := svn.ParseNodeKind(items[0].Word)
	if err != nil {
		return nil, malformedCause(err, "invalid directory entry kind")
	}
	dirent := &svn.Dirent{Path: path, Kind: kind, Size: size, HasProps: items[2].Word == "true", CreatedRev: createdRev}
	if items[2].Word != "true" && items[2].Word != "false" {
		return nil, malformed("invalid directory entry property flag")
	}
	if len(items) <= 4 {
		return dirent, nil
	}
	if items[4].Kind != ListKind || len(items[4].List) > 1 {
		return nil, malformed("invalid directory entry date")
	}
	if len(items[4].List) == 1 {
		dirent.Time, err = time.Parse(time.RFC3339Nano, strings.TrimSpace(string(items[4].List[0].String)))
		if err != nil {
			return nil, malformedCause(err, "invalid directory entry date")
		}
	}
	if len(items) > 5 && len(items[5].List) == 1 {
		dirent.LastAuthor = string(items[5].List[0].String)
	}
	return dirent, nil
}

func parseLock(items []Item) (*svn.Lock, error) {
	if len(items) < 6 || items[0].Kind != StringKind || items[1].Kind != StringKind || items[2].Kind != StringKind || items[3].Kind != ListKind || items[4].Kind != StringKind || items[5].Kind != ListKind {
		return nil, malformed("invalid lock description")
	}
	lock := &svn.Lock{Path: string(items[0].String), Token: string(items[1].String), Owner: string(items[2].String)}
	var err error
	if len(items[3].List) == 1 {
		lock.Comment = string(items[3].List[0].String)
	}
	lock.CreationDate, err = time.Parse(time.RFC3339Nano, strings.TrimSpace(string(items[4].String)))
	if err != nil {
		return nil, malformedCause(err, "invalid lock creation date")
	}
	if len(items[5].List) == 1 {
		lock.ExpirationDate, err = time.Parse(time.RFC3339Nano, strings.TrimSpace(string(items[5].List[0].String)))
		if err != nil {
			return nil, malformedCause(err, "invalid lock expiration date")
		}
	}
	return lock, nil
}

// ChangeRevProp sets or deletes a revision property, checking oldValue unless dontCare is true.
func (session *Session) ChangeRevProp(ctx context.Context, revision svn.Revnum, name string, value, oldValue []byte, dontCare bool) error {
	if !revision.IsValid() || name == "" {
		return fmt.Errorf("%w: invalid revision property change", svn.ErrIncorrectParams)
	}
	if session.capabilities[string(ra.CapabilityAtomicRevprops)] {
		old := []Item{Word(boolWord(dontCare))}
		if !dontCare && oldValue != nil {
			old = append(old, String(oldValue))
		}
		_, err := session.conn.command(ctx, "change-rev-prop2", revisionItem(revision), String([]byte(name)), optionalBytes(value), List(old...))
		return err
	}
	if !dontCare {
		return fmt.Errorf("%w: server does not support atomic revision property changes", svn.ErrRANotImplemented)
	}
	parameters := []Item{revisionItem(revision), String([]byte(name))}
	if value != nil {
		parameters = append(parameters, String(value))
	}
	_, err := session.conn.command(ctx, "change-rev-prop", parameters...)
	return err
}

// DoUpdate starts a report of local state for an update to revision.
func (session *Session) DoUpdate(ctx context.Context, revision svn.Revnum, target string, depth svn.Depth, sendCopyfrom, ignoreAncestry bool, editor delta.Editor) (ra.Reporter, error) {
	return session.startReport(ctx, "update", editor, optionalRevision(revision), String([]byte(target)), Word(boolWord(reportRecurse(depth))), Word(depth.String()), Word(boolWord(sendCopyfrom)), Word(boolWord(ignoreAncestry)))
}

// DoSwitch starts an update report that switches target to switchURL.
func (session *Session) DoSwitch(ctx context.Context, revision svn.Revnum, target string, depth svn.Depth, switchURL string, sendCopyfrom, ignoreAncestry bool, editor delta.Editor) (ra.Reporter, error) {
	return session.startReport(ctx, "switch", editor, optionalRevision(revision), String([]byte(target)), Word(boolWord(reportRecurse(depth))), String([]byte(switchURL)), Word(depth.String()), Word(boolWord(sendCopyfrom)), Word(boolWord(ignoreAncestry)))
}

// DoStatus starts a report to compare local state with the repository at revision.
func (session *Session) DoStatus(ctx context.Context, target string, revision svn.Revnum, depth svn.Depth, editor delta.Editor) (ra.Reporter, error) {
	return session.startReport(ctx, "status", editor, String([]byte(target)), Word(boolWord(reportRecurse(depth))), optionalRevision(revision), Word(depth.String()))
}

// DoDiff starts a report of differences between target and versusURL.
func (session *Session) DoDiff(ctx context.Context, revision svn.Revnum, target string, depth svn.Depth, ignoreAncestry, textDeltas bool, versusURL string, editor delta.Editor) (ra.Reporter, error) {
	return session.startReport(ctx, "diff", editor, optionalRevision(revision), String([]byte(target)), Word(boolWord(reportRecurse(depth))), Word(boolWord(ignoreAncestry)), String([]byte(versusURL)), Word(boolWord(textDeltas)), Word(depth.String()))
}

// GetCommitEditor starts a commit. The editor owns the connection until the edit ends.
func (session *Session) GetCommitEditor(ctx context.Context, revprops svn.Props, lockTokens map[string]string, keepLocks bool, callback func(*ra.CommitInfo) error) (delta.Editor, error) {
	return session.startCommit(ctx, revprops, lockTokens, keepLocks, callback)
}

// Lock requests locks in path order and reports each result through callback.
func (session *Session) Lock(ctx context.Context, pathRevisions map[string]svn.Revnum, comment string, steal bool, callback ra.LockCallback) error {
	paths := sortedRevisionPaths(pathRevisions)
	if len(paths) == 0 {
		return nil
	}
	entries := make([]Item, 0, len(paths))
	for _, path := range paths {
		entries = append(entries, List(String([]byte(path)), optionalRevision(pathRevisions[path])))
	}
	err := session.conn.lockBatch(ctx, "lock-many", paths, callback, optionalText(comment), Word(boolWord(steal)), List(entries...))
	if !errors.Is(err, svn.ErrRASvnUnknownCmd) {
		return err
	}
	for _, path := range paths {
		lock, commandErr := session.conn.lockPath(ctx, path, pathRevisions[path], comment, steal)
		if callback != nil {
			if callbackErr := callback(path, lock, commandErr); callbackErr != nil {
				return callbackErr
			}
		} else if commandErr != nil {
			return commandErr
		}
	}
	return nil
}

// Unlock releases locks in path order, optionally breaking them without a matching token.
func (session *Session) Unlock(ctx context.Context, pathTokens map[string]string, breakLock bool, callback ra.LockCallback) error {
	paths := sortedStringPaths(pathTokens)
	if len(paths) == 0 {
		return nil
	}
	entries := make([]Item, 0, len(paths))
	for _, path := range paths {
		entries = append(entries, List(String([]byte(path)), optionalText(pathTokens[path])))
	}
	err := session.conn.lockBatch(ctx, "unlock-many", paths, callback, Word(boolWord(breakLock)), List(entries...))
	if !errors.Is(err, svn.ErrRASvnUnknownCmd) {
		return err
	}
	for _, path := range paths {
		_, commandErr := session.conn.command(ctx, "unlock", String([]byte(path)), optionalText(pathTokens[path]), Word(boolWord(breakLock)))
		if callback != nil {
			if callbackErr := callback(path, nil, commandErr); callbackErr != nil {
				return callbackErr
			}
		} else if commandErr != nil {
			return commandErr
		}
	}
	return nil
}

// Replay drives editor with the changes made in a single revision.
func (session *Session) Replay(ctx context.Context, revision, lowWaterMark svn.Revnum, sendDeltas bool, editor delta.Editor) error {
	return session.conn.streamCommand(ctx, "replay", func() error {
		if err := session.conn.driveEditor(ctx, editor, true); err != nil {
			return err
		}
		_, err := session.conn.readResponse()
		return err
	}, revisionItem(revision), revisionItem(lowWaterMark), Word(boolWord(sendDeltas)))
}

// ReplayRange replays each revision from start through end with its own editor.
func (session *Session) ReplayRange(ctx context.Context, start, end, lowWaterMark svn.Revnum, sendDeltas bool, startRevision func(svn.Revnum, svn.Props) (delta.Editor, error), finishRevision func(svn.Revnum, svn.Props, delta.Editor) error) error {
	if !start.IsValid() || end < start || !lowWaterMark.IsValid() || startRevision == nil || finishRevision == nil {
		return fmt.Errorf("%w: invalid replay range", svn.ErrIncorrectParams)
	}
	return session.conn.streamCommand(ctx, "replay-range", func() error {
		return session.conn.replayRange(ctx, start, end, startRevision, finishRevision)
	}, revisionItem(start), revisionItem(end), revisionItem(lowWaterMark), Word(boolWord(sendDeltas)))
}

func (conn *connection) replayRange(ctx context.Context, start, end svn.Revnum, startRevision func(svn.Revnum, svn.Props) (delta.Editor, error), finishRevision func(svn.Revnum, svn.Props, delta.Editor) error) error {
	for revision := start; ; revision++ {
		props, err := conn.readReplayProps()
		if err != nil {
			return err
		}
		editor, err := startRevision(revision, props)
		if err != nil {
			return err
		}
		if err := conn.driveEditor(ctx, editor, true); err != nil {
			return err
		}
		if err := finishRevision(revision, props, editor); err != nil {
			return err
		}
		if revision == end {
			break
		}
	}
	_, err := conn.readResponse()
	return err
}

func (conn *connection) readReplayProps() (svn.Props, error) {
	item, err := conn.reader.Decode()
	if err != nil {
		return nil, err
	}
	if !isCommand(item) || item.List[0].Word != "revprops" {
		return nil, malformed("invalid replay-range revprops")
	}
	return parseProps(item.List[1].List)
}

// Close closes the underlying socket or tunnel. Repeated calls are harmless.
func (session *Session) Close() error { return session.conn.Close() }

func reportRecurse(depth svn.Depth) bool { return depth == svn.DepthUnknown || depth > svn.DepthFiles }
