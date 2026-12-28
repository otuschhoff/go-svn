package dav

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	resourceKindRev = "rev"
	baselinePath    = "/!svn/bln/"
	revnumBase      = 10

	propOpSet          = "set"
	propOpRemove       = "remove"
	propAttrEncoding   = "encoding"
	propEncodingBase64 = "base64"
	propPrefixSVN      = byte('S')
	propPrefixCustom   = byte('C')

	// mod_dav_svn formats non-200 Multi-Status <D:status> lines with the
	// literal "(status)" placeholder rather than HTTP reason phrases.
	davStatusOK                 = "200 OK"
	davStatusPreconditionFailed = "412 (status)"
	davStatusInternalError      = "500 (status)"

	proppatchFailedMsg    = "Could not execute PROPPATCH."
	unknownEncodingMsg    = "Unknown property encoding"
	livePropertyModifyMsg = "Cannot modify live property"

	proppatchHeader          = declaration + `<D:multistatus xmlns:D="DAV:" xmlns:S="` + davxml.SVNProp + `" xmlns:C="` + davxml.Custom + `"><D:response>`
	davHrefOpen              = "<D:href>"
	davHrefClosePropOpen     = "</D:href><D:propstat><D:prop>"
	davPropCloseStatusOpen   = "</D:prop><D:status>HTTP/1.1 "
	davStatusClose           = "</D:status>"
	davRespDescOpen          = "<D:responsedescription>\n"
	davRespDescClose         = "</D:responsedescription>"
	davMultiStatusClose      = "</D:propstat></D:response></D:multistatus>"
	davEmptyTagClose         = "/>"
	proppatchRollbackTimeout = 5 * time.Second
)

