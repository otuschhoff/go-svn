package dav

import (
	"bufio"
	"compress/zlib"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	reportUpdate           = "update-report"
	reportReplay           = "replay-report"
	reportDatedRev         = "dated-rev-report"
	reportDeletedRev       = "get-deleted-rev-report"
	reportLocations        = "get-locations"
	reportLocationSegments = "get-location-segments"
	reportMergeinfo        = "mergeinfo-report"
	reportInheritedProps   = "inherited-props-report"
	reportLocks            = "get-locks-report"
	reportLog              = "log-report"
	reportList             = "list-report"
	reportFileRevs         = "file-revs-report"

	reportElemPath           = "path"
	reportElemEntry          = "entry"
	reportElemMissing        = "missing"
	reportElemUpdateTarget   = "update-target"
	reportElemSrcPath        = "src-path"
	reportElemDstPath        = "dst-path"
	reportElemRecursive      = "recursive"
	reportElemDepth          = "depth"
	reportElemRevision       = "revision"
	reportElemPegRevision    = "peg-revision"
	reportElemStartRevision  = "start-revision"
	reportElemEndRevision    = "end-revision"
	reportElemTargetRevision = "target-revision"
	reportElemLowWaterMark   = "low-water-mark"
	reportElemSendDeltas     = "send-deltas"
	reportElemIncludePath    = "include-path"
	reportElemCreationDate   = "creationdate"

	reportValYes  = "yes"
	reportValNo   = "no"
	reportValTrue = "true"
	reportValZero = "0"
	reportValOne  = "1"

	resourceKindVCC    = "vcc"
	stackReportKeySlot = 16
)

func forEachSortedPropKey(m svn.Props, fn func(string) error) error {
	if len(m) == 0 {
		return nil
	}
	var keyStack [stackReportKeySlot]string
	keys := keyStack[:0]
	if len(m) > len(keyStack) {
		keys = make([]string, 0, len(m))
	}
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if err := fn(k); err != nil {
			return err
		}
	}
	return nil
}

type report struct {
	XMLName xml.Name
	SendAll string    `xml:"send-all,attr"`
	Depth   string    `xml:"depth,attr"`
	Items   []element `xml:",any"`
	values  map[string][]string
	revs    map[string]svn.Revnum
}

func (x *report) get(k string) string {
	if len(x.values[k]) > 0 {
		return x.values[k][0]
	}
	return ""
}
func (x *report) has(k string) bool { return len(x.values[k]) != 0 }
func (x *report) rev(k string) svn.Revnum {
	if n, ok := x.revs[k]; ok {
		return n
	}
	return -1
}

// mod_dontdothat.c:195-292,335-375,441-549. Only recursive=no exempts
// an update; depth does not. Replay checks the request URI instead.
func (q *request) blocked(x *report) bool {
	switch x.XMLName.Local {
	case reportReplay:
		return q.name == ""
	case reportUpdate:
		denied := false
		for _, item := range x.Items {
			value := strings.TrimSpace(item.Text)
			switch item.XMLName.Local {
			case reportElemRecursive:
				if value == reportValNo {
					return false
				}
			case reportElemSrcPath, reportElemDstPath:
				p, err := q.relative(value)
				a, e := parseResource(p, "", q.youngest)
				if err != nil || e != nil || a.name == "" {
					denied = true
				}
			}
		}
		return denied
	}
	return false
}

func (q *request) report() error {
	if err := q.ensureReportTargetExists(); err != nil {
		return err
	}
	x, err := q.parseReportBody()
	if err != nil {
		return err
	}
	name := x.XMLName.Local
	if err := q.validateReportArgs(name, x); err != nil {
		return err
	}
	b := acquireReportWriter(q)
	defer releaseReportWriter(b)
	switch name {
	case reportReplay:
		if e := q.replay(b, x); e != nil {
			return e
		}
	case reportUpdate:
		if e := q.update(b, x); e != nil {
			return e
		}
	default:
		if err := q.writeHistoryReport(b, name, x); err != nil {
			return err
		}
	}
	return b.Flush()
}

