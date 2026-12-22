package svnproto

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
)

// Streaming commands terminate the item list even on a repository failure.
func (c *connection) done(err error) error {
	if e := c.writer.Encode(rasvn.Word("done")); e != nil {
		return errctx.Wrap("end response stream", e)
	}
	if err != nil {
		return c.failure(err)
	}
	return c.reply("w()", "success")
}

// libsvn_repos/rev_hunt.c and FSFS supply these diagnostics to serve.c.
// Resolve omitted endpoints only on failure; the session resolves normal reads.
func (c *connection) historyError(ctx context.Context, err error, start, end svn.Revnum, name string) error {
	if err == nil {
		return nil
	}
	rev := max(start, end)
	if errors.Is(err, svn.ErrFSNoSuchRevision) {
		// log.c checks start before end; rev_hunt.c checks the older revision
		// first for deleted-rev, but the youngest first for file-revs.
		if !start.IsValid() || start >= end {
			return readError(err, rev, "")
		}
		head, e := c.session.LatestRevision(ctx)
		if e != nil {
			return errctx.Wrap("check history start revision", e)
		}
		if start > head {
			rev = start
		}
		return readError(err, rev, "")
	}
	// FSFS nodeAt already formats the failing path and revision.
	if !errors.Is(err, svn.ErrFSNotFile) {
		return err
	}
	if !start.IsValid() || !end.IsValid() {
		head, e := c.session.LatestRevision(ctx)
		if e != nil {
			return errctx.Wrap("resolve file history revision", e)
		}
		rev = max(rev, head)
	}
	full, e := c.fullPath(name)
	if e != nil {
		return e
	}
	return &svn.Error{Code: svn.ErrFSNotFile, Message: fmt.Sprintf("'%s' is not a file in revision %d", full, rev)}
}

