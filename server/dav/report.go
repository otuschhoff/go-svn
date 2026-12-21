package dav

import (
	"bufio"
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
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
)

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
	case "replay-report":
		return q.name == ""
	case "update-report":
		denied := false
		for _, item := range x.Items {
			value := strings.TrimSpace(item.Text)
			switch item.XMLName.Local {
			case "recursive":
				if value == "no" {
					return false
				}
			case "src-path", "dst-path":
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
	case "replay-report":
		if e := q.replay(b, x); e != nil {
			return e
		}
	case "update-report":
		if e := q.update(b, x); e != nil {
			return e
		}
	default:
		if err := q.writeHistoryReport(b, name, x); err != nil {
			return err
		}
	}
	if err := b.Flush(); err != nil {
		return fmt.Errorf("flush report response: %w", err)
	}
	return nil
}

func (q *request) ensureReportTargetExists() error {
	if q.kind != "" && q.kind != "rvr" && q.kind != "bc" && q.kind != "ver" {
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
	if q.decode(x) != nil {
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
	for _, item := range x.Items {
		if err := parseReportItem(x, item); err != nil {
			return nil, err
		}
	}
	return x, nil
}

func parseReportItem(x *report, item element) error {
	k := item.XMLName.Local
	if item.XMLName.Space != davxml.SVN && item.XMLName != (xml.Name{Space: davxml.DAV, Local: "creationdate"}) {
		return nil
	}
	v := item.Text
	switch k {
	case "path", "entry", "missing", "update-target":
		if !valid(v) {
			return svn.ErrIncorrectParams
		}
	case "low-water-mark", "revision", "peg-revision", "start-revision", "end-revision", "target-revision":
		trimmed := strings.TrimSpace(v)
		// reports/{get-location-segments,mergeinfo}.c accept SVN_INVALID_REVNUM.
		if trimmed == "-1" && (x.XMLName.Local == "get-location-segments" || x.XMLName.Local == "mergeinfo-report" && k == "revision") {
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
	case "update-report":
		if q.kind != "me" && q.kind != "vcc" {
			return davError{http.StatusConflict, "This report can only be run against a VCC or root-stub URI"}
		}
		if !x.has("src-path") {
			return davError{http.StatusBadRequest, "The request did not contain the '<src-path>' element.\nThis may indicate that your client is too old"}
		}
	case "get-locations", "get-deleted-rev-report", "get-location-segments", "file-revs-report":
		missingPeg := (name == "get-locations" || name == "get-deleted-rev-report") && !x.has("peg-revision")
		missingEnd := name == "get-deleted-rev-report" && !x.has("end-revision")
		if !x.has("path") || missingPeg || missingEnd {
			return davError{http.StatusBadRequest, "Not all parameters passed"}
		}
	case "list-report":
		if !x.has("path") {
			return davError{http.StatusBadRequest, "Request was missing the path argument"}
		}
	}
	return nil
}

func (q *request) writeHistoryReport(b *bufio.Writer, name string, x *report) error {
	if q.name != "" {
		if err := q.Reparent(q.ctx, q.URL()+"/"+uri(q.name)); err != nil {
			return fmt.Errorf("reparent report session: %w", err)
		}
	}
	if name == "get-locations" || name == "get-location-segments" {
		name += "-report"
	}
	if _, err := fmt.Fprintf(b, `%s<S:%s xmlns:S="`+davxml.SVN+`" xmlns:D="`+davxml.DAV+`">`+"\n", declaration, name); err != nil {
		return fmt.Errorf("write report header: %w", err)
	}
	if err := q.history(b, x); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(b, "</S:%s>\n", name); err != nil {
		return fmt.Errorf("write report footer: %w", err)
	}
	return nil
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

// reports/*.c: translate request fields to the equivalent RA operation.
func (q *request) history(b *bufio.Writer, x *report) error {
	switch x.XMLName.Local {
	case "dated-rev-report":
		return q.datedRevReport(b, x)
	case "get-deleted-rev-report":
		return q.deletedRevReport(b, x)
	case "get-locations":
		return q.locationsReport(b, x)
	case "get-location-segments":
		return q.locationSegmentsReport(b, x)
	case "mergeinfo-report":
		return q.mergeinfoReport(b, x)
	case "inherited-props-report":
		return q.inheritedPropsReport(b, x)
	case "get-locks-report":
		return q.locksReport(b, x)
	case "log-report":
		return q.logReport(b, x)
	case "list-report":
		return q.list(b, x)
	case "file-revs-report":
		return q.fileRevsReport(b, x)
	default:
		return svn.ErrUnsupportedFeature
	}
}

func (q *request) datedRevReport(b *bufio.Writer, x *report) error {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(x.get("creationdate")))
	if err != nil {
		return svn.ErrIncorrectParams
	}
	n, err := q.DatedRevision(q.ctx, t)
	if err != nil {
		return fmt.Errorf("dated revision: %w", err)
	}
	if _, err := fmt.Fprintf(b, "<D:version-name>%d</D:version-name>", n); err != nil {
		return fmt.Errorf("write dated-rev-report: %w", err)
	}
	return nil
}

func (q *request) deletedRevReport(b *bufio.Writer, x *report) error {
	n, err := q.GetDeletedRev(q.ctx, x.get("path"), x.rev("peg-revision"), x.rev("end-revision"))
	if err != nil {
		return fmt.Errorf("get deleted rev: %w", err)
	}
	if _, err := fmt.Fprintf(b, "<D:version-name>%d</D:version-name>", n); err != nil {
		return fmt.Errorf("write get-deleted-rev-report: %w", err)
	}
	return nil
}

func (q *request) locationsReport(b *bufio.Writer, x *report) error {
	p := x.get("path")
	peg := x.rev("peg-revision")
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
			return svn.NewError(code, fmt.Sprintf("File not found: revision %d, path '%s'", max(peg, slices.Max(revs)), path.Join("/", q.name, p))) //nolint:wrapcheck // public *svn.Error message inspected by refineDAVErrorMessage
		}
		return fmt.Errorf("get locations: %w", err)
	}
	for _, r := range slices.Sorted(maps.Keys(m)) {
		if ctxErr := q.ctx.Err(); ctxErr != nil {
			return fmt.Errorf("locations report canceled: %w", ctxErr)
		}
		if _, writeErr := fmt.Fprintf(b, `<S:location rev="%d" path="%s"/>`, r, escape(m[r])); writeErr != nil {
			return fmt.Errorf("write location: %w", writeErr)
		}
	}
	return nil
}

func (q *request) locationSegmentsReport(b *bufio.Writer, x *report) error {
	p := x.get("path")
	err := q.GetLocationSegments(q.ctx, p, x.rev("peg-revision"), x.rev("start-revision"), x.rev("end-revision"), func(s ra.LocationSegment) error {
		if ctxErr := q.ctx.Err(); ctxErr != nil {
			return fmt.Errorf("location-segments canceled: %w", ctxErr)
		}
		if _, writeErr := b.WriteString("<S:location-segment"); writeErr != nil {
			return fmt.Errorf("write location-segment: %w", writeErr)
		}
		if s.Path != "" || p == "" && q.name == "" {
			if _, writeErr := fmt.Fprintf(b, ` path="%s"`, escape(strings.TrimPrefix(s.Path, "/"))); writeErr != nil {
				return fmt.Errorf("write location-segment path: %w", writeErr)
			}
		}
		if _, writeErr := fmt.Fprintf(b, ` range-start="%d" range-end="%d"/>`, s.RangeStart, s.RangeEnd); writeErr != nil {
			return fmt.Errorf("write location-segment range: %w", writeErr)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("get location segments: %w", err)
	}
	return nil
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
	m, err := q.GetMergeinfo(q.ctx, x.values["path"], x.rev("revision"), inherit, x.get("include-descendants") == "yes")
	if err != nil {
		return fmt.Errorf("get mergeinfo: %w", err)
	}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if ctxErr := q.ctx.Err(); ctxErr != nil {
			return fmt.Errorf("mergeinfo report canceled: %w", ctxErr)
		}
		if _, writeErr := fmt.Fprintf(b, "<S:mergeinfo-item><S:mergeinfo-path>%s</S:mergeinfo-path><S:mergeinfo-info>%s</S:mergeinfo-info></S:mergeinfo-item>", escape(k), escape(mergeinfo.String(m[k]))); writeErr != nil {
			return fmt.Errorf("write mergeinfo-item: %w", writeErr)
		}
	}
	return nil
}

func (q *request) inheritedPropsReport(b *bufio.Writer, x *report) error {
	items, err := q.GetInheritedProps(q.ctx, x.get("path"), x.rev("revision"))
	if err != nil {
		return fmt.Errorf("get inherited props: %w", err)
	}
	for _, item := range items {
		if ctxErr := q.ctx.Err(); ctxErr != nil {
			return fmt.Errorf("inherited-props report canceled: %w", ctxErr)
		}
		if _, writeErr := fmt.Fprintf(b, "<S:iprop-item><S:iprop-path>%s</S:iprop-path>", escape(item.Path)); writeErr != nil {
			return fmt.Errorf("write iprop-path: %w", writeErr)
		}
		for _, k := range slices.Sorted(maps.Keys(item.Props)) {
			a, v := encoded(item.Props[k], "")
			if _, writeErr := fmt.Fprintf(b, "<S:iprop-propname>%s</S:iprop-propname><S:iprop-propval%s>%s</S:iprop-propval>", escape(k), a, v); writeErr != nil {
				return fmt.Errorf("write iprop-propval: %w", writeErr)
			}
		}
		if _, writeErr := b.WriteString("</S:iprop-item>"); writeErr != nil {
			return fmt.Errorf("write iprop-item end: %w", writeErr)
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
		return fmt.Errorf("get locks: %w", err)
	}
	for _, k := range slices.Sorted(maps.Keys(locks)) {
		if ctxErr := q.ctx.Err(); ctxErr != nil {
			return fmt.Errorf("locks report canceled: %w", ctxErr)
		}
		if writeErr := writeReportLock(b, locks[k]); writeErr != nil {
			return writeErr
		}
	}
	return nil
}

func writeReportLock(b *bufio.Writer, l *svn.Lock) error {
	if _, err := fmt.Fprintf(b, "<S:lock><S:path>%s</S:path><S:token>%s</S:token><S:creationdate>%s</S:creationdate>", escape(l.Path), escape(l.Token), svn.FormatDate(l.CreationDate)); err != nil {
		return fmt.Errorf("write lock header: %w", err)
	}
	if !l.ExpirationDate.IsZero() {
		if _, err := fmt.Fprintf(b, "<S:expirationdate>%s</S:expirationdate>", svn.FormatDate(l.ExpirationDate)); err != nil {
			return fmt.Errorf("write lock expiration: %w", err)
		}
	}
	for _, field := range [2]struct{ tag, val string }{{"owner", l.Owner}, {"comment", l.Comment}} {
		if field.val != "" {
			a, val := encoded([]byte(field.val), "")
			if _, err := fmt.Fprintf(b, "<S:%s%s>%s</S:%s>", field.tag, a, val, field.tag); err != nil {
				return fmt.Errorf("write lock %s: %w", field.tag, err)
			}
		}
	}
	if _, err := b.WriteString("</S:lock>"); err != nil {
		return fmt.Errorf("write lock footer: %w", err)
	}
	return nil
}

func (q *request) fileRevsReport(b *bufio.Writer, x *report) error {
	p := x.get("path")
	start, end := x.rev("start-revision"), x.rev("end-revision")
	err := q.GetFileRevs(q.ctx, p, start, end, x.has("include-merged-revisions"), func(_ context.Context, f ra.FileRevision) error {
		return q.writeFileRevision(b, f)
	})
	// libsvn_repos/rev_hunt.c:1136-1140,1519-1524.
	if code, _ := svn.ErrorCode(err); code == svn.ErrFSNotFile {
		if !end.IsValid() {
			end = q.youngest
		}
		return svn.NewError(code, fmt.Sprintf("'%s' is not a file in revision %d", path.Join("/", q.name, p), max(start, end))) //nolint:wrapcheck // public *svn.Error message inspected by refineDAVErrorMessage
	}
	if err != nil {
		return fmt.Errorf("get file revs: %w", err)
	}
	return nil
}

func (q *request) writeFileRevision(b *bufio.Writer, f ra.FileRevision) error {
	if err := q.ctx.Err(); err != nil {
		return fmt.Errorf("file-revs report canceled: %w", err)
	}
	if _, err := fmt.Fprintf(b, `<S:file-rev path="%s" rev="%d">`, escape(f.Path), f.Revision); err != nil {
		return fmt.Errorf("write file-rev start: %w", err)
	}
	for _, k := range slices.Sorted(maps.Keys(f.RevProps)) {
		if err := prop(b, "rev-prop", k, f.RevProps[k]); err != nil {
			return err
		}
	}
	for _, k := range slices.Sorted(maps.Keys(f.PropDiffs)) {
		if err := prop(b, "set-prop", k, f.PropDiffs[k]); err != nil {
			return err
		}
	}
	if f.Merged {
		if _, err := b.WriteString("<S:merged-revision/>"); err != nil {
			return fmt.Errorf("write merged-revision: %w", err)
		}
	}
	if f.Delta != nil {
		if err := q.writeFileRevDelta(b, f.Delta); err != nil {
			return err
		}
	}
	if _, err := b.WriteString("</S:file-rev>"); err != nil {
		return fmt.Errorf("write file-rev end: %w", err)
	}
	return nil
}

func (q *request) writeFileRevDelta(b *bufio.Writer, stream delta.WindowReader) error {
	if _, err := b.WriteString("<S:txdelta>"); err != nil {
		return fmt.Errorf("write txdelta start: %w", err)
	}
	enc := base64.NewEncoder(base64.StdEncoding, b)
	w := delta.NewSvndiffWriter(enc, q.diffVersion(), -1)
	for {
		if err := q.ctx.Err(); err != nil {
			return fmt.Errorf("file-rev delta canceled: %w", err)
		}
		win, err := stream.NextWindow()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read file-rev delta window: %w", err)
		}
		if writeErr := w.Window(win); writeErr != nil {
			return fmt.Errorf("write file-rev delta window: %w", writeErr)
		}
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("close svndiff writer: %w", err)
	}
	if err := enc.Close(); err != nil {
		return fmt.Errorf("close base64 encoder: %w", err)
	}
	if _, err := b.WriteString("</S:txdelta>"); err != nil {
		return fmt.Errorf("write txdelta end: %w", err)
	}
	return nil
}

func prop(b *bufio.Writer, tag, k string, value []byte) error {
	if value == nil && tag == "set-prop" {
		if _, err := fmt.Fprintf(b, `<S:remove-prop name="%s"/>`, escape(k)); err != nil {
			return fmt.Errorf("write remove-prop: %w", err)
		}
		return nil
	}
	a, v := encoded(value, "")
	if _, err := fmt.Fprintf(b, `<S:%s name="%s"%s>%s</S:%s>`, tag, escape(k), a, v, tag); err != nil {
		return fmt.Errorf("write %s: %w", tag, err)
	}
	return nil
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
	case "svn:author":
		return "D:creator-displayname"
	case "svn:date":
		return "S:date"
	case "svn:log":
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
		opts.RevProps = []string{"svn:date", "svn:author", "svn:log"}
	}
	if err := q.Log(q.ctx, opts, func(l *svn.LogEntry) error {
		return writeLogEntry(q.ctx, b, l)
	}); err != nil {
		return fmt.Errorf("log report: %w", err)
	}
	return nil
}

func writeLogEntry(ctx context.Context, b *bufio.Writer, l *svn.LogEntry) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("log report canceled: %w", err)
	}
	if _, err := b.WriteString("<S:log-item>"); err != nil {
		return fmt.Errorf("write log-item start: %w", err)
	}
	for _, c := range l.ChangedPaths {
		if err := writeLogChangedPath(b, c); err != nil {
			return err
		}
	}
	// The -1 record closes a merged child list (reports/log.c:250).
	if _, err := fmt.Fprintf(b, "<D:version-name>%d</D:version-name>", l.Revision); err != nil {
		return fmt.Errorf("write log version-name: %w", err)
	}
	for _, k := range slices.Sorted(maps.Keys(l.RevProps)) {
		if err := writeLogRevProp(b, k, l.RevProps[k]); err != nil {
			return err
		}
	}
	return writeLogEntryFooter(b, l)
}