func (q *request) ensureReportTargetExists() error {
	if q.kind != "" && q.kind != specialStubRvr && q.kind != specialStubBC && q.kind != specialStubVer {
		return nil
	}
	k, err := q.resourceKind()
	if err != nil {
		return err
	}
	if k == svn.NodeNone {
		return httpError(http.StatusNotFound)
	}
	return nil
}

func (q *request) parseReportBody() (*report, error) {
	x := &report{values: map[string][]string{}, revs: map[string]svn.Revnum{}}
	if err := q.decode(x); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return nil, err
		}
		if q.denyRecursiveRoot {
			return nil, httpError(http.StatusForbidden)
		}
		return nil, svn.ErrIncorrectParams
	}
	if q.denyRecursiveRoot && q.blocked(x) {
		return nil, httpError(http.StatusForbidden)
	}
	if x.XMLName.Space != davxml.SVN {
		return nil, svn.ErrIncorrectParams
	}
	for i := range x.Items {
		if err := q.ctx.Err(); err != nil {
			return nil, err
		}
		if err := parseReportItem(x, &x.Items[i]); err != nil {
			return nil, err
		}
	}
	return x, nil
}

func parseReportItem(x *report, item *element) error {
	k := item.XMLName.Local
	if item.XMLName == (xml.Name{Space: davxml.DAV, Local: reportElemCreationDate}) {
		x.values[k] = append(x.values[k], item.Text)
		return nil
	}
	if item.XMLName.Space != davxml.SVN || k == reportElemCreationDate {
		return nil
	}
	v := item.Text
	switch k {
	case reportElemPath, reportElemEntry, reportElemMissing, reportElemUpdateTarget:
		if !valid(v) {
			return svn.ErrIncorrectParams
		}
	case reportElemLowWaterMark, reportElemRevision, reportElemPegRevision, reportElemStartRevision, reportElemEndRevision, reportElemTargetRevision:
		trimmed := strings.TrimSpace(v)
		// reports/{get-location-segments,mergeinfo}.c accept SVN_INVALID_REVNUM.
		if trimmed == "-1" && (x.XMLName.Local == reportLocationSegments || x.XMLName.Local == reportMergeinfo && k == reportElemRevision) {
			break
		}
		n, err := revision(trimmed)
		if err != nil {
			return err
		}
		x.revs[k] = n
	}
	x.values[k] = append(x.values[k], v)
	return nil
}

func (q *request) validateReportArgs(name string, x *report) error {
	switch name {
	case reportUpdate:
		if q.kind != resourceKindMe && q.kind != resourceKindVCC {
			return davError{http.StatusConflict, "This report can only be run against a VCC or root-stub URI"}
		}
		if !x.has(reportElemSrcPath) {
			return davError{http.StatusBadRequest, "The request did not contain the '<src-path>' element.\nThis may indicate that your client is too old"}
		}
	case reportLocations, reportDeletedRev, reportLocationSegments, reportFileRevs:
		missingPeg := (name == reportLocations || name == reportDeletedRev) && !x.has(reportElemPegRevision)
		missingEnd := name == reportDeletedRev && !x.has(reportElemEndRevision)
		if !x.has(reportElemPath) || missingPeg || missingEnd {
			return davError{http.StatusBadRequest, "Not all parameters passed"}
		}
	case reportList:
		if !x.has(reportElemPath) {
			return davError{http.StatusBadRequest, "Request was missing the path argument"}
		}
	}
	return nil
}

