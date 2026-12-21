package dav

import (
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"encoding/xml"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/server/authz"
	"github.com/otuschhoff/go-svn/svn"
)

type byteCount int64

func (n *byteCount) Write(b []byte) (int, error) { *n += byteCount(len(b)); return len(b), nil }

type element struct {
	XMLName xml.Name
	Text    string     `xml:",chardata"`
	Attrs   []xml.Attr `xml:",any,attr"`
	Old     *element   `xml:"old-value"`
}

func (x element) attr(name string) string {
	for _, a := range x.Attrs {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

type find struct {
	XMLName xml.Name  `xml:"DAV: propfind"`
	Names   *struct{} `xml:"DAV: propname"`
	Prop    *struct {
		Items []element `xml:",any"`
	} `xml:"DAV: prop"`
}

func (q *request) decodeProperties(v any) error {
	// httpd's default LimitXMLRequestBody bounds the tag repair buffer.
	const limit = 1_000_000
	body, err := io.ReadAll(io.LimitReader(q.r.Body, limit+1))
	if err != nil {
		return svn.ErrIncorrectParams
	}
	if len(body) > limit {
		q.w.WriteHeader(http.StatusRequestEntityTooLarge)
		q.started = true
		return nil
	}

	return decodeXML(davxml.PropertyDecoder(body), v)
}

func (q *request) propfind() error {
	depth := q.r.Header.Get(davxml.Depth)
	switch depth {
	case "0", "1":
	case "", "infinity":
		// DAVDepthInfinity restricts recursive collection walks, not single files.
		kind, err := q.resourceKind()
		if err != nil {
			return err
		}
		if kind != svn.NodeFile {
			q.w.WriteHeader(403)
			return nil
		}
	default:
		return svn.ErrIncorrectParams
	}
	var f find
	if e := q.decodeProperties(&f); e != nil && e != io.EOF {
		return e
	}
	if q.started {
		return nil
	}
	if f.Prop != nil {
		for i := range f.Prop.Items {
			n := &f.Prop.Items[i].XMLName
			if n.Space == davxml.Custom {
				n.Local = davxml.PropertyName(*n)
			}
		}
	}
	if q.r.Header.Get(davxml.Label) != "" {
		q.w.Header().Set("Vary", davxml.Label)
	}
	b := acquireBuffer()
	defer releaseBuffer(b)
	b.WriteString(declaration + `<D:multistatus xmlns:D="DAV:"`)
	if f.Prop != nil && slices.ContainsFunc(f.Prop.Items, func(i element) bool { return i.XMLName.Space == davxml.DAVSVN }) {
		b.WriteString(` xmlns:ns1="` + davxml.DAVSVN + `"`)
	}
	b.WriteString(` xmlns:ns0="DAV:">` + "\n")
	children, e := q.response(b, &f, q.name)
	if e != nil {
		return e
	}
	if depth == "1" {
		for _, child := range children {
			if _, e = q.response(b, &f, path.Join(q.name, child.Path)); e != nil {
				return e
			}
		}
	}
	b.WriteString("</D:multistatus>\n")
	q.send(http.StatusMultiStatus, xmlType, b)
	return nil
}

func (q *request) node(name string) (*svn.Dirent, svn.Props, svn.Revnum, error) {
	d, e := q.Stat(q.ctx, name, q.rev)
	if code, _ := svn.ErrorCode(e); code == svn.ErrFSNotDirectory {
		return nil, nil, -1, svn.ErrFSNotFound
	}
	if e != nil {
		return nil, nil, -1, e
	}
	if d == nil {
		return nil, nil, -1, svn.ErrFSNotFound
	}
	props, stable, e := q.NodeMetadata(q.ctx, name, q.rev)
	return d, props, stable, e
}

// mod_dav_svn/util.c:960-1001 drops control characters in unsafe author names.
func (q *request) author(s string) string {
	if strings.HasPrefix(q.r.UserAgent(), "SVN/") {
		if _, enc := davxml.EncodeValue([]byte(s)); enc != "" {
			s = strings.Map(func(r rune) rune {
				if r < 32 || r == 127 {
					return -1
				}
				return r
			}, s)
		}
	}
	return escape(s)
}
func etag(d *svn.Dirent, name string) string {
	weak := ""
	if d.Kind == svn.NodeDir {
		weak = "W/"
	}
	return fmt.Sprintf(`%s"%d//%s"`, weak, d.CreatedRev, name)
}

// httpd escapes the response URI with lowercase hex, unlike SVN's checked-in href.
func publicURI(name string) string {
	s := []byte(uri(name))
	for i := 0; i+2 < len(s); i++ {
		if s[i] == '%' {
			for j := i + 1; j <= i+2; j++ {
				if s[j] >= 'A' && s[j] <= 'F' {
					s[j] += 'a' - 'A'
				}
			}
			i += 2
		}
	}
	return string(s)
}
func href(u string) string { return "<D:href>" + escape(u) + "</D:href>" }
func encoded(v []byte, prefix string) (string, string) {
	text, encoding := davxml.EncodeValue(v)
	if encoding != "" {
		return " " + prefix + `encoding="` + encoding + `"`, text
	}
	return "", text
}

// posts/create_txn.c:84-99 accepts skel keys verbatim. deadprops.c:404-444,654-676
// prints them directly as tags. Preserve Apache's extra colons but never emit markup.
func safePropTag(local string) bool {
	name := strings.ReplaceAll(local, ":", "_")
	token, err := xml.NewDecoder(strings.NewReader("<" + name + "/>")).RawToken()
	start, ok := token.(xml.StartElement)
	return err == nil && ok && start.Name.Local == name
}

// mod_dav_svn/liveprops.c:87-115, between mod_dav's resource type and lock properties.
var liveOrder = [...]string{
	"resourcetype", "getcontentlength", "getcontenttype", "getetag", "creationdate", "getlastmodified",
	"baseline-collection", "checked-in", "version-controlled-configuration", "version-name", "creator-displayname",
	"baseline-relative-path", "md5-checksum", "repository-uuid", "deadprop-count", "sha1-checksum",
	"supportedlock", "lockdiscovery",
}

// Keep duplicate getcontenttype values for allprop: httpd also contributes the public MIME mapping.
func (q *request) response(b *bytes.Buffer, f *find, name string) ([]svn.Dirent, error) {
	var ok, missing strings.Builder
	var ordered [len(liveOrder)]string
	seen := map[xml.Name]bool{}
	add := func(ns, key, attrs, value string) {
		n := xml.Name{Space: ns, Local: key}
		seen[n] = true
		if f.Prop != nil && !slices.ContainsFunc(f.Prop.Items, func(i element) bool { return i.XMLName == n }) {
			return
		}
		prefix := map[string]string{davxml.DAV: "lp1:", davxml.DAVSVN: "lp2:", davxml.SVNProp: "S:", davxml.Custom: "C:"}[ns]
		if ns == davxml.DAV && (key == "supportedlock" || key == "lockdiscovery") {
			prefix = "D:"
		}
		tag := prefix + key
		if f.Names != nil {
			value = ""
			attrs = ""
		}
		line := "<" + tag + attrs + "/>\n"
		if value != "" {
			line = "<" + tag + attrs + ">" + value + "</" + tag + ">\n"
		}
		if ns == davxml.DAV || ns == davxml.DAVSVN {
			if i := slices.Index(liveOrder[:], key); i >= 0 {
				ordered[i] += line
				return
			}
		}
		ok.WriteString(line)
	}
	live := func(k, v string) { add(davxml.DAV, k, "", v) }
	vendor := func(k, v string) { add(davxml.DAVSVN, k, "", v) }
	var props svn.Props
	var children []svn.Dirent
	var lockXML string
	wantsLock := f.Prop == nil || slices.ContainsFunc(f.Prop.Items, func(i element) bool { return i.XMLName == (xml.Name{Space: davxml.DAV, Local: "lockdiscovery"}) })
	var e error
	u := q.root + "/!svn/" + q.kind
	bln := fmt.Sprintf("%s/!svn/bln/%d", q.root, q.rev)
	var d *svn.Dirent
	var date, author string
	collection := false
	switch q.kind {
	// deadprops.c:120-156 and liveprops.c:365-405,628-700.
	case "txn", "vtxn":
		u += "/" + publicURI(q.id)
		props, e = q.txn.Properties(q.ctx)
		if e != nil {
			return nil, e
		}
		// libsvn_fs/fs-loader.c:964-972: don't expose private transaction flags.
		delete(props, "svn:check-ood")
		delete(props, "svn:check-locks")
		delete(props, "svn:client-date")
	case "vcc", "me":
		if q.kind == "vcc" {
			u += "/default"
		}
		live("checked-in", href(bln))
	case "rev", "bln":
		u = bln
		props, e = q.RevProps(q.ctx, q.rev)
		if e != nil {
			return nil, e
		}
		live("resourcetype", "<D:baseline/>")
		live("getetag", "")
		live("baseline-collection", href(fmt.Sprintf("%s/!svn/bc/%d/", q.root, q.rev)))
		live("version-name", fmt.Sprint(q.rev))
	default:
		var stable svn.Revnum
		if q.tree != nil {
			p := "/" + name
			kind, err := q.tree.CheckPath(q.ctx, p)
			if err != nil {
				return nil, err
			}
			if kind == svn.NodeNone {
				return nil, svn.ErrFSNotFound
			}
			cr, err := q.createdRev(p)
			if err != nil {
				return nil, err
			}
			d = &svn.Dirent{Kind: kind, CreatedRev: cr, Size: -1}
			if kind == svn.NodeFile {
				md, sha := md5.New(), sha1.New()
				var n byteCount
				if err = q.tree.FileContents(q.ctx, p, io.MultiWriter(md, sha, &n)); err != nil {
					return nil, err
				}
				d.Size = int64(n)
				vendor("md5-checksum", fmt.Sprintf("%x", md.Sum(nil)))
				vendor("sha1-checksum", fmt.Sprintf("%x", sha.Sum(nil)))
			}
			props, e = q.tree.NodeProps(q.ctx, p)
		} else {
			d, props, stable, e = q.node(name)
			// lock.c:590-640: a deleted path can retain its lock after --no-unlock.
			if e == svn.ErrFSNotFound && q.kind == "" && wantsLock {
				l, err := q.GetLock(q.ctx, name)
				if err != nil {
					return nil, err
				}
				if l != nil {
					q.lockHeaders(l)
					lockXML = activeLock(l, "0")
					u = q.root + "/" + publicURI(name)
					break
				}
			}
		}
		if e != nil {
			return nil, e
		}
		date, author = string(props["svn:entry:committed-date"]), string(props["svn:entry:last-author"])
		for k := range props {
			if strings.HasPrefix(k, "svn:entry:") {
				delete(props, k)
			}
		}
		if q.tree != nil {
			u += "/" + publicURI(q.id)
			author = "###error###"
			if d.CreatedRev.IsValid() {
				rp, err := q.RevProps(q.ctx, d.CreatedRev)
				if err != nil {
					return nil, err
				}
				date, author = string(rp["svn:date"]), string(rp["svn:author"])
			}
		} else if q.kind == "" {
			u = q.root
		} else {
			u += fmt.Sprintf("/%d", q.rev)
		}
		u += "/" + publicURI(name)
		collection = d.Kind == svn.NodeDir && q.kind != "ver"
		if collection {
			if name == q.name && q.r.Header.Get(davxml.Depth) == "1" {
				if q.tree != nil {
					entries, err := q.tree.DirEntries(q.ctx, "/"+name)
					if err != nil {
						return nil, err
					}
					for _, entry := range entries {
						if q.allowed(path.Join("/", name, entry.Name), authz.Read) {
							children = append(children, svn.Dirent{Path: entry.Name})
						}
					}
				} else {
					children, _, _, e = q.GetDir(q.ctx, name, q.rev, svn.DirentKind)
				}
				if e != nil {
					return nil, e
				}
			}
			u = strings.TrimSuffix(u, "/") + "/"
			live("resourcetype", "<D:collection/>")
			live("getcontenttype", q.indexType())
		} else {
			live("resourcetype", "")
			length := fmt.Sprint(d.Size)
			if d.Kind == svn.NodeDir {
				length = "###error###"
				children = nil
			}
			live("getcontentlength", length)
			typ := string(props["svn:mime-type"])
			if typ == "" {
				typ = xmlType
				if strings.HasPrefix(q.r.UserAgent(), "SVN/") {
					typ = "text/plain"
				}
			}
			live("getcontenttype", escape(typ))
		}
		if q.kind == "ver" {
			u = bln
			d.Kind = svn.NodeFile
		} else if q.tree == nil {
			live("checked-in", href(fmt.Sprintf("%s/!svn/ver/%d/%s", q.root, stable, uri(name))))
			live("version-controlled-configuration", href(q.root+"/!svn/vcc/default"))
			vendor("baseline-relative-path", escape(name))
			// liveprops.c:765 returns presence, not the count, since 1.9.
			if len(props) > 0 {
				vendor("deadprop-count", "1")
			} else {
				vendor("deadprop-count", "0")
			}
		}
		if q.tree != nil {
			live("getetag", "")
		} else {
			live("getetag", strings.ReplaceAll(escape(etag(d, name)), "&#34;", `"`))
		}
		live("version-name", fmt.Sprint(d.CreatedRev))
		if d.Size >= 0 && q.tree == nil {
			for _, kind := range []svn.ChecksumKind{svn.ChecksumMD5, svn.ChecksumSHA1} {
				sum, e := q.FileChecksum(q.ctx, name, q.rev, kind)
				if e != nil {
					return nil, e
				}
				if sum != nil {
					vendor(kind.String()+"-checksum", sum.Hex())
				}
			}
		}
	}
	for _, k := range slices.Sorted(maps.Keys(props)) {
		wire := davxml.WireName(k)
		if !safePropTag(wire.Local) {
			continue
		}
		a, v := encoded(props[k], "V:")
		add(wire.Space, wire.Local, a, v)
	}
	if d != nil || props != nil && !q.stub() {
		if d == nil {
			date, author = string(props["svn:date"]), string(props["svn:author"])
		}
		if date != "" {
			live("creationdate", escape(date))
			if t, e := svn.ParseDate(strings.TrimSpace(date)); e == nil {
				live("getlastmodified", t.UTC().Format(http.TimeFormat))
			}
		}
		if author != "" {
			live("creator-displayname", q.author(author))
		}
	}
	vendor("repository-uuid", escape(q.uuid))
	if !collection {
		live("supportedlock", "<D:lockentry><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockentry>")
	}
	if d != nil && d.Kind == svn.NodeFile && wantsLock {
		lock, err := q.GetLock(q.ctx, name)
		if err != nil {
			return nil, err
		}
		if lock != nil {
			q.lockHeaders(lock)
			lockXML = activeLock(lock, "0")
		}
	}
	live("lockdiscovery", lockXML)
	if f.Prop == nil && d != nil && !collection && q.kind != "ver" {
		if typ := mappedType(name); typ != "" {
			live("getcontenttype", typ)
		}
	}
	b.WriteString("<D:response")
	if f.Prop == nil || ok.Len() > 0 {
		b.WriteString(` xmlns:S="` + davxml.SVNProp + `" xmlns:C="` + davxml.Custom + `" xmlns:V="` + davxml.DAVSVN + `"`)
	}
	if ordered != [len(liveOrder)]string{} {
		b.WriteString(` xmlns:lp1="DAV:" xmlns:lp2="` + davxml.DAVSVN + `"`)
		for _, line := range ordered {
			ok.WriteString(line)
		}
	}
	if f.Prop != nil {
		spaces := make(map[string]int)
		for _, el := range f.Prop.Items {
			n := el.XMLName
			if !seen[n] {
				if n.Space == "" {
					fmt.Fprintf(&missing, "<%s/>\n", n.Local)
					continue
				}
				i, found := spaces[n.Space]
				if !found {
					i = len(spaces)
					spaces[n.Space] = i
					fmt.Fprintf(b, ` xmlns:g%d="%s"`, i, escape(n.Space))
				}
				fmt.Fprintf(&missing, "<g%d:%s/>\n", i, n.Local)
			}
		}
	}
	b.WriteString(">\n" + href(u) + "\n")
	for _, s := range []struct{ props, status string }{{ok.String(), "200 OK"}, {missing.String(), "404 Not Found"}} {
		if s.props != "" {
			fmt.Fprintf(b, "<D:propstat>\n<D:prop>\n%s</D:prop>\n<D:status>HTTP/1.1 %s</D:status>\n</D:propstat>\n", s.props, s.status)
		}
	}
	b.WriteString("</D:response>\n")
	return children, nil
}
