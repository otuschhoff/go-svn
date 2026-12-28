package svnproto

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	minLogRevPropsParams = 9
	logModeAllRevProps   = "all-revprops"
	wordTrue             = "true"
	wordFalse            = "false"
)

// Streaming commands terminate the item list even on a repository failure.
func (c *connection) done(err error) error {
	if e := c.writer.Encode(rasvn.Word(wireDone)); e != nil {
		return e
	}
	if err != nil {
		return c.failure(err)
	}
	return c.reply("w()", wireSuccess)
}

// libsvn_repos/rev_hunt.c and FSFS supply these diagnostics to serve.c.
// Resolve omitted endpoints only on failure; the session resolves normal reads.
func (c *connection) historyError(ctx context.Context, err error, start, end svn.Revnum, name string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, svn.ErrFSNoSuchRevision) {
		return c.missingRevision(ctx, err, start, end)
	}
	if errors.Is(err, svn.ErrUnsupportedFeature) {
		return svn.ErrUnsupportedFeature
	}
	if errors.Is(err, svn.ErrFSNotFound) {
		return c.notFoundHistoryError(ctx, err, start, end, name)
	}
	if !errors.Is(err, svn.ErrFSNotFile) {
		return err
	}
	rev, revErr := c.historyErrorRev(ctx, start, end)
	if revErr != nil {
		return revErr
	}
	full, e := c.fullPath(name)
	if e != nil {
		return e
	}
	return svn.NewError(svn.ErrFSNotFile, fmt.Sprintf("'%s' is not a file in revision %d", full, rev))
}

func (c *connection) historyErrorRev(ctx context.Context, start, end svn.Revnum) (svn.Revnum, error) {
	rev := max(start, end)
	if !start.IsValid() || !end.IsValid() {
		head, e := c.session.LatestRevision(ctx)
		if e != nil {
			return svn.InvalidRevnum, e
		}
		rev = max(rev, head)
	}
	return rev, nil
}

func (c *connection) notFoundHistoryError(ctx context.Context, err error, start, end svn.Revnum, name string) error {
	if detail, ok := errors.AsType[*svn.Error](err); ok && detail != nil && strings.HasPrefix(detail.Message, "File not found:") {
		return err
	}
	rev, revErr := c.historyErrorRev(ctx, start, end)
	if revErr != nil {
		return err
	}
	missingPath := name
	if detail, ok := errors.AsType[*svn.Error](err); ok && detail != nil && detail.Message != "" {
		missingPath = detail.Message
	}
	full := "/" + strings.TrimPrefix(missingPath, "/")
	if missingPath == "" && name != "" {
		if resolved, e := c.fullPath(name); e == nil {
			full = resolved
		}
	}
	return readError(svn.ErrFSNotFound, rev, full)
}

// missingRevision names the endpoint that Subversion checks first: log.c checks start before
// end; rev_hunt.c checks the older revision first for deleted-rev, but the youngest first for
// file-revs.
func (c *connection) missingRevision(ctx context.Context, err error, start, end svn.Revnum) error {
	rev := max(start, end)
	if start.IsValid() && start < end {
		head, e := c.session.LatestRevision(ctx)
		if e != nil {
			return e
		}
		if start > head {
			rev = start
		}
	}
	return readError(err, rev, "")
}

func stringsFrom(ctx context.Context, items []rasvn.Item, paths bool) ([]string, error) {
	result := make([]string, len(items))
	for i, item := range items {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if item.Kind != rasvn.StringKind {
			return nil, svn.ErrRASvnMalformedData
		}
		value := string(item.String)
		if paths {
			var err error
			value, err = readName(value)
			if err != nil {
				return nil, err
			}
		}
		result[i] = value
	}
	return result, nil
}