// historyReportHandler maps each supported history REPORT name to its handler
// in a single source of truth so writeHistoryReport validates before Reparent
// or writing the XML envelope.
func historyReportHandler(name string) func(*request, *bufio.Writer, *report) error {
	switch name {
	case reportDatedRev:
		return (*request).datedRevReport
	case reportDeletedRev:
		return (*request).deletedRevReport
	case reportLocations:
		return (*request).locationsReport
	case reportLocationSegments:
		return (*request).locationSegmentsReport
	case reportMergeinfo:
		return (*request).mergeinfoReport
	case reportInheritedProps:
		return (*request).inheritedPropsReport
	case reportLocks:
		return (*request).locksReport
	case reportLog:
		return (*request).logReport
	case reportList:
		return (*request).list
	case reportFileRevs:
		return (*request).fileRevsReport
	default:
		return nil
	}
}

func (q *request) writeHistoryReport(b *bufio.Writer, name string, x *report) error {
	// Validate the report tag before Reparent or writing the XML envelope: an
	// unknown element name larger than b's 32 KiB buffer would otherwise flush
	// 200 OK + arbitrary tag bytes before returning ErrUnsupportedFeature.
	handler := historyReportHandler(name)
	if handler == nil {
		return svn.ErrUnsupportedFeature
	}
	if q.name != "" {
		if err := q.Reparent(q.ctx, q.URL()+"/"+uri(q.name)); err != nil {
			return err
		}
	}
	if name == reportLocations || name == reportLocationSegments {
		name += "-report"
	}
	if _, err := fmt.Fprintf(b, `%s<S:%s xmlns:S="`+davxml.SVN+`" xmlns:D="`+davxml.DAV+`">`+"\n", declaration, name); err != nil {
		return err
	}
	if err := handler(q, b, x); err != nil {
		return err
	}
	_, err := fmt.Fprintf(b, "</S:%s>\n", name)
	return err
}

func depth(s string) (svn.Depth, error) {
	if s == "" {
		return svn.DepthInfinity, nil
	}
	d, e := svn.ParseDepth(s)
	if e != nil {
		return d, svn.ErrIncorrectParams
	}
	return d, nil
}

// mod_dav_svn/reports/dated-rev.c:64-85: scans DAV:creationdate children via
// svn_time_from_cstring (ignoring invalid elements while retaining the last
// valid timestamp) and returns 400 Bad Request if none parsed cleanly.
func (q *request) datedRevReport(b *bufio.Writer, x *report) error {
	var t time.Time
	var found bool
	for _, raw := range x.values[reportElemCreationDate] {
		if parsed, err := svn.ParseDate(strings.TrimSpace(raw)); err == nil {
			t, found = parsed, true
		}
	}
	if !found {
		return svn.ErrIncorrectParams
	}
	n, err := q.DatedRevision(q.ctx, t)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(b, "<D:version-name>%d</D:version-name>", n)
	return err
}

func (q *request) deletedRevReport(b *bufio.Writer, x *report) error {
	n, err := q.GetDeletedRev(q.ctx, x.get(reportElemPath), x.rev(reportElemPegRevision), x.rev(reportElemEndRevision))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(b, "<D:version-name>%d</D:version-name>", n)
	return err
}

func (q *request) locationsReport(b *bufio.Writer, x *report) error {
	p := x.get(reportElemPath)
	peg := x.rev(reportElemPegRevision)
	revs := make([]svn.Revnum, 0, len(x.values["location-revision"]))
	for _, s := range x.values["location-revision"] {
		n, err := revision(s)
		if err != nil {
			return err
		}
		revs = append(revs, n)
	}
	m, err := q.GetLocations(q.ctx, p, peg, revs)
	if err != nil {
		if code, _ := svn.ErrorCode(err); code == svn.ErrFSNotFound && len(revs) > 0 {
			return svn.NewError(code, fmt.Sprintf("File not found: revision %d, path '%s'", max(peg, slices.Max(revs)), path.Join("/", q.name, p)))
		}
		return err
	}
	for _, r := range slices.Sorted(maps.Keys(m)) {
		if ctxErr := q.ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if _, writeErr := fmt.Fprintf(b, `<S:location rev="%d" path="%s"/>`, r, escape(m[r])); writeErr != nil {
			return writeErr
		}
	}
	return nil
}

