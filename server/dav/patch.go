package dav

import (
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"net/http"
	"strings"

	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/props"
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

type propertyUpdate struct {
	XMLName xml.Name `xml:"DAV: propertyupdate"`
	Ops     []struct {
		XMLName xml.Name
		Prop    struct {
			Items []element `xml:",any"`
		} `xml:"DAV: prop"`
	} `xml:",any"`
}

// propChange sets or, with a nil value, removes a property. cas makes it conditional on old.
type propChange struct {
	name       string
	value, old []byte
	cas        bool
}

func (q *request) patch() error {
	var update propertyUpdate
	e := q.decodeProperties(&update)
	if e != nil || q.started {
		return e
	}
	changes, e := update.changes()
	if e != nil {
		return e
	}
	var tags strings.Builder
	status, description := "200 OK", ""
	for _, c := range changes {
		if rejection := q.rejectChange(c); rejection != "" {
			status, description = "500 (status)", rejection
		}
		writePropTag(&tags, c.name)
	}
	if description == "" {
		status, description, e = q.applyChanges(changes)
		if e != nil {
			return e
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

func (u *propertyUpdate) changes() ([]propChange, error) {
	var changes []propChange
	for _, op := range u.Ops {
		if op.XMLName.Space != davxml.DAV || op.XMLName.Local != "set" && op.XMLName.Local != "remove" {
			return nil, svn.ErrIncorrectParams
		}
		for _, x := range op.Prop.Items {
			c, e := x.change(op.XMLName.Local == "set")
			if e != nil {
				return nil, e
			}
			changes = append(changes, c)
		}
	}
	if len(changes) == 0 {
		return nil, svn.ErrIncorrectParams
	}
	return changes, nil
}

func (x element) change(set bool) (propChange, error) {
	c := propChange{name: davxml.PropertyName(x.XMLName), cas: x.Old != nil}
	if c.name == "" {
		return c, svn.ErrIncorrectParams
	}
	var e error
	if set {
		c.value, e = x.value()
		if e != nil {
			return c, e
		}
		if c.value == nil && !c.cas {
			return c, svn.ErrIncorrectParams
		}
	}
	if c.cas {
		c.old, e = x.Old.value()
	}
	return c, e
}

// rejectChange returns the response description for an invalid change, or an empty string.
func (q *request) rejectChange(c propChange) string {
	// deadprops.c:172-182; libsvn_repos/fs-wrap.c:294-339.
	e := repos.ValidateWriteProp(c.name, c.value)
	if e == nil && q.tree != nil && c.name == props.Mergeinfo && c.value != nil {
		_, e = mergeinfo.Parse(string(c.value))
		if bytes.IndexByte(c.value, 0) >= 0 {
			e = svn.ErrMergeinfoParseError
		}
	}
	if e == nil && (!q.stub() || c.name != "svn:author") {
		return ""
	}
	if code, _ := svn.ErrorCode(e); q.kind == "rev" && code == svn.ErrBadPropertyValue && c.name == props.Date {
		return code.Error()
	}
	return "Could not execute PROPPATCH."
}

func writePropTag(tags *strings.Builder, name string) {
	wire := davxml.WireName(name)
	prefix := byte('C')
	if wire.Space == davxml.SVNProp {
		prefix = 'S'
	}
	tags.WriteByte('<')
	tags.WriteByte(prefix)
	tags.WriteByte(':')
	tags.WriteString(wire.Local)
	tags.WriteString("/>")
}

// applyChanges stops at the first failure. Failures the client can act on become the
// returned status and description.
func (q *request) applyChanges(changes []propChange) (string, string, error) {
	for _, c := range changes {
		e := q.applyChange(c)
		if e == nil {
			continue
		}
		// deadprops.c:770-797 returns the detailed revprop error during rollback.
		code, _ := svn.ErrorCode(e)
		switch code { //nolint:exhaustive // other errors fail the whole request
		case svn.ErrFSPropBasevalueMismatch:
			return "412 (status)", fmt.Sprintf("revprop '%s' has unexpected value in filesystem", c.name), nil
		case svn.ErrReposHookFailure, svn.ErrReposDisabledFeature:
			return "500 (status)", e.Error(), nil
		default:
			return "", "", e
		}
	}
	return "200 OK", "", nil
}

func (q *request) applyChange(c propChange) error {
	switch {
	case q.kind == "rev":
		// deadprops.c:234-288: only revision properties use the old-value CAS.
		return q.ChangeRevProp(q.ctx, q.rev, c.name, c.value, c.old, !c.cas)
	case q.stub():
		return q.txn.ChangeProperty(q.ctx, c.name, c.value)
	default:
		return q.tree.ChangeNodeProp(q.ctx, "/"+q.name, c.name, c.value)
	}
}
