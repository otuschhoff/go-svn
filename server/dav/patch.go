package dav

import (
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"net/http"
	"strings"

	"github.com/otuschhoff/go-svn/internal/errctx"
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

type propChange struct {
	name       string
	value, old []byte
	cas        bool
}

func (x element) propChange(set bool) (propChange, error) {
	var e error
	c := propChange{name: davxml.PropertyName(x.XMLName), cas: x.Old != nil}
	if c.name == "" {
		return c, svn.ErrIncorrectParams
	}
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
		if e != nil {
			return c, e
		}
	}
	return c, nil
}

// deadprops.c:172-182; libsvn_repos/fs-wrap.c:294-339.
func (q *request) invalidPropDescription(c propChange) string {
	e := repos.ValidateWriteProp(c.name, c.value)
	if e == nil && q.tree != nil && c.name == "svn:mergeinfo" && c.value != nil {
		_, e = mergeinfo.Parse(string(c.value))
		if bytes.IndexByte(c.value, 0) >= 0 {
			e = svn.ErrMergeinfoParseError
		}
	}
	if e == nil && (!q.stub() || c.name != "svn:author") {
		return ""
	}
	if code, _ := svn.ErrorCode(e); q.kind == "rev" && code == svn.ErrBadPropertyValue && c.name == "svn:date" {
		return code.Error()
	}
	return "Could not execute PROPPATCH."
}

func (c propChange) writeTag(tags *strings.Builder) {
	wire := davxml.WireName(c.name)
	prefix := "C"
	if wire.Space == davxml.SVNProp {
		prefix = "S"
	}
	fmt.Fprintf(tags, "<%s:%s/>", prefix, wire.Local)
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
	var changes []propChange
	var tags strings.Builder
	var description string
	for _, op := range update.Ops {
		switch op.XMLName {
		case xml.Name{Space: davxml.DAV, Local: "set"}, xml.Name{Space: davxml.DAV, Local: "remove"}:
		default:
			return svn.ErrIncorrectParams
		}
		for _, x := range op.Prop.Items {
			c, err := x.propChange(op.XMLName.Local == "set")
			if err != nil {
				return err
			}
			if msg := q.invalidPropDescription(c); msg != "" {
				description = msg
			}
			changes = append(changes, c)
			c.writeTag(&tags)
		}
	}
	if len(changes) == 0 {
		return svn.ErrIncorrectParams
	}
	if description != "" {
		q.patchResponse(tags.String(), "500 (status)", description)
		return nil
	}
	return q.applyPropChanges(changes, tags.String())
}

// deadprops.c:234-288: only revision properties use the old-value CAS.
func (q *request) applyPropChanges(changes []propChange, tags string) error {
	for _, c := range changes {
		var e error
		switch {
		case q.kind == "rev":
			e = q.ChangeRevProp(q.ctx, q.rev, c.name, c.value, c.old, !c.cas)
		case q.stub():
			e = q.txn.ChangeProperty(q.ctx, c.name, c.value)
		default:
			e = q.tree.ChangeNodeProp(q.ctx, "/"+q.name, c.name, c.value)
		}
		if e == nil {
			continue
		}
		// deadprops.c:770-797 returns the detailed revprop error during rollback.
		code, _ := svn.ErrorCode(e)
		if code == svn.ErrFSPropBasevalueMismatch {
			q.patchResponse(tags, "412 (status)", fmt.Sprintf("revprop '%s' has unexpected value in filesystem", c.name))
			return nil
		}
		if code == svn.ErrReposHookFailure || code == svn.ErrReposDisabledFeature {
			q.patchResponse(tags, "500 (status)", e.Error())
			return nil
		}
		return errctx.Wrap("apply DAV property change", e)
	}
	q.patchResponse(tags, "200 OK", "")
	return nil
}

func (q *request) patchResponse(tags, status, description string) {
	u := publicURI(q.r.URL.Path)
	if q.kind == "rev" {
		u = fmt.Sprintf("%s/!svn/bln/%d", q.root, q.rev)
	}
	b := acquireBuffer()
	defer releaseBuffer(b)
	b.WriteString(declaration + `<D:multistatus xmlns:D="DAV:" xmlns:S="` + davxml.SVNProp + `" xmlns:C="` + davxml.Custom + `"><D:response>` + href(u) + `<D:propstat><D:prop>` + tags + `</D:prop><D:status>HTTP/1.1 ` + status + `</D:status>`)
	if description != "" {
		b.WriteString("<D:responsedescription>\n" + escape(description) + "</D:responsedescription>")
	}
	b.WriteString("</D:propstat></D:response></D:multistatus>")
	q.send(http.StatusMultiStatus, xmlType, b)
}