func (q *request) locationSegmentsReport(b *bufio.Writer, x *report) error {
	p := x.get(reportElemPath)
	return q.GetLocationSegments(q.ctx, p, x.rev(reportElemPegRevision), x.rev(reportElemStartRevision), x.rev(reportElemEndRevision), func(s ra.LocationSegment) error {
		if ctxErr := q.ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if _, writeErr := b.WriteString("<S:location-segment"); writeErr != nil {
			return writeErr
		}
		if s.Path != "" || p == "" && q.name == "" {
			if _, writeErr := fmt.Fprintf(b, ` path="%s"`, escape(strings.TrimPrefix(s.Path, "/"))); writeErr != nil {
				return writeErr
			}
		}
		_, writeErr := fmt.Fprintf(b, ` range-start="%d" range-end="%d"/>`, s.RangeStart, s.RangeEnd)
		return writeErr
	})
}

func parseMergeinfoInheritance(raw string) mergeinfo.Inheritance {
	switch raw {
	case "inherited":
		return mergeinfo.InheritanceInherited
	case "nearest-ancestor":
		return mergeinfo.InheritanceNearestAncestor
	default:
		return mergeinfo.InheritanceExplicit
	}
}

func (q *request) mergeinfoReport(b *bufio.Writer, x *report) error {
	inherit := parseMergeinfoInheritance(x.get("inherit"))
	m, err := q.GetMergeinfo(q.ctx, x.values[reportElemPath], x.rev(reportElemRevision), inherit, x.get("include-descendants") == reportValYes)
	if err != nil {
		return err
	}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if ctxErr := q.ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if _, writeErr := fmt.Fprintf(b, "<S:mergeinfo-item><S:mergeinfo-path>%s</S:mergeinfo-path><S:mergeinfo-info>%s</S:mergeinfo-info></S:mergeinfo-item>", escape(k), escape(mergeinfo.String(m[k]))); writeErr != nil {
			return writeErr
		}
	}
	return nil
}

func (q *request) inheritedPropsReport(b *bufio.Writer, x *report) error {
	items, err := q.GetInheritedProps(q.ctx, x.get(reportElemPath), x.rev(reportElemRevision))
	if err != nil {
		return err
	}
	for _, item := range items {
		if ctxErr := q.ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if _, writeErr := fmt.Fprintf(b, "<S:iprop-item><S:iprop-path>%s</S:iprop-path>", escape(item.Path)); writeErr != nil {
			return writeErr
		}
		if err := forEachSortedPropKey(item.Props, func(k string) error {
			a, v := encoded(item.Props[k], "")
			_, writeErr := fmt.Fprintf(b, "<S:iprop-propname>%s</S:iprop-propname><S:iprop-propval%s>%s</S:iprop-propval>", escape(k), a, v)
			return writeErr
		}); err != nil {
			return err
		}
		if _, writeErr := b.WriteString("</S:iprop-item>"); writeErr != nil {
			return writeErr
		}
	}
	return nil
}

func (q *request) locksReport(b *bufio.Writer, x *report) error {
	d, err := depth(x.Depth)
	if err != nil {
		return err
	}
	locks, err := q.GetLocks(q.ctx, "", d)
	if err != nil {
		return err
	}
	for _, k := range slices.Sorted(maps.Keys(locks)) {
		if ctxErr := q.ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if writeErr := writeReportLock(b, locks[k]); writeErr != nil {
			return writeErr
		}
	}
	return nil
}