func writeLogEntryFooter(b *bufio.Writer, l *svn.LogEntry) error {
	if l.HasChildren {
		if _, err := b.WriteString("<S:has-children/>"); err != nil {
			return fmt.Errorf("write has-children: %w", err)
		}
	}
	if l.SubtractiveMerge {
		if _, err := b.WriteString("<S:subtractive-merge/>"); err != nil {
			return fmt.Errorf("write subtractive-merge: %w", err)
		}
	}
	if _, err := b.WriteString("</S:log-item>"); err != nil {
		return fmt.Errorf("write log-item end: %w", err)
	}
	return nil
}

func writeLogChangedPath(b *bufio.Writer, c svn.ChangedPath) error {
	tag, ok := logChangeActionTag(c.Action)
	if !ok {
		return nil
	}
	if _, err := fmt.Fprintf(b, "<S:%s-path", tag); err != nil {
		return fmt.Errorf("write changed-path start: %w", err)
	}
	if c.CopyfromPath != "" {
		if _, err := fmt.Fprintf(b, ` copyfrom-path="%s" copyfrom-rev="%d"`, escape(c.CopyfromPath), c.CopyfromRev); err != nil {
			return fmt.Errorf("write changed-path copyfrom: %w", err)
		}
	}
	if _, err := fmt.Fprintf(b, ` node-kind="%s" text-mods="%s" prop-mods="%s">%s</S:%s-path>`, c.NodeKind, c.TextModified.String(), c.PropsModified.String(), escape(c.Path), tag); err != nil {
		return fmt.Errorf("write changed-path body: %w", err)
	}
	return nil
}

