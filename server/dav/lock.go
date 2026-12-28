package dav

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/internal/fsaccess"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	davMethodUnlock        = "UNLOCK"
	davHeaderIf            = "If"
	davHeaderTimeout       = "Timeout"
	davDepthZero           = "0"
	davDepthInfinity       = "infinity"
	davTimeoutInfinite     = "Infinite"
	davTimeoutSecondPrefix = "Second-"
	davOptionLockBreak     = "lock-break"
	davOptionLockSteal     = "lock-steal"
	svnUserAgentPrefix     = "SVN/"
	lockTimeoutBits        = 32

	davLockPropHeader        = declaration + `<D:prop xmlns:D="DAV:"><D:lockdiscovery>`
	davLockPropFooter        = "</D:lockdiscovery></D:prop>"
	davActiveLockPrefix      = "<D:activelock><D:locktype><D:write/></D:locktype><D:lockscope><D:exclusive/></D:lockscope><D:depth>"
	davActiveLockDepthEnd    = "</D:depth>"
	davOwnerOpen             = "<D:owner>"
	davOwnerClose            = "</D:owner>"
	davActiveLockTimeoutOpen = "<D:timeout>"
	davActiveLockTimeoutEnd  = "</D:timeout><D:locktoken>"
	davActiveLockFooter      = "</D:locktoken></D:activelock>"
)

func (q *request) lockHeaders(l *svn.Lock) {
	if l == nil {
		return
	}
	q.w.Header().Set(davxml.CreationDate, svn.FormatDate(l.CreationDate))
	q.w.Header().Set(davxml.LockOwner, l.Owner)
}

// mod_dav_svn/lock.c:70-104. DAV:owner is the comment, not the username.
func writeActiveLock(b *bytes.Buffer, l *svn.Lock, depth string) {
	if l == nil {
		return
	}
	b.WriteString(davActiveLockPrefix)
	b.WriteString(depth)
	b.WriteString(davActiveLockDepthEnd)
	if l.IsDAVComment {
		b.WriteString(l.Comment)
	} else if l.Comment != "" {
		b.WriteString(davOwnerOpen)
		b.WriteString(escape(l.Comment))
		b.WriteString(davOwnerClose)
	}
	b.WriteString(davActiveLockTimeoutOpen)
	if l.ExpirationDate.IsZero() {
		b.WriteString(davTimeoutInfinite)
	} else {
		b.WriteString(davTimeoutSecondPrefix)
		var numBuf [24]byte
		b.Write(strconv.AppendInt(numBuf[:0], max(0, l.ExpirationDate.Unix()-time.Now().Unix()), revnumBase))
	}
	b.WriteString(davActiveLockTimeoutEnd)
	b.WriteString(davHrefOpen)
	b.WriteString(escape(l.Token))
	b.WriteString("</D:href>")
	b.WriteString(davActiveLockFooter)
}

func activeLock(l *svn.Lock, depth string) string {
	var b bytes.Buffer
	writeActiveLock(&b, l, depth)
	return b.String()
}

type lockInfo struct {
	XMLName xml.Name `xml:"DAV: lockinfo"`
	Scope   struct {
		Exclusive *struct{} `xml:"DAV: exclusive"`
	} `xml:"DAV: lockscope"`
	Type struct {
		Write *struct{} `xml:"DAV: write"`
	} `xml:"DAV: locktype"`
	Owner *struct {
		Text string  `xml:",chardata"`
		Href *string `xml:"DAV: href"`
	} `xml:"DAV: owner"`
}

// comment returns the lock comment and whether it is a DAV:owner element.
func (x *lockInfo) comment(svnClient bool) (string, bool) {
	if x == nil || x.Owner == nil {
		return "", false
	}
	if svnClient {
		return x.Owner.Text, false
	}
	comment := escape(x.Owner.Text)
	if x.Owner.Href != nil {
		comment = "<ns0:href>" + escape(*x.Owner.Href) + "</ns0:href>"
	}
	return `<ns0:owner xmlns:ns0="DAV:">` + comment + "</ns0:owner>", true
}

// lock.c:331-346,456-466,791-860,906-969,1044-1075.
func (q *request) lockRequest() error {
	if q.kind != "" {
		return httpError(http.StatusBadRequest)
	}
	if q.repository.Username() == "" {
		return httpError(http.StatusNotImplemented)
	}
	old, err := q.GetLock(q.ctx, q.name)
	if err != nil {
		return err
	}
	if q.r.Method == davMethodUnlock {
		return q.unlock(old)
	}
	return q.lock(old)
}