func writeReportLock(b *bufio.Writer, l *svn.Lock) error {
	if l == nil {
		return nil
	}
	if _, err := fmt.Fprintf(b, "<S:lock><S:path>%s</S:path><S:token>%s</S:token><S:creationdate>%s</S:creationdate>", escape(l.Path), escape(l.Token), svn.FormatDate(l.CreationDate)); err != nil {
		return err
	}
	if !l.ExpirationDate.IsZero() {
		if _, err := fmt.Fprintf(b, "<S:expirationdate>%s</S:expirationdate>", svn.FormatDate(l.ExpirationDate)); err != nil {
			return err
		}
	}
	for _, field := range [2]struct{ tag, val string }{{"owner", l.Owner}, {"comment", l.Comment}} {
		if field.val != "" {
			a, val := encoded([]byte(field.val), "")
			if _, err := fmt.Fprintf(b, "<S:%s%s>%s</S:%s>", field.tag, a, val, field.tag); err != nil {
				return err
			}
		}
	}
	_, err := b.WriteString("</S:lock>")
	return err
}

func (q *request) fileRevsReport(b *bufio.Writer, x *report) error {
	p := x.get(reportElemPath)
	start, end := x.rev(reportElemStartRevision), x.rev(reportElemEndRevision)
	err := q.GetFileRevs(q.ctx, p, start, end, x.has("include-merged-revisions"), func(_ context.Context, f ra.FileRevision) error {
		return q.writeFileRevision(b, f)
	})
	// libsvn_repos/rev_hunt.c:1136-1140,1519-1524.
	if code, _ := svn.ErrorCode(err); code == svn.ErrFSNotFile {
		if !end.IsValid() {
			end = q.youngest
		}
		return svn.NewError(code, fmt.Sprintf("'%s' is not a file in revision %d", path.Join("/", q.name, p), max(start, end)))
	}
	return err
}

func (q *request) writeFileRevision(b *bufio.Writer, f ra.FileRevision) error {
	if closer, ok := f.Delta.(io.Closer); ok {
		defer func() { _ = closer.Close() }()
	}
	if err := q.ctx.Err(); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(b, `<S:file-rev path="%s" rev="%d">`, escape(f.Path), f.Revision); err != nil {
		return err
	}
	if err := forEachSortedPropKey(f.RevProps, func(k string) error {
		return prop(b, "rev-prop", k, f.RevProps[k])
	}); err != nil {
		return err
	}
	if err := forEachSortedPropKey(f.PropDiffs, func(k string) error {
		return prop(b, "set-prop", k, f.PropDiffs[k])
	}); err != nil {
		return err
	}
	if f.Merged {
		if _, err := b.WriteString("<S:merged-revision/>"); err != nil {
			return err
		}
	}
	if f.Delta != nil {
		if err := q.writeFileRevDelta(b, f.Delta); err != nil {
			return err
		}
	}
	_, err := b.WriteString("</S:file-rev>")
	return err
}

func (q *request) writeFileRevDelta(b *bufio.Writer, stream delta.WindowReader) error {
	if _, err := b.WriteString("<S:txdelta>"); err != nil {
		return err
	}
	enc := base64.NewEncoder(base64.StdEncoding, b)
	w := delta.NewSvndiffWriter(enc, q.diffVersion(), zlib.DefaultCompression)
	for {
		if err := q.ctx.Err(); err != nil {
			return err
		}
		win, err := stream.NextWindow()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if writeErr := w.Window(win); writeErr != nil {
			return writeErr
		}
	}
	if err := w.Close(); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	_, err := b.WriteString("</S:txdelta>")
	return err
}

func prop(b *bufio.Writer, tag, k string, value []byte) error {
	if value == nil && tag == "set-prop" {
		_, err := fmt.Fprintf(b, `<S:remove-prop name="%s"/>`, escape(k))
		return err
	}
	a, v := encoded(value, "")
	_, err := fmt.Fprintf(b, `<S:%s name="%s"%s>%s</S:%s>`, tag, escape(k), a, v, tag)
	return err
}

func logChangeActionTag(action svn.LogChangeAction) (string, bool) {
	switch action {
	case svn.LogAdded:
		return "added", true
	case svn.LogDeleted:
		return "deleted", true
	case svn.LogReplaced:
		return "replaced", true
	case svn.LogModified:
		return "modified", true
	default:
		return "", false
	}
}