func writeLogRevProp(b *bufio.Writer, name string, val []byte) error {
	tag := logRevPropTag(name)
	if tag == "" {
		return prop(b, "revprop", name, val)
	}
	a, s := encoded(val, "")
	if _, err := fmt.Fprintf(b, "<%s%s>%s</%s>", tag, a, s, tag); err != nil {
		return fmt.Errorf("write log %s: %w", tag, err)
	}
	return nil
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
	d, err := depth(x.get("depth"))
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
	if err := q.List(q.ctx, x.get("path"), x.rev("revision"), patterns, d, fields, func(p string, i *svn.Dirent) error {
		return q.writeListItem(b, fields, p, i)
	}); err != nil {
		return fmt.Errorf("list report: %w", err)
	}
	return nil
}

func (q *request) writeListItem(b *bufio.Writer, fields svn.DirentFields, p string, i *svn.Dirent) error {
	if err := q.ctx.Err(); err != nil {
		return fmt.Errorf("list report canceled: %w", err)
	}
	if err := writeListItemOpenTag(b, fields, i); err != nil {
		return err
	}
	if _, err := b.WriteString(">" + escape(p)); err != nil {
		return fmt.Errorf("write list item path: %w", err)
	}
	if fields&svn.DirentLastAuthor != 0 && i.LastAuthor != "" {
		author, _, err := q.RevProp(q.ctx, i.CreatedRev, "svn:author")
		if err != nil {
			return fmt.Errorf("read list item author: %w", err)
		}
		if _, err := fmt.Fprintf(b, "<D:creator-displayname>%s</D:creator-displayname>", q.author(string(author))); err != nil {
			return fmt.Errorf("write list item author: %w", err)
		}
	}
	if _, err := b.WriteString("</S:item>"); err != nil {
		return fmt.Errorf("write list item end: %w", err)
	}
	return nil
}