// serve.c: log_cmd. Omitted, all and empty revprops are distinct requests.
func parseLog(ctx context.Context, params []rasvn.Item) (ra.LogOptions, error) {
	var o ra.LogOptions
	var paths, revPropItems []rasvn.Item
	var limit uint64
	var mode string
	err := rasvn.ParseTuple(params, "l(?r)(?r)bb?nbwl", &paths, &o.Start, &o.End, &o.DiscoverChangedPaths, &o.StrictNodeHistory, &limit, &o.IncludeMerged, &mode, &revPropItems)
	if err != nil {
		return o, err
	}
	// serve.c:log_cmd maps limit > INT_MAX (including UnspecifiedNumber and
	// legacy clients sending UINT32_MAX) to 0 (unlimited).
	if limit <= math.MaxInt32 {
		o.Limit = int(limit)
	}
	o.Paths, err = stringsFrom(ctx, paths, true)
	if err != nil {
		return o, err
	}
	switch mode {
	case "":
		o.RevProps = []string{props.Author, props.Date, props.Log}
	case logModeAllRevProps:
	case wireRevProps:
		if len(params) < minLogRevPropsParams {
			return o, svn.ErrRASvnMalformedData
		}
		o.RevProps, err = stringsFrom(ctx, revPropItems, false)
	default:
		return o, svn.ErrRASvnMalformedData
	}
	return o, err
}

func boolean(b bool) rasvn.Item {
	if b {
		return rasvn.Word(wordTrue)
	}
	return rasvn.Word(wordFalse)
}

func optionalValue(value []byte) rasvn.Item {
	if value == nil {
		return rasvn.List()
	}
	return rasvn.List(rasvn.String(value))
}

func extraLogPropItems(revProps svn.Props) []rasvn.Item {
	if len(revProps) == 0 {
		return nil
	}
	var keyStack [stackPropNameSlots]string
	keys := keyStack[:0]
	for name := range revProps {
		if name == props.Author || name == props.Date || name == props.Log {
			continue
		}
		if len(keys) == cap(keys) && len(keys) == len(keyStack) {
			grown := make([]string, len(keys), len(revProps))
			copy(grown, keys)
			keys = grown
		}
		keys = append(keys, name)
	}
	if len(keys) == 0 {
		return nil
	}
	slices.Sort(keys)
	items := make([]rasvn.Item, 0, len(keys))
	for _, name := range keys {
		items = append(items, rasvn.List(str(name), rasvn.String(revProps[name])))
	}
	return items
}

func logActionWord(action svn.LogChangeAction) rasvn.Item {
	switch action {
	case svn.LogAdded:
		return rasvn.Word("A")
	case svn.LogDeleted:
		return rasvn.Word("D")
	case svn.LogModified:
		return rasvn.Word("M")
	case svn.LogReplaced:
		return rasvn.Word("R")
	default:
		return rasvn.Word(string(action))
	}
}