func stringsFrom(items []rasvn.Item, paths bool) ([]string, error) {
	result := make([]string, len(items))
	for i, item := range items {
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
func parseLog(params []rasvn.Item) (ra.LogOptions, error) {
	var o ra.LogOptions
	var paths, props []rasvn.Item
	var limit uint64
	var mode string
	err := rasvn.ParseTuple(params, "l(?r)(?r)bb?nbwl", &paths, &o.Start, &o.End, &o.DiscoverChangedPaths, &o.StrictNodeHistory, &limit, &o.IncludeMerged, &mode, &props)
	if err != nil {
		return o, errctx.Wrap("parse log request", err)
	}
	if limit <= math.MaxInt32 {
		o.Limit = int(limit)
	}
	o.Paths, err = stringsFrom(paths, true)
	if err != nil {
		return o, err
	}
	switch mode {
	case "":
		o.RevProps = []string{"svn:author", "svn:date", "svn:log"}
	case "all-revprops":
	case "revprops":
		if len(params) < 9 {
			return o, svn.ErrRASvnMalformedData
		}
		o.RevProps, err = stringsFrom(props, false)
	default:
		return o, svn.ErrRASvnMalformedData
	}
	return o, err
}

func boolean(b bool) rasvn.Item { return rasvn.Word(strconv.FormatBool(b)) }

func optionalValue(value []byte) rasvn.Item {
	if value == nil {
		return rasvn.List()
	}
	return rasvn.List(rasvn.String(value))
}

// serve.c: path_change_receiver, revision_receiver. ralocal emits balanced
// invalid-revision markers for the end of each nested merge.
func (c *connection) log(ctx context.Context, params []rasvn.Item) error {
	o, err := parseLog(params)
	if err != nil {
		return err
	}
	if err = c.trivialAuthRequest(); err != nil {
		return err
	}
	err = c.session.Log(ctx, o, func(entry *svn.LogEntry) error {
		var changes []rasvn.Item
		for _, ch := range entry.ChangedPaths {
			from := rasvn.List()
			if ch.CopyfromPath != "" {
				from = rasvn.List(str(ch.CopyfromPath), wireNumber(int64(ch.CopyfromRev)))
			}
			flags := rasvn.List(str(ch.NodeKind.String()), boolean(ch.TextModified == svn.TristateTrue), boolean(ch.PropsModified == svn.TristateTrue))
			changes = append(changes, rasvn.List(str(ch.Path), rasvn.Word(string(ch.Action)), from, flags))
		}
		props := entry.RevProps
		author, date, msg := props["svn:author"], props["svn:date"], props["svn:log"]
		delete(props, "svn:author")
		delete(props, "svn:date")
		delete(props, "svn:log")
		return c.writer.Encode(rasvn.List(rasvn.List(changes...), rasvn.Number(uint64(max(entry.Revision, 0))),
			optionalValue(author), optionalValue(date), optionalValue(msg), boolean(entry.HasChildren), boolean(!entry.Revision.IsValid()),
			rasvn.Number(uint64(len(props))), rasvn.List(propItems(props)...), boolean(entry.SubtractiveMerge)))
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

// serve.c: get_locations.
func (c *connection) getLocations(ctx context.Context, params []rasvn.Item) error {
	var name string
	var peg svn.Revnum
	var items []rasvn.Item
	if err := rasvn.ParseTuple(params, "crl", &name, &peg, &items); err != nil {
		return errctx.Wrap("parse get-locations", err)
	}
	name, err := readName(name)
	if err != nil {
		return err
	}
	revs := make([]svn.Revnum, len(items))
	for i, item := range items {
		if item.Kind != rasvn.NumberKind || item.Number > math.MaxInt64 {
			return svn.ErrRASvnMalformedData
		}
		revs[i] = svn.Revnum(item.Number)
	}
	if err = c.trivialAuthRequest(); err != nil {
		return err
	}
	locations, err := c.session.GetLocations(ctx, name, peg, revs)
	if err != nil {
		// svn_repos_trace_node_locations checks younger revisions in descending order.
		for _, rev := range revs {
			peg = max(peg, rev)
		}
		return c.locationDone(ctx, err, peg)
	}
	for rev, path := range locations {
		if e := c.writer.WriteTuple("rc", rev, path); e != nil {
			return errctx.Wrap("write location", e)
		}
	}
	return c.done(nil)
}

// serve.c: get_location_segments, gls_receiver.
func (c *connection) getLocationSegments(ctx context.Context, params []rasvn.Item) error {
	var name string
	var peg, start, end svn.Revnum
	if err := rasvn.ParseTuple(params, "c(?r)(?r)(?r)", &name, &peg, &start, &end); err != nil {
		return errctx.Wrap("parse get-location-segments", err)
	}
	name, err := readName(name)
	if err != nil {
		return err
	}
	if err = c.trivialAuthRequest(); err != nil {
		return err
	}
	peg, start, err = c.segmentRevisions(ctx, peg, start)
	if err != nil {
		return c.done(err)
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
		if segment.Path == "" && full != "/" {
			return c.writer.WriteTuple("rr()", segment.RangeStart, segment.RangeEnd)
		}
		return c.writer.WriteTuple("rr(c)", segment.RangeStart, segment.RangeEnd, segment.Path)
	})
	return c.locationDone(ctx, err, peg)
}

func (c *connection) segmentRevisions(ctx context.Context, peg, start svn.Revnum) (svn.Revnum, svn.Revnum, error) {
	if !start.IsValid() || !peg.IsValid() {
		head, err := c.session.LatestRevision(ctx)
		if err != nil {
			return peg, start, errctx.Wrap("resolve location segment revisions", err)
		}
		if !start.IsValid() {
			start = head
		}
		if !peg.IsValid() {
			peg = head
		}
	}
	return peg, start, nil
}

// serve.c: get_file_revs, file_rev_handler, svndiff_handler.
func (c *connection) getFileRevs(ctx context.Context, params []rasvn.Item) error {
	var name string
	var start, end svn.Revnum
	var merged bool
	if err := rasvn.ParseTuple(params, "c(?r)(?r)?b", &name, &start, &end, &merged); err != nil {
		return errctx.Wrap("parse get-file-revs", err)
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
		return 0, errctx.Wrap("write svndiff chunk", err)
	}
	return len(p), nil
}

func (c *connection) fileRev(ctx context.Context, rev ra.FileRevision) error {
	var diffs []rasvn.Item
	for name, value := range rev.PropDiffs {
		diffs = append(diffs, rasvn.List(str(name), optionalValue(value)))
	}
	if err := c.writer.WriteTuple("crllb", rev.Path, rev.Revision, propItems(rev.RevProps), diffs, rev.Merged); err != nil {
		return errctx.Wrap("write file revision", err)
	}
	if rev.Delta != nil {
		if err := c.fileDelta(ctx, rev.Delta); err != nil {
			return err
		}
	}
	return errctx.Wrap("end file revision", c.writer.Encode(rasvn.String(nil)))
}

func (c *connection) fileDelta(ctx context.Context, reader delta.WindowReader) error {
	encoder := delta.NewSvndiffWriter(deltaChunks{c.writer}, c.svndiff, c.compression)
	for {
		if err := ctx.Err(); err != nil {
			return errctx.Wrap("stream file delta", err)
		}
		window, err := reader.NextWindow()
		if errors.Is(err, io.EOF) && !errors.Is(err, svn.ErrFSCorrupt) {
			break
		}
		if err != nil {
			return errctx.Wrap("read file delta window", err)
		}
		if err = encoder.Window(window); err != nil {
			return errctx.Wrap("write file delta window", err)
		}
	}
	return errctx.Wrap("finish file delta", encoder.Close())
}

// serve.c: get_deleted_rev.
func (c *connection) getDeletedRev(ctx context.Context, params []rasvn.Item) error {
	var name string
	var peg, end svn.Revnum
	if err := rasvn.ParseTuple(params, "crr", &name, &peg, &end); err != nil {
		return errctx.Wrap("parse get-deleted-rev", err)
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
	return c.reply("w(r)", "success", rev)
}