func writeListItemOpenTag(b *bufio.Writer, fields svn.DirentFields, i *svn.Dirent) error {
	kind := "unknown"
	if fields&svn.DirentKind != 0 {
		kind = i.Kind.String()
	}
	if _, err := fmt.Fprintf(b, `<S:item node-kind="%s"`, kind); err != nil {
		return fmt.Errorf("write list item start: %w", err)
	}
	if fields&svn.DirentSize != 0 {
		if _, err := fmt.Fprintf(b, ` size="%d"`, i.Size); err != nil {
			return fmt.Errorf("write list item size: %w", err)
		}
	}
	if fields&svn.DirentHasProps != 0 {
		if _, err := fmt.Fprintf(b, ` has-props="%t"`, i.HasProps); err != nil {
			return fmt.Errorf("write list item has-props: %w", err)
		}
	}
	if fields&svn.DirentCreatedRev != 0 {
		if _, err := fmt.Fprintf(b, ` created-rev="%d"`, i.CreatedRev); err != nil {
			return fmt.Errorf("write list item created-rev: %w", err)
		}
	}
	if fields&svn.DirentTime != 0 {
		if _, err := fmt.Fprintf(b, ` date="%s"`, svn.FormatDate(i.Time)); err != nil {
			return fmt.Errorf("write list item date: %w", err)
		}
	}
	return nil
}