// serve.c: path_change_receiver, revision_receiver. ralocal emits balanced
// invalid-revision markers for the end of each nested merge.
func (c *connection) log(ctx context.Context, params []rasvn.Item) error {
	o, err := parseLog(ctx, params)
	if err != nil {
		return err
	}
	if err = c.trivialAuthRequest(); err != nil {
		return err
	}
	err = c.session.Log(ctx, o, func(entry *svn.LogEntry) error {
		if entry == nil {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		changes := make([]rasvn.Item, 0, len(entry.ChangedPaths))
		for _, ch := range entry.ChangedPaths {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			from := rasvn.List()
			if ch.CopyfromPath != "" && ch.CopyfromRev.IsValid() {
				from = rasvn.List(str(ch.CopyfromPath), rasvn.Number(uint64(ch.CopyfromRev))) //nolint:gosec // Validated non-negative by CopyfromRev.IsValid().
			}
			flags := rasvn.List(str(ch.NodeKind.String()), boolean(ch.TextModified == svn.TristateTrue), boolean(ch.PropsModified == svn.TristateTrue))
			changes = append(changes, rasvn.List(str(ch.Path), logActionWord(ch.Action), from, flags))
		}
		revProps := entry.RevProps
		author, date, msg := revProps[props.Author], revProps[props.Date], revProps[props.Log]
		extra := extraLogPropItems(revProps)
		return c.writer.Encode(rasvn.List(rasvn.List(changes...), rasvn.Number(uint64(max(entry.Revision, 0))),
			optionalValue(author), optionalValue(date), optionalValue(msg), boolean(entry.HasChildren), boolean(!entry.Revision.IsValid()),
			rasvn.Number(uint64(len(extra))), rasvn.List(extra...), boolean(entry.SubtractiveMerge)))
	})
	return c.done(c.historyError(ctx, err, o.Start, o.End, ""))
}

// Only location queries use rev_hunt.c's explicit unreadable-path message.
func (c *connection) locationDone(ctx context.Context, err error, rev svn.Revnum) error {
	if errors.Is(err, svn.ErrAuthzUnreadable) {
		return c.done(svn.NewError(svn.ErrAuthzUnreadable, "Unreadable path encountered; access denied"))
	}
	return c.done(c.historyError(ctx, err, rev, rev, ""))
}

func parseRevisions(ctx context.Context, items []rasvn.Item) ([]svn.Revnum, error) {
	revs := make([]svn.Revnum, len(items))
	for i, item := range items {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if item.Kind != rasvn.NumberKind || item.Number > math.MaxInt64 {
			return nil, svn.ErrRASvnMalformedData
		}
		revs[i] = svn.Revnum(item.Number)
	}
	return revs, nil
}

// serve.c: get_locations.
func (c *connection) getLocations(ctx context.Context, params []rasvn.Item) error {
	var name string
	var peg svn.Revnum
	var items []rasvn.Item
	if err := rasvn.ParseTuple(params, "crl", &name, &peg, &items); err != nil {
		return err
	}
	name, err := readName(name)
	if err != nil {
		return err
	}
	revs, err := parseRevisions(ctx, items)
	if err != nil {
		return err
	}
	if err = c.trivialAuthRequest(); err != nil {
		return err
	}
	locations, err := c.session.GetLocations(ctx, name, peg, revs)
	if err == nil {
		for _, rev := range slices.Sorted(maps.Keys(locations)) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
				break
			}
			if e := c.writer.WriteTuple("rc", rev, locations[rev]); e != nil {
				return e
			}
		}
	}
	// svn_repos_trace_node_locations checks younger revisions in descending order.
	if err != nil && len(revs) > 0 {
		peg = max(peg, slices.Max(revs))
	}
	return c.locationDone(ctx, err, peg)
}

// serve.c: get_location_segments, gls_receiver.
func (c *connection) getLocationSegments(ctx context.Context, params []rasvn.Item) error {
	var name string
	var peg, start, end svn.Revnum
	if err := rasvn.ParseTuple(params, "c(?r)(?r)(?r)", &name, &peg, &start, &end); err != nil {
		return err
	}
	name, err := readName(name)
	if err != nil {
		return err
	}
	if err = c.trivialAuthRequest(); err != nil {
		return err
	}
	if !start.IsValid() || !peg.IsValid() {
		head, headErr := c.session.LatestRevision(ctx)
		if headErr != nil {
			return c.done(headErr)
		}
		if !start.IsValid() {
			start = head
		}
		if !peg.IsValid() {
			peg = head
		}
	}
	if end > start {
		return c.done(svn.NewError(svn.ErrFSNoSuchRevision, "Get-location-segments end revision must not be younger than start revision"))
	}
	if start > peg {
		return c.done(svn.NewError(svn.ErrFSNoSuchRevision, "Get-location-segments start revision must not be younger than peg revision"))
	}
	full, err := c.fullPath(name)
	if err != nil {
		return err
	}
	err = c.session.GetLocationSegments(ctx, name, peg, start, max(end, 0), func(segment ra.LocationSegment) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if segment.Path == "" && full != "/" {
			return c.writer.WriteTuple("rr()", segment.RangeStart, segment.RangeEnd)
		}
		return c.writer.WriteTuple("rr(c)", segment.RangeStart, segment.RangeEnd, segment.Path)
	})
	return c.locationDone(ctx, err, peg)
}