const canonicalOptionsHeader = "X-Svn-Options"

// isHTTPTokenChar reports whether b is an RFC 9110 §5.6.2 tchar, matching
// Apache httpd's !T_HTTP_TOKEN_STOP table in server/gen_test_char.c used by
// ap_find_token.
func isHTTPTokenChar(b byte) bool {
	if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') {
		return true
	}
	switch b {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	default:
		return false
	}
}

// hasDAVOption reports whether any X-SVN-Options header line contains want as an
// RFC 9110 HTTP token (delimited by any non-tchar byte such as whitespace,
// comma, or semicolon), matching Apache httpd ap_find_token. Using the
// pre-canonicalized MIME header key avoids per-call string allocation inside
// textproto.CanonicalMIMEHeaderKey.
func hasDAVOption(h http.Header, want string) bool {
	for _, line := range h.Values(canonicalOptionsHeader) {
		for i := 0; i < len(line); {
			for i < len(line) && !isHTTPTokenChar(line[i]) {
				i++
			}
			start := i
			for i < len(line) && isHTTPTokenChar(line[i]) {
				i++
			}
			if start < i && strings.EqualFold(line[start:i], want) {
				return true
			}
		}
	}
	return false
}

func (q *request) unlock(old *svn.Lock) error {
	h := q.r.Header
	if old == nil || h.Get(davxml.LockToken) != "<"+old.Token+">" {
		return httpError(http.StatusBadRequest)
	}
	q.lockHeaders(old)
	if err := q.repository.Unlock(q.ctx, "/"+q.name, old.Token, hasDAVOption(h, davOptionLockBreak)); err != nil {
		if code, _ := svn.ErrorCode(err); code == svn.ErrFSLockOwnerMismatch {
			return svn.NewError(code, fmt.Sprintf("User '%s' is trying to use a lock owned by '%s' in filesystem '%s'", q.repository.Username(), old.Owner, q.uuid))
		}
		return err
	}
	q.w.WriteHeader(http.StatusNoContent)
	return nil
}

func (q *request) lock(old *svn.Lock) error {
	h := q.r.Header
	p := "/" + q.name
	depth := h.Get(davxml.Depth)
	if depth == "" {
		depth = davDepthInfinity
	}
	if depth != davDepthZero && depth != davDepthInfinity {
		return httpError(http.StatusBadRequest)
	}
	var x lockInfo
	refresh, err := q.readLockInfo(&x)
	if err != nil {
		return err
	}
	client := strings.HasPrefix(q.r.UserAgent(), svnUserAgentPrefix)
	if err = q.checkLockCondition(p, old, client); err != nil {
		return err
	}
	if err = q.checkLockable(); err != nil {
		return err
	}
	target := fsaccess.LockTarget{Revision: svn.InvalidRevnum}
	token, steal := fsaccess.NewLockToken(), hasDAVOption(h, davOptionLockSteal)
	var comment string
	if refresh {
		if old == nil {
			return httpError(http.StatusPreconditionFailed)
		}
		token, comment, steal, depth = old.Token, old.Comment, true, davDepthZero
		target.DAVComment = old.IsDAVComment
	} else {
		if v := h.Get(davxml.VersionName); v != "" {
			target.Revision = parseSVNAtolRev(v)
		}
		comment, target.DAVComment = x.comment(client)
	}
	l, err := q.repository.Lock(fsaccess.WithLockTarget(q.ctx, target), p, token, q.repository.Username(), comment, lockExpiry(h.Values(davHeaderTimeout)), steal)
	if err = q.lockFailure(err, target.Revision, client); err != nil {
		return err
	}
	if l == nil {
		return httpError(http.StatusInternalServerError)
	}
	q.lockHeaders(l)
	if !refresh {
		q.w.Header().Set(davxml.LockToken, "<"+l.Token+">")
	}
	b := acquireBuffer()
	defer releaseBuffer(b)
	b.WriteString(davLockPropHeader)
	writeActiveLock(b, l, depth)
	b.WriteString(davLockPropFooter)
	q.send(http.StatusOK, xmlType, b)
	return nil
}

// readLockInfo decodes the request body. An empty body refreshes the lock named by the If header.
func (q *request) readLockInfo(x *lockInfo) (bool, error) {
	err := q.decode(x)
	if errors.Is(err, io.EOF) && q.r.Header.Get(davHeaderIf) != "" {
		return true, nil
	}
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return false, err
	}
	if err != nil || x.Scope.Exclusive == nil || x.Type.Write == nil {
		return false, httpError(http.StatusBadRequest)
	}
	return false, nil
}