func logRevPropTag(name string) string {
	switch name {
	case props.Author:
		return "D:creator-displayname"
	case props.Date:
		return "S:date"
	case props.Log:
		return "D:comment"
	default:
		return ""
	}
}

func (q *request) logReport(b *bufio.Writer, x *report) error {
	opts := ra.LogOptions{
		Start:                x.rev("start-revision"),
		End:                  x.rev("end-revision"),
		Paths:                x.values["path"],
		StrictNodeHistory:    x.has("strict-node-history"),
		IncludeMerged:        x.has("include-merged-revisions"),
		DiscoverChangedPaths: x.has("discover-changed-paths"),
		RevProps:             x.values["revprop"],
	}
	if opts.Paths == nil {
		opts.Paths = []string{""}
	}
	if x.has("limit") {
		n, e := strconv.Atoi(x.get("limit"))
		if e != nil || n < 0 {
			return svn.ErrIncorrectParams
		}
		opts.Limit = n
	}
	if x.has("no-revprops") {
		opts.RevProps = []string{}
	} else if !x.has("all-revprops") && opts.RevProps == nil {
		opts.RevProps = []string{props.Date, props.Author, props.Log}
	}
	return q.Log(q.ctx, opts, func(l *svn.LogEntry) error {
		return writeLogEntry(q.ctx, b, l)
	})
}

func writeLogEntry(ctx context.Context, b *bufio.Writer, l *svn.LogEntry) error {
	if l == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := b.WriteString("<S:log-item>"); err != nil {
		return err
	}
	for _, c := range l.ChangedPaths {
		if err := writeLogChangedPath(b, c); err != nil {
			return err
		}
	}
	// The -1 record closes a merged child list (reports/log.c:250).
	if _, err := fmt.Fprintf(b, "<D:version-name>%d</D:version-name>", l.Revision); err != nil {
		return err
	}
	if err := forEachSortedPropKey(l.RevProps, func(k string) error {
		return writeLogRevProp(b, k, l.RevProps[k])
	}); err != nil {
		return err
	}
	return writeLogEntryFooter(b, l)
}

func writeLogEntryFooter(b *bufio.Writer, l *svn.LogEntry) error {
	if l.HasChildren {
		if _, err := b.WriteString("<S:has-children/>"); err != nil {
			return err
		}
	}
	if l.SubtractiveMerge {
		if _, err := b.WriteString("<S:subtractive-merge/>"); err != nil {
			return err
		}
	}
	_, err := b.WriteString("</S:log-item>")
	return err
}