// deadprops.c:463-561. An absent value is distinct from an empty string.
func (x *element) value() ([]byte, error) {
	if x == nil {
		return nil, nil
	}
	var absent bool
	var encoding string
	for _, a := range x.Attrs {
		// Only honor Subversion DAV attributes (V: or unprefixed) so unrelated
		// namespaced attributes cannot trigger property decoding errors.
		if a.Name.Space != davxml.DAVSVN && a.Name.Space != "" {
			continue
		}
		switch a.Name.Local {
		case davxml.Absent:
			absent = true
		case propAttrEncoding:
			encoding = a.Value
		}
	}
	// Check absent before encoding regardless of XML attribute order (deadprops.c:475-496).
	if absent {
		return nil, nil
	}
	if encoding != "" {
		if encoding != propEncodingBase64 {
			// mod_dav_svn deadprops.c:493 returns 500 for unknown property encodings.
			return nil, davError{http.StatusInternalServerError, unknownEncodingMsg}
		}
		v, e := base64.StdEncoding.DecodeString(x.Text)
		if e != nil {
			return nil, svn.ErrIncorrectParams
		}
		return v, nil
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
	if e := q.decodeProperties(&update); e != nil {
		if errors.Is(e, io.EOF) {
			return svn.ErrIncorrectParams
		}
		return e
	}
	changes, e := update.changes()
	if e != nil {
		return e
	}
	status, description := davStatusOK, ""
	for _, c := range changes {
		if err := q.ctx.Err(); err != nil {
			return err
		}
		rejection, rejectErr := q.rejectChange(c)
		if rejectErr != nil {
			return rejectErr
		}
		if rejection != "" {
			status, description = davStatusInternalError, rejection
			break
		}
	}
	if description == "" {
		status, description, e = q.applyChanges(changes)
		if e != nil {
			return e
		}
	}
	var u string
	if q.kind == resourceKindRev {
		u = q.root + baselinePath + strconv.FormatInt(int64(q.rev), revnumBase)
	} else {
		u = publicURI(q.r.URL.Path)
	}
	b := acquireBuffer()
	defer releaseBuffer(b)
	b.WriteString(proppatchHeader)
	b.WriteString(davHrefOpen)
	b.WriteString(escape(u))
	b.WriteString(davHrefClosePropOpen)
	for _, c := range changes {
		// element.change already validated safePropTag for both c.name and WireName(c.name).Local.
		wire := davxml.WireName(c.name)
		prefix := propPrefixCustom
		if wire.Space == davxml.SVNProp {
			prefix = propPrefixSVN
		}
		b.WriteByte('<')
		b.WriteByte(prefix)
		b.WriteByte(':')
		b.WriteString(wire.Local)
		b.WriteString(davEmptyTagClose)
	}
	b.WriteString(davPropCloseStatusOpen)
	b.WriteString(status)
	b.WriteString(davStatusClose)
	if description != "" {
		b.WriteString(davRespDescOpen)
		b.WriteString(escape(description))
		b.WriteString(davRespDescClose)
	}
	b.WriteString(davMultiStatusClose)
	q.send(http.StatusMultiStatus, xmlType, b)
	return nil
}

func (u *propertyUpdate) changes() ([]propChange, error) {
	total := 0
	for i := range u.Ops {
		op := &u.Ops[i]
		if op.XMLName.Space != davxml.DAV || op.XMLName.Local != propOpSet && op.XMLName.Local != propOpRemove {
			return nil, svn.ErrIncorrectParams
		}
		total += len(op.Prop.Items)
	}
	if total == 0 {
		return nil, svn.ErrIncorrectParams
	}
	changes := make([]propChange, 0, total)
	for i := range u.Ops {
		op := &u.Ops[i]
		isSet := op.XMLName.Local == propOpSet
		for j := range op.Prop.Items {
			c, e := op.Prop.Items[j].change(isSet)
			if e != nil {
				return nil, e
			}
			changes = append(changes, c)
		}
	}
	return changes, nil
}

func (x *element) change(set bool) (propChange, error) {
	if x.XMLName.Space == davxml.DAV {
		return propChange{}, davError{http.StatusConflict, livePropertyModifyMsg}
	}
	c := propChange{name: davxml.PropertyName(x.XMLName), cas: x.Old != nil}
	// Reject both empty/unsafe property names and smuggled __svn_colon__ names
	// (e.g. <C:svn__svn_colon__1bad> -> "svn:1bad") whose WireName local part
	// ("1bad") would emit invalid <S:1bad/> XML in 207 Multi-Status responses.
	if !davxml.ValidPropertyTag(c.name) || !davxml.ValidPropertyTag(davxml.WireName(c.name).Local) {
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

const (
	davMergeinfoLeadingSpace = " \t\v\f\r"
	maxDAVMergeRevDigits     = 10
	maxDAVMergeRangesPerLine = 1 << 17
)

type davMergeRange struct {
	start       int32
	end         int32
	inheritable bool
}

// rejectChange returns the response description for an invalid change, or an empty string.
func (q *request) rejectChange(c propChange) (string, error) {
	// deadprops.c:172-182; libsvn_repos/fs-wrap.c:294-339.
	var e error
	if q.tree != nil && c.name == props.Mergeinfo && c.value != nil {
		if bytes.IndexByte(c.value, 0) >= 0 {
			e = svn.ErrMergeinfoParseError
		} else if e = validateDAVMergeinfo(q.ctx, string(c.value)); errors.Is(e, context.Canceled) || errors.Is(e, context.DeadlineExceeded) {
			return "", e
		}
	}
	if e == nil {
		e = repos.ValidateWriteProp(c.name, c.value)
	}
	if e == nil && (!q.stub() || c.name != props.Author) {
		return "", nil
	}
	if code, _ := svn.ErrorCode(e); q.kind == resourceKindRev && code == svn.ErrBadPropertyValue && c.name == props.Date {
		return code.Error(), nil
	}
	return proppatchFailedMsg, nil
}

// validateDAVMergeinfo validates svn:mergeinfo syntax per Apache Subversion
// 1.15.0 libsvn_subr/mergeinfo.c (svn_mergeinfo_parse) using a single reused
// per-line scratch slice with context cancellation checks and range bounds.
func validateDAVMergeinfo(ctx context.Context, value string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if value == "" {
		return nil
	}
	var ranges []davMergeRange
	for rest := value; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, after, hadLF := strings.Cut(rest, "\n")
		if err := validateDAVMergeinfoLine(ctx, line, hadLF, &ranges); err != nil {
			return err
		}
		if !hadLF || after == "" {
			return nil
		}
		rest = after
	}
}

func validateDAVMergeinfoLine(ctx context.Context, line string, hadLF bool, ranges *[]davMergeRange) error {
	if hadLF && strings.HasSuffix(line, ",") {
		line = line[:len(line)-1]
	}
	sep := strings.LastIndexByte(line, ':')
	if sep < 0 {
		return svn.ErrMergeinfoParseError
	}
	rawPath, rawRanges := line[:sep], line[sep+1:]
	if strings.IndexByte(rawPath, 0) >= 0 || hasDAVMergeinfoDotSegment(rawPath) {
		return svn.ErrMergeinfoParseError
	}
	rawRanges = strings.TrimLeft(rawRanges, davMergeinfoLeadingSpace)
	if rawRanges == "" {
		return svn.ErrMergeinfoParseError
	}
	dst := (*ranges)[:0]
	for field := range strings.SplitSeq(rawRanges, ",") {
		if err := ctx.Err(); err != nil {
			return err
		}
		next, ok := parseDAVMergeRange(field)
		if !ok {
			return svn.ErrMergeinfoParseError
		}
		var err error
		dst, err = pushDAVMergeRange(ctx, dst, next)
		if err != nil {
			return err
		}
	}
	dst, err := compactDAVMergeRanges(ctx, dst)
	if err != nil {
		return err
	}
	if len(dst) > maxDAVMergeRangesPerLine {
		return svn.ErrMergeinfoParseError
	}
	*ranges = dst
	return nil
}

func hasDAVMergeinfoDotSegment(rawPath string) bool {
	for seg := range strings.SplitSeq(rawPath, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

func pushDAVMergeRange(ctx context.Context, dst []davMergeRange, next davMergeRange) ([]davMergeRange, error) {
	if len(dst) > 0 {
		last := &dst[len(dst)-1]
		if next.start < last.end && last.start < next.end && next.inheritable != last.inheritable {
			return nil, svn.ErrMergeinfoParseError
		}
		if next.inheritable == last.inheritable && next.start <= last.end && last.start <= next.end {
			last.start = min(last.start, next.start)
			last.end = max(last.end, next.end)
			return dst, nil
		}
	}
	dst = append(dst, next)
	if len(dst) >= maxDAVMergeRangesPerLine*2 {
		var err error
		dst, err = compactDAVMergeRanges(ctx, dst)
		if err != nil {
			return nil, err
		}
		if len(dst) > maxDAVMergeRangesPerLine {
			return nil, svn.ErrMergeinfoParseError
		}
	}
	return dst, nil
}

func parseDAVMergeRange(field string) (davMergeRange, bool) {
	inheritable := !strings.HasSuffix(field, "*")
	trimmed := strings.TrimSuffix(field, "*")
	first, last, paired := strings.Cut(trimmed, "-")
	start, ok := parseDAVMergeRev(first)
	if !ok {
		return davMergeRange{}, false
	}
	end := start
	if paired {
		end, ok = parseDAVMergeRev(last)
		if !ok || end <= start {
			return davMergeRange{}, false
		}
	}
	return davMergeRange{start: start - 1, end: end, inheritable: inheritable}, true
}

func parseDAVMergeRev(field string) (int32, bool) {
	if field == "" || len(field) > maxDAVMergeRevDigits || field[0] < '0' || field[0] > '9' {
		return 0, false
	}
	n, err := strconv.ParseInt(field, revnumBase, 64)
	if err != nil || n <= 0 || n > math.MaxInt32 {
		return 0, false
	}
	return int32(n), true
}

func compactDAVMergeRanges(ctx context.Context, ranges []davMergeRange) ([]davMergeRange, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ranges) < 2 {
		return ranges, nil
	}
	slices.SortFunc(ranges, func(a, b davMergeRange) int {
		return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.end, b.end))
	})
	var maxInh, maxNonInh int32
	out := ranges[:0]
	for _, r := range ranges {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if r.inheritable {
			if maxNonInh > r.start {
				return nil, svn.ErrMergeinfoParseError
			}
			maxInh = max(maxInh, r.end)
		} else {
			if maxInh > r.start {
				return nil, svn.ErrMergeinfoParseError
			}
			maxNonInh = max(maxNonInh, r.end)
		}
		if n := len(out); n > 0 && out[n-1].inheritable == r.inheritable && r.start <= out[n-1].end {
			out[n-1].end = max(out[n-1].end, r.end)
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

// applyChanges applies all property changes atomically per RFC 4918 §9.2 and
// mod_dav_svn deadprops.c:770-797, rolling back earlier changes in the batch on
// failure. Failures the client can act on become the returned status and description.
func (q *request) applyChanges(changes []propChange) (string, string, error) {
	var prior svn.Props
	if len(changes) > 1 {
		var err error
		if prior, err = q.currentProps(); err != nil {
			return "", "", err
		}
	}
	for i, c := range changes {
		e := q.ctx.Err()
		if e == nil {
			e = q.applyChange(q.ctx, c)
		}
		if e == nil {
			continue
		}
		if i > 0 {
			q.rollbackChanges(changes[:i], prior)
		}
		// Match mod_dav_svn deadprops.c:770-797 detailed revprop error strings.
		code, _ := svn.ErrorCode(e)
		switch code { //nolint:exhaustive // other errors fail the whole request
		case svn.ErrFSPropBasevalueMismatch:
			return davStatusPreconditionFailed, fmt.Sprintf("revprop '%s' has unexpected value in filesystem", c.name), nil
		case svn.ErrReposHookFailure, svn.ErrReposDisabledFeature:
			return davStatusInternalError, e.Error(), nil
		default:
			return "", "", e
		}
	}
	return davStatusOK, "", nil
}

func (q *request) currentProps() (svn.Props, error) {
	switch {
	case q.kind == resourceKindRev:
		if q.Session == nil {
			return nil, svn.ErrIncorrectParams
		}
		return q.RevProps(q.ctx, q.rev)
	case q.stub():
		if q.txn == nil {
			return nil, svn.ErrFSNotFound
		}
		return q.txn.Properties(q.ctx)
	default:
		if q.tree == nil {
			return nil, svn.ErrFSNotFound
		}
		return q.tree.NodeProps(q.ctx, "/"+q.name)
	}
}

// rollbackChanges restores properties modified before a mid-batch failure using
// a bounded detached context so client disconnects do not leave partial state.
func (q *request) rollbackChanges(applied []propChange, prior svn.Props) {
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(q.ctx), proppatchRollbackTimeout)
	defer cancel()
	restored := make(map[string]struct{}, len(applied))
	for _, c := range slices.Backward(applied) {
		if _, ok := restored[c.name]; ok {
			continue
		}
		restored[c.name] = struct{}{}
		// Best-effort rollback: the primary failure is already being returned to the client.
		_ = q.applyChange(rollbackCtx, propChange{name: c.name, value: prior[c.name]})
	}
}

func (q *request) applyChange(ctx context.Context, c propChange) error {
	switch {
	case q.kind == resourceKindRev:
		if q.Session == nil {
			return svn.ErrIncorrectParams
		}
		// deadprops.c:234-288: only revision properties use the old-value CAS.
		return q.ChangeRevProp(ctx, q.rev, c.name, c.value, c.old, !c.cas)
	case q.stub():
		if q.txn == nil {
			return svn.ErrFSNotFound
		}
		return q.txn.ChangeProperty(ctx, c.name, c.value)
	default:
		if q.tree == nil {
			return svn.ErrFSNotFound
		}
		return q.tree.ChangeNodeProp(ctx, "/"+q.name, c.name, c.value)
	}
}