// checkLockCondition accepts an If header only from the owner of the lock it names.
func (q *request) checkLockCondition(p string, old *svn.Lock, svnClient bool) error {
	if q.r.Header.Get(davHeaderIf) == "" {
		return nil
	}
	tokens, err := q.tokens(p, lockList{})
	if err != nil {
		return httpError(http.StatusBadRequest)
	}
	if svnClient || old == nil || tokens[p] != old.Token || old.Owner != q.repository.Username() {
		return httpError(http.StatusPreconditionFailed)
	}
	return nil
}

func (q *request) checkLockable() error {
	kind, err := q.CheckPath(q.ctx, q.name, q.youngest)
	if err != nil {
		return err
	}
	if kind == svn.NodeNone {
		return httpError(http.StatusMethodNotAllowed)
	}
	if kind == svn.NodeDir && q.name == "" {
		return svn.NewError(svn.ErrFSNotFile, fmt.Sprintf("'/' is not a file in filesystem '%s'", q.uuid))
	}
	return nil
}

// parseSVNAtolRev reproduces Apache's SVN_STR_TO_REV(str) macro
// (svn_types.h:398), which delegates to C atol: skip leading ASCII whitespace,
// accept an optional sign, parse leading decimal digits, default to 0 on
// non-numeric input, and saturate cleanly on int64 overflow without reflection.
func parseSVNAtolRev(v string) svn.Revnum {
	i := 0
	for i < len(v) && (v[i] == ' ' || v[i] == '\t' || v[i] == '\n' || v[i] == '\r' || v[i] == '\v' || v[i] == '\f') {
		i++
	}
	if i == len(v) {
		return 0
	}
	neg := false
	switch v[i] {
	case '-':
		neg = true
		i++
	case '+':
		i++
	}
	var acc uint64
	limit := uint64(math.MaxInt64)
	if neg {
		limit++
	}
	for i < len(v) && v[i] >= '0' && v[i] <= '9' {
		d := uint64(v[i] - '0')
		if acc > (limit-d)/revnumBase {
			if neg {
				return svn.Revnum(math.MinInt64)
			}
			return svn.Revnum(math.MaxInt64)
		}
		acc = acc*revnumBase + d
		i++
	}
	if neg {
		if acc == uint64(math.MaxInt64)+1 {
			return svn.Revnum(math.MinInt64)
		}
		return -svn.Revnum(acc)
	}
	return svn.Revnum(acc)
}

// lockExpiry returns the first usable value across Timeout header lines, or zero for no expiry.
func lockExpiry(timeouts []string) time.Time {
	for _, timeout := range timeouts {
		for v := range strings.SplitSeq(timeout, ",") {
			v = strings.TrimSpace(v)
			if v == davTimeoutInfinite {
				return time.Time{}
			}
			if s, ok := strings.CutPrefix(v, davTimeoutSecondPrefix); ok {
				if n, e := strconv.ParseUint(s, revnumBase, lockTimeoutBits); e == nil {
					return time.Unix(time.Now().Unix()+int64(n), 0)
				}
			}
		}
	}
	return time.Time{}
}

// lockFailure turns a Lock error into its public form. It returns nil when the lock was taken.
func (q *request) lockFailure(err error, rev svn.Revnum, svnClient bool) error {
	p := "/" + q.name
	code, _ := svn.ErrorCode(err)
	switch code { //nolint:exhaustive // other lock errors pass through unchanged
	case svn.ErrFSNoSuchRevision:
		q.rev = rev
		return err
	case svn.ErrFSOutOfDate:
		return svn.NewError(code, fmt.Sprintf("Lock failed: newer version of '%s' exists", p))
	case svn.ErrFSNotFile:
		return svn.NewError(code, fmt.Sprintf("'%s' is not a file in filesystem '%s'", p, q.uuid))
	case svn.ErrFSPathAlreadyLocked:
		old, e := q.GetLock(q.ctx, q.name)
		if e != nil {
			return e
		}
		if old == nil || !svnClient {
			return httpError(http.StatusLocked)
		}
		return svn.NewError(code, fmt.Sprintf("Path '%s' is already locked by user '%s' in filesystem '%s'", p, old.Owner, q.uuid))
	case svn.ErrReposPostLockHookFailed: // The lock exists; the client must receive its token.
		return nil
	default:
		return err
	}
}