func writeLogChangedPath(b *bufio.Writer, c svn.ChangedPath) error {
	tag, ok := logChangeActionTag(c.Action)
	if !ok {
		return nil
	}
	if _, err := fmt.Fprintf(b, "<S:%s-path", tag); err != nil {
		return err
	}
	if c.CopyfromPath != "" {
		if _, err := fmt.Fprintf(b, ` copyfrom-path="%s" copyfrom-rev="%d"`, escape(c.CopyfromPath), c.CopyfromRev); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(b, ` node-kind="%s" text-mods="%s" prop-mods="%s">%s</S:%s-path>`, c.NodeKind, c.TextModified.String(), c.PropsModified.String(), escape(c.Path), tag)
	return err
}

func writeLogRevProp(b *bufio.Writer, name string, val []byte) error {
	tag := logRevPropTag(name)
	if tag == "" {
		return prop(b, "revprop", name, val)
	}
	a, s := encoded(val, "")
	_, err := fmt.Fprintf(b, "<%s%s>%s</%s>", tag, a, s, tag)
	return err
}

func listDirentField(propName string) svn.DirentFields {
	switch propName {
	case davxml.DAV + "resourcetype":
		return svn.DirentKind
	case davxml.DAV + "getcontentlength":
		return svn.DirentSize
	case davxml.DAVSVN + "deadprop-count":
		return svn.DirentHasProps
	case davxml.DAV + "version-name":
		return svn.DirentCreatedRev
	case davxml.DAV + "creationdate":
		return svn.DirentTime
	case davxml.DAV + "creator-displayname":
		return svn.DirentLastAuthor
	case davxml.DAV + "allprop":
		return svn.DirentAll
	default:
		return 0
	}
}

func (q *request) list(b *bufio.Writer, x *report) error {
	d, err := depth(x.get(reportElemDepth))
	if err != nil {
		return err
	}
	var fields svn.DirentFields
	for _, k := range x.values["prop"] {
		fields |= listDirentField(k)
	}
	patterns := x.values["pattern"]
	if x.has("no-patterns") {
		patterns = []string{}
	}
	// Cache raw svn:author per CreatedRev: direntRevProps trims LastAuthor, so
	// we still read RevProp to preserve exact wire bytes, but at most once per
	// distinct revision instead of once per listed entry.
	var authors map[svn.Revnum]string
	if fields&svn.DirentLastAuthor != 0 {
		authors = make(map[svn.Revnum]string)
	}
	return q.List(q.ctx, x.get(reportElemPath), x.rev(reportElemRevision), patterns, d, fields, func(p string, i *svn.Dirent) error {
		return q.writeListItem(b, fields, authors, p, i)
	})
}

func (q *request) writeListItem(b *bufio.Writer, fields svn.DirentFields, authors map[svn.Revnum]string, p string, i *svn.Dirent) error {
	if i == nil {
		return nil
	}
	if err := q.ctx.Err(); err != nil {
		return err
	}
	if err := writeListItemOpenTag(b, fields, i); err != nil {
		return err
	}
	if err := b.WriteByte('>'); err != nil {
		return err
	}
	if _, err := b.WriteString(escape(p)); err != nil {
		return err
	}
	if fields&svn.DirentLastAuthor != 0 && i.LastAuthor != "" {
		escapedAuthor, err := q.cachedListAuthor(authors, i.CreatedRev)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(b, "<D:creator-displayname>%s</D:creator-displayname>", escapedAuthor); err != nil {
			return err
		}
	}
	_, err := b.WriteString("</S:item>")
	return err
}

func (q *request) cachedListAuthor(authors map[svn.Revnum]string, rev svn.Revnum) (string, error) {
	if escapedAuthor, ok := authors[rev]; ok {
		return escapedAuthor, nil
	}
	rawAuthor, _, err := q.RevProp(q.ctx, rev, props.Author)
	if err != nil {
		return "", err
	}
	escapedAuthor := q.author(string(rawAuthor))
	if authors != nil {
		authors[rev] = escapedAuthor
	}
	return escapedAuthor, nil
}

func writeListItemOpenTag(b *bufio.Writer, fields svn.DirentFields, i *svn.Dirent) error {
	if i == nil {
		return nil
	}
	kind := "unknown"
	if fields&svn.DirentKind != 0 {
		kind = i.Kind.String()
	}
	if _, err := fmt.Fprintf(b, `<S:item node-kind="%s"`, kind); err != nil {
		return err
	}
	if fields&svn.DirentSize != 0 {
		if _, err := fmt.Fprintf(b, ` size="%d"`, i.Size); err != nil {
			return err
		}
	}
	if fields&svn.DirentHasProps != 0 {
		if _, err := fmt.Fprintf(b, ` has-props="%t"`, i.HasProps); err != nil {
			return err
		}
	}
	if fields&svn.DirentCreatedRev != 0 {
		if _, err := fmt.Fprintf(b, ` created-rev="%d"`, i.CreatedRev); err != nil {
			return err
		}
	}
	if fields&svn.DirentTime != 0 {
		if _, err := fmt.Fprintf(b, ` date="%s"`, svn.FormatDate(i.Time)); err != nil {
			return err
		}
	}
	return nil
}