// serve.c: get_file_revs, file_rev_handler, svndiff_handler.
func (c *connection) getFileRevs(ctx context.Context, params []rasvn.Item) error {
	var name string
	var start, end svn.Revnum
	var merged bool
	if err := rasvn.ParseTuple(params, "c(?r)(?r)?b", &name, &start, &end, &merged); err != nil {
		return err
	}
	name, err := readName(name)
	if err != nil {
		return err
	}
	if err = c.trivialAuthRequest(); err != nil {
		return err
	}
	err = c.session.GetFileRevs(ctx, name, start, end, merged, c.fileRev)
	if errors.Is(err, svn.ErrAssertionFail) {
		// D14: ralocal's empty forward mainline means the first path was unreadable.
		err = svn.ErrAuthzUnreadable
	}
	return c.done(c.historyError(ctx, err, max(start, end), min(start, end), name))
}

type deltaChunks struct{ writer *rasvn.Writer }

func (w deltaChunks) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := w.writer.Encode(rasvn.String(p)); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *connection) fileRev(ctx context.Context, rev ra.FileRevision) error {
	if closer, ok := rev.Delta.(io.Closer); ok {
		defer func() { _ = closer.Close() }()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var diffKeyStack [stackPropNameSlots]string
	diffKeys := diffKeyStack[:0]
	if len(rev.PropDiffs) > len(diffKeyStack) {
		diffKeys = make([]string, 0, len(rev.PropDiffs))
	}
	for name := range rev.PropDiffs {
		diffKeys = append(diffKeys, name)
	}
	slices.Sort(diffKeys)
	diffs := make([]rasvn.Item, 0, len(diffKeys))
	for _, name := range diffKeys {
		if err := ctx.Err(); err != nil {
			return err
		}
		diffs = append(diffs, rasvn.List(str(name), optionalValue(rev.PropDiffs[name])))
	}
	if err := c.writer.WriteTuple("crllb", rev.Path, rev.Revision, propItems(rev.RevProps), diffs, rev.Merged); err != nil {
		return err
	}
	if rev.Delta != nil {
		if err := c.sendDelta(ctx, rev.Delta); err != nil {
			return err
		}
	}
	return c.writer.Encode(rasvn.String(nil))
}

func (c *connection) sendDelta(ctx context.Context, windows delta.WindowReader) error {
	encoder := delta.NewSvndiffWriter(deltaChunks{c.writer}, c.svndiff, c.compression)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		window, err := windows.NextWindow()
		if errors.Is(err, io.EOF) && !errors.Is(err, svn.ErrFSCorrupt) {
			return encoder.Close()
		}
		if err != nil {
			return err
		}
		if err = encoder.Window(window); err != nil {
			return err
		}
	}
}

// serve.c: get_deleted_rev.
func (c *connection) getDeletedRev(ctx context.Context, params []rasvn.Item) error {
	var name string
	var peg, end svn.Revnum
	if err := rasvn.ParseTuple(params, "crr", &name, &peg, &end); err != nil {
		return err
	}
	name, err := readName(name)
	if err != nil {
		return err
	}
	if err = c.trivialAuthRequest(); err != nil {
		return err
	}
	rev, err := c.session.GetDeletedRev(ctx, name, peg, end)
	if err != nil {
		return c.failure(c.historyError(ctx, err, min(peg, end), max(peg, end), ""))
	}
	if !rev.IsValid() {
		full, err := c.fullPath(name)
		if err != nil {
			return err
		}
		return c.failure(svn.NewError(svn.ErrEntryMissingRevision, fmt.Sprintf("svn protocol command 'get-deleted-rev': path '%s' was not deleted in r%d-%d; NOTE: newer clients handle this case and do not report it as an error", full, peg, end)))
	}
	return c.reply("w(r)", wireSuccess, rev)
}
