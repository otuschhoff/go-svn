package dav

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/xml"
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
	if q.kind == "" || q.kind == "rvr" || q.kind == "bc" || q.kind == "ver" {
		k, e := q.resourceKind()
		if e != nil {
			return e
		}
		if k == svn.NodeNone {
			return httpError(http.StatusNotFound)
		}
	}
	x := report{values: map[string][]string{}, revs: map[string]svn.Revnum{}}
	if q.decode(&x) != nil {
		if q.denyRecursiveRoot {
			return httpError(http.StatusForbidden)
		}
		return svn.ErrIncorrectParams
	}
	if q.denyRecursiveRoot && q.blocked(&x) {
		return httpError(http.StatusForbidden)
	}
	if x.XMLName.Space != davxml.SVN {
		return svn.ErrIncorrectParams
	}
	for _, i := range x.Items {
		k := i.XMLName.Local
		if i.XMLName.Space != davxml.SVN && i.XMLName != (xml.Name{Space: davxml.DAV, Local: "creationdate"}) {
			continue
		}
		v := i.Text
		switch k {
		case "path", "entry", "missing", "update-target":
			if !valid(v) {
				return svn.ErrIncorrectParams
			}
		case "low-water-mark", "revision", "peg-revision", "start-revision", "end-revision", "target-revision":
			// reports/{get-location-segments,mergeinfo}.c accept SVN_INVALID_REVNUM.
			if strings.TrimSpace(v) == "-1" && (x.XMLName.Local == "get-location-segments" ||
				x.XMLName.Local == "mergeinfo-report" && k == "revision") {
				continue
			}
			n, e := revision(strings.TrimSpace(v))
			if e != nil {
				return e
			}
			x.revs[k] = n
		}
		x.values[k] = append(x.values[k], v)
	}
	name := x.XMLName.Local
	switch name {
	case "update-report":
		if q.kind != "me" && q.kind != "vcc" {
			return davError{http.StatusConflict, "This report can only be run against a VCC or root-stub URI"}
		}
		if !x.has("src-path") {
			return davError{http.StatusBadRequest, "The request did not contain the '<src-path>' element.\nThis may indicate that your client is too old"}
		}
	case "get-locations", "get-deleted-rev-report", "get-location-segments", "file-revs-report":
		if !x.has("path") || ((name == "get-locations" || name == "get-deleted-rev-report") && !x.has("peg-revision")) || (name == "get-deleted-rev-report" && !x.has("end-revision")) {
			return davError{http.StatusBadRequest, "Not all parameters passed"}
		}
	case "list-report":
		if !x.has("path") {
			return davError{http.StatusBadRequest, "Request was missing the path argument"}
		}
	}
	b := bufio.NewWriterSize(q, 32<<10)
	if name == "replay-report" {
		if e := q.replay(b, &x); e != nil {
			return e
		}
	} else if name == "update-report" {
		if e := q.update(b, &x); e != nil {
			return e
		}
	} else {
		if q.name != "" {
			if e := q.Reparent(q.ctx, q.URL()+"/"+uri(q.name)); e != nil {
				return e
			}
		}
		if name == "get-locations" || name == "get-location-segments" {
			name += "-report"
		}
		fmt.Fprintf(b, `%s<S:%s xmlns:S="`+davxml.SVN+`" xmlns:D="`+davxml.DAV+`">`+"\n", declaration, name)
		if e := q.history(b, &x); e != nil {
			return e
		}
		fmt.Fprintf(b, "</S:%s>\n", name)
	}
	return b.Flush()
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
	ctx := q.ctx
	p := x.get("path")
	rev, peg, start, end := x.rev("revision"), x.rev("peg-revision"), x.rev("start-revision"), x.rev("end-revision")
	switch x.XMLName.Local {
	case "dated-rev-report":
		t, e := time.Parse(time.RFC3339Nano, strings.TrimSpace(x.get("creationdate")))
		if e != nil {
			return svn.ErrIncorrectParams
		}
		n, e := q.DatedRevision(ctx, t)
		if e != nil {
			return e
		}
		fmt.Fprintf(b, "<D:version-name>%d</D:version-name>", n)
	case "get-deleted-rev-report":
		n, e := q.GetDeletedRev(ctx, p, peg, end)
		if e != nil {
			return e
		}
		fmt.Fprintf(b, "<D:version-name>%d</D:version-name>", n)
	case "get-locations":
		var revs []svn.Revnum
		for _, s := range x.values["location-revision"] {
			n, e := revision(s)
			if e != nil {
				return e
			}
			revs = append(revs, n)
		}
		m, e := q.GetLocations(ctx, p, peg, revs)
		if e != nil {
			if code, _ := svn.ErrorCode(e); code == svn.ErrFSNotFound && len(revs) > 0 {
				return svn.NewError(code, fmt.Sprintf("File not found: revision %d, path '%s'", max(peg, slices.Max(revs)), path.Join("/", q.name, p)))
			}
			return e
		}
		for _, r := range slices.Sorted(maps.Keys(m)) {
			fmt.Fprintf(b, `<S:location rev="%d" path="%s"/>`, r, escape(m[r]))
		}
	case "get-location-segments":
		return q.GetLocationSegments(ctx, p, peg, start, end, func(s ra.LocationSegment) error {
			b.WriteString("<S:location-segment")
			if s.Path != "" || p == "" && q.name == "" {
				fmt.Fprintf(b, ` path="%s"`, escape(strings.TrimPrefix(s.Path, "/")))
			}
			fmt.Fprintf(b, ` range-start="%d" range-end="%d"/>`, s.RangeStart, s.RangeEnd)
			return nil
		})
	case "mergeinfo-report":
		inherit := map[string]mergeinfo.Inheritance{"inherited": mergeinfo.InheritanceInherited, "nearest-ancestor": mergeinfo.InheritanceNearestAncestor}[x.get("inherit")]
		m, e := q.GetMergeinfo(ctx, x.values["path"], rev, inherit, x.get("include-descendants") == "yes")
		if e != nil {
			return e
		}
		for _, k := range slices.Sorted(maps.Keys(m)) {
			fmt.Fprintf(b, "<S:mergeinfo-item><S:mergeinfo-path>%s</S:mergeinfo-path><S:mergeinfo-info>%s</S:mergeinfo-info></S:mergeinfo-item>", escape(k), escape(mergeinfo.String(m[k])))
		}
	case "inherited-props-report":
		items, e := q.GetInheritedProps(ctx, p, rev)
		if e != nil {
			return e
		}
		for _, i := range items {
			fmt.Fprintf(b, "<S:iprop-item><S:iprop-path>%s</S:iprop-path>", escape(i.Path))
			for _, k := range slices.Sorted(maps.Keys(i.Props)) {
				a, v := encoded(i.Props[k], "")
				fmt.Fprintf(b, "<S:iprop-propname>%s</S:iprop-propname><S:iprop-propval%s>%s</S:iprop-propval>", escape(k), a, v)
			}
			b.WriteString("</S:iprop-item>")
		}
	case "get-locks-report":
		d, e := depth(x.Depth)
		if e != nil {
			return e
		}
		locks, e := q.GetLocks(ctx, "", d)
		if e != nil {
			return e
		}
		for _, k := range slices.Sorted(maps.Keys(locks)) {
			l := locks[k]
			fmt.Fprintf(b, "<S:lock><S:path>%s</S:path><S:token>%s</S:token><S:creationdate>%s</S:creationdate>", escape(l.Path), escape(l.Token), svn.FormatDate(l.CreationDate))
			if !l.ExpirationDate.IsZero() {
				fmt.Fprintf(b, "<S:expirationdate>%s</S:expirationdate>", svn.FormatDate(l.ExpirationDate))
			}
			for _, tag := range []string{"owner", "comment"} {
				v := l.Owner
				if tag == "comment" {
					v = l.Comment
				}
				if v != "" {
					a, val := encoded([]byte(v), "")
					fmt.Fprintf(b, "<S:%s%s>%s</S:%s>", tag, a, val, tag)
				}
			}
			b.WriteString("</S:lock>")
		}
	case "log-report":
		return q.logReport(b, x)
	case "list-report":
		return q.list(b, x)
	case "file-revs-report":
		err := q.GetFileRevs(ctx, p, start, end, x.has("include-merged-revisions"), func(_ context.Context, f ra.FileRevision) error {
			fmt.Fprintf(b, `<S:file-rev path="%s" rev="%d">`, escape(f.Path), f.Revision)
			for _, k := range slices.Sorted(maps.Keys(f.RevProps)) {
				prop(b, "rev-prop", k, f.RevProps[k])
			}
			for _, k := range slices.Sorted(maps.Keys(f.PropDiffs)) {
				prop(b, "set-prop", k, f.PropDiffs[k])
			}
			if f.Merged {
				b.WriteString("<S:merged-revision/>")
			}
			if f.Delta != nil {
				b.WriteString("<S:txdelta>")
				enc := base64.NewEncoder(base64.StdEncoding, b)
				w := delta.NewSvndiffWriter(enc, q.diffVersion(), -1)
				for {
					win, e := f.Delta.NextWindow()
					if e == io.EOF {
						break
					}
					if e != nil {
						return e
					}
					if e = w.Window(win); e != nil {
						return e
					}
				}
				if e := w.Close(); e != nil {
					return e
				}
				if e := enc.Close(); e != nil {
					return e
				}
				b.WriteString("</S:txdelta>")
			}
			b.WriteString("</S:file-rev>")
			return nil
		})
		// libsvn_repos/rev_hunt.c:1136-1140,1519-1524.
		if code, _ := svn.ErrorCode(err); code == svn.ErrFSNotFile {
			if !end.IsValid() {
				end = q.youngest
			}
			return svn.NewError(code, fmt.Sprintf("'%s' is not a file in revision %d", path.Join("/", q.name, p), max(start, end)))
		}
		return err
	default:
		return svn.ErrUnsupportedFeature
	}
	return nil
}
func prop(b *bufio.Writer, tag, k string, value []byte) {
	if value == nil && tag == "set-prop" {
		fmt.Fprintf(b, `<S:remove-prop name="%s"/>`, escape(k))
		return
	}
	a, v := encoded(value, "")
	fmt.Fprintf(b, `<S:%s name="%s"%s>%s</S:%s>`, tag, escape(k), a, v, tag)
}
func (q *request) logReport(b *bufio.Writer, x *report) error {
	opts := ra.LogOptions{Start: x.rev("start-revision"), End: x.rev("end-revision"), Paths: x.values["path"], StrictNodeHistory: x.has("strict-node-history"), IncludeMerged: x.has("include-merged-revisions"), DiscoverChangedPaths: x.has("discover-changed-paths"), RevProps: x.values["revprop"]}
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
	return q.Log(q.ctx, opts, func(l *svn.LogEntry) error {
		b.WriteString("<S:log-item>")
		for _, c := range l.ChangedPaths {
			tag := map[svn.LogChangeAction]string{'A': "added", 'D': "deleted", 'R': "replaced", 'M': "modified"}[c.Action]
			fmt.Fprintf(b, "<S:%s-path", tag)
			if c.CopyfromPath != "" {
				fmt.Fprintf(b, ` copyfrom-path="%s" copyfrom-rev="%d"`, escape(c.CopyfromPath), c.CopyfromRev)
			}
			tri := []string{"unknown", "false", "true"}
			fmt.Fprintf(b, ` node-kind="%s" text-mods="%s" prop-mods="%s">%s</S:%s-path>`, c.NodeKind, tri[c.TextModified], tri[c.PropsModified], escape(c.Path), tag)
		}
		// The -1 record closes a merged child list (reports/log.c:250).
		fmt.Fprintf(b, "<D:version-name>%d</D:version-name>", l.Revision)
		for _, k := range slices.Sorted(maps.Keys(l.RevProps)) {
			v := l.RevProps[k]
			tag := map[string]string{"svn:author": "D:creator-displayname", "svn:date": "S:date", "svn:log": "D:comment"}[k]
			if tag == "" {
				prop(b, "revprop", k, v)
			} else {
				a, s := encoded(v, "")
				fmt.Fprintf(b, "<%s%s>%s</%s>", tag, a, s, tag)
			}
		}
		if l.HasChildren {
			b.WriteString("<S:has-children/>")
		}
		if l.SubtractiveMerge {
			b.WriteString("<S:subtractive-merge/>")
		}
		b.WriteString("</S:log-item>")
		return nil
	})
}
func (q *request) list(b *bufio.Writer, x *report) error {
	d, e := depth(x.get("depth"))
	if e != nil {
		return e
	}
	var fields svn.DirentFields
	for _, k := range x.values["prop"] {
		fields |= map[string]svn.DirentFields{davxml.DAV + "resourcetype": svn.DirentKind, davxml.DAV + "getcontentlength": svn.DirentSize, davxml.DAVSVN + "deadprop-count": svn.DirentHasProps, davxml.DAV + "version-name": svn.DirentCreatedRev, davxml.DAV + "creationdate": svn.DirentTime, davxml.DAV + "creator-displayname": svn.DirentLastAuthor, davxml.DAV + "allprop": svn.DirentAll}[k]
	}
	patterns := x.values["pattern"]
	if x.has("no-patterns") {
		patterns = []string{}
	}
	return q.List(q.ctx, x.get("path"), x.rev("revision"), patterns, d, fields, func(p string, i *svn.Dirent) error {
		kind := "unknown"
		if fields&svn.DirentKind != 0 {
			kind = i.Kind.String()
		}
		fmt.Fprintf(b, `<S:item node-kind="%s"`, kind)
		if fields&svn.DirentSize != 0 {
			fmt.Fprintf(b, ` size="%d"`, i.Size)
		}
		if fields&svn.DirentHasProps != 0 {
			fmt.Fprintf(b, ` has-props="%t"`, i.HasProps)
		}
		if fields&svn.DirentCreatedRev != 0 {
			fmt.Fprintf(b, ` created-rev="%d"`, i.CreatedRev)
		}
		if fields&svn.DirentTime != 0 {
			fmt.Fprintf(b, ` date="%s"`, svn.FormatDate(i.Time))
		}
		b.WriteString(">" + escape(p))
		if fields&svn.DirentLastAuthor != 0 && i.LastAuthor != "" {
			author, _, err := q.RevProp(q.ctx, i.CreatedRev, "svn:author")
			if err != nil {
				return err
			}
			fmt.Fprintf(b, "<D:creator-displayname>%s</D:creator-displayname>", q.author(string(author)))
		}
		b.WriteString("</S:item>")
		return nil
	})
}
