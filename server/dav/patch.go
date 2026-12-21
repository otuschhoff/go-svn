package dav

import (
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"net/http"
	"strings"

	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

// deadprops.c:463-561. An absent value is distinct from an empty string.
func (x element) value() ([]byte, error) {
	for _, a := range x.Attrs {
		switch a.Name.Local {
		case davxml.Absent:
			return nil, nil
		case "encoding":
			if a.Value != "base64" {
				return nil, davError{http.StatusInternalServerError, "Unknown property encoding"}
			}
			v, e := base64.StdEncoding.DecodeString(x.Text)
			if e != nil {
				return nil, svn.ErrIncorrectParams
			}
			return v, nil
		}
	}
	return []byte(x.Text), nil
}

func (q *request) patch() error {
	var update struct {
		XMLName xml.Name `xml:"DAV: propertyupdate"`
		Ops     []struct {
			XMLName xml.Name
			Prop    struct {
				Items []element `xml:",any"`
			} `xml:"DAV: prop"`
		} `xml:",any"`
	}
	e := q.decodeProperties(&update)
	if e != nil || q.started {
		return e
	}
	type change struct {
		name       string
		value, old []byte
		cas        bool
	}
	var changes []change
	var tags strings.Builder
	status, description := "200 OK", ""
	for _, op := range update.Ops {
		if op.XMLName.Space != davxml.DAV || op.XMLName.Local != "set" && op.XMLName.Local != "remove" {
			return svn.ErrIncorrectParams
		}
		for _, x := range op.Prop.Items {
			c := change{name: davxml.PropertyName(x.XMLName), cas: x.Old != nil}
			if c.name == "" {
				return svn.ErrIncorrectParams
			}
			if op.XMLName.Local == "set" {
				c.value, e = x.value()
				if e != nil {
					return e
				}
				if c.value == nil && !c.cas {
					return svn.ErrIncorrectParams
				}
			}
			if c.cas {
				c.old, e = x.Old.value()
				if e != nil {
					return e
				}
			}
			// deadprops.c:172-182; libsvn_repos/fs-wrap.c:294-339.
			if e = repos.ValidateWriteProp(c.name, c.value); e == nil && q.tree != nil && c.name == "svn:mergeinfo" && c.value != nil {
				_, e = mergeinfo.Parse(string(c.value))
				if bytes.IndexByte(c.value, 0) >= 0 {
					e = svn.ErrMergeinfoParseError
				}
			}
			if e != nil || q.stub() && c.name == "svn:author" {
				status, description = "500 (status)", "Could not execute PROPPATCH."
				if code, _ := svn.ErrorCode(e); q.kind == "rev" && code == svn.ErrBadPropertyValue && c.name == "svn:date" {
					description = code.Error()
				}
			}
			changes = append(changes, c)
			wire := davxml.WireName(c.name)
			prefix := "C"
			if wire.Space == davxml.SVNProp {
				prefix = "S"
			}
			fmt.Fprintf(&tags, "<%s:%s/>", prefix, wire.Local)
		}
	}
	if len(changes) == 0 {
		return svn.ErrIncorrectParams
	}
	// deadprops.c:234-288: only revision properties use the old-value CAS.
	for _, c := range changes {
		if description != "" {
			break
		}
		switch {
		case q.kind == "rev":
			e = q.ChangeRevProp(q.ctx, q.rev, c.name, c.value, c.old, !c.cas)
		case q.stub():
			e = q.txn.ChangeProperty(q.ctx, c.name, c.value)
		default:
			e = q.tree.ChangeNodeProp(q.ctx, "/"+q.name, c.name, c.value)
		}
		if e != nil {
			// deadprops.c:770-797 returns the detailed revprop error during rollback.
			code, _ := svn.ErrorCode(e)
			switch code {
			case svn.ErrFSPropBasevalueMismatch:
				status, description = "412 (status)", fmt.Sprintf("revprop '%s' has unexpected value in filesystem", c.name)
			case svn.ErrReposHookFailure, svn.ErrReposDisabledFeature:
				status, description = "500 (status)", e.Error()
			default:
				return e
			}
		}
	}
	u := publicURI(q.r.URL.Path)
	if q.kind == "rev" {
		u = fmt.Sprintf("%s/!svn/bln/%d", q.root, q.rev)
	}
	b := acquireBuffer()
	defer releaseBuffer(b)
	b.WriteString(declaration + `<D:multistatus xmlns:D="DAV:" xmlns:S="` + davxml.SVNProp + `" xmlns:C="` + davxml.Custom + `"><D:response>` + href(u) + `<D:propstat><D:prop>` + tags.String() + `</D:prop><D:status>HTTP/1.1 ` + status + `</D:status>`)
	if description != "" {
		b.WriteString("<D:responsedescription>\n" + escape(description) + "</D:responsedescription>")
	}
	b.WriteString("</D:propstat></D:response></D:multistatus>")
	q.send(http.StatusMultiStatus, xmlType, b)
	return nil
}
