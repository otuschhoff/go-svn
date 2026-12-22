package dav

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/internal/fsaccess"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
)

func (q *request) lockHeaders(l *svn.Lock) {
	q.w.Header().Set(davxml.CreationDate, svn.FormatDate(l.CreationDate))
	q.w.Header().Set(davxml.LockOwner, l.Owner)
}

// mod_dav_svn/lock.c:70-104. DAV:owner is the comment, not the username.
func activeLock(l *svn.Lock, depth string) string {
	timeout := "Infinite"
	if !l.ExpirationDate.IsZero() {
		timeout = fmt.Sprintf("Second-%d", max(0, l.ExpirationDate.Unix()-time.Now().Unix()))
	}
	owner := ""
	if l.IsDAVComment {
		owner = l.Comment
	} else if l.Comment != "" {
		owner = "<D:owner>" + escape(l.Comment) + "</D:owner>"
	}
	return "<D:activelock><D:locktype><D:write/></D:locktype><D:lockscope><D:exclusive/></D:lockscope><D:depth>" + depth + "</D:depth>" + owner + "<D:timeout>" + timeout + "</D:timeout><D:locktoken>" + href(l.Token) + "</D:locktoken></D:activelock>"
}

// lock.c:331-346,456-466,791-860,906-969,1044-1075.
func (q *request) lockRequest() error {
	if q.kind != "" {
		return httpError(400)
	}
	if q.repository.Username() == "" {
		return httpError(501)
	}
	h := q.r.Header
	options := h.Get(davxml.Options)
	old, err := q.GetLock(q.ctx, q.name)
	if err != nil {
		return errctx.Wrap("read current lock", err)
	}
	p := "/" + q.name
	if q.r.Method == "UNLOCK" {
		return q.unlock(p, old, strings.Contains(options, "lock-break"))
	}
	return q.acquireLock(p, old, strings.Contains(options, "lock-steal"))
}

func (q *request) acquireLock(p string, old *svn.Lock, steal bool) error {
	h := q.r.Header
	depth := h.Get(davxml.Depth)
	if depth == "" {
		depth = "infinity"
	}
	if depth != "0" && depth != "infinity" {
		return httpError(400)
	}
	var x lockInfo
	err := q.decode(&x)
	refresh := errors.Is(err, io.EOF)
	if !refresh && (err != nil || x.Scope.Exclusive == nil || x.Type.Write == nil) {
		return httpError(400)
	}
	client := strings.HasPrefix(q.r.UserAgent(), "SVN/")
	if err = q.checkLockCondition(p, old, client, refresh); err != nil {
		return err
	}
	if err = q.checkLockTarget(); err != nil {
		return err
	}
	target := fsaccess.LockTarget{Revision: svn.InvalidRevnum}
	token, comment := fsaccess.NewLockToken(), ""
	if refresh {
		token, comment, steal, depth = old.Token, old.Comment, true, "0"
		target.DAVComment = old.IsDAVComment
	} else {
		if v := h.Get(davxml.VersionName); v != "" {
			// svn_types.h:398 SVN_STR_TO_REV uses atol, including its zero default.
			var n int64
			_, _ = fmt.Sscanf(v, "%d", &n)
			target.Revision = svn.Revnum(n)
		}
		comment, target.DAVComment = x.comment(client)
	}
	expires := lockExpiration(h.Get("Timeout"))
	l, err := q.repository.Lock(fsaccess.WithLockTarget(q.ctx, target), p, token, q.repository.Username(), comment, expires, steal)
	if err = q.lockError(err, p, target.Revision, client); err != nil {
		return err
	}
	q.lockHeaders(l)
	if !refresh {
		q.w.Header().Set(davxml.LockToken, "<"+l.Token+">")
	}
	b := acquireBuffer()
	defer releaseBuffer(b)
	b.WriteString(declaration + `<D:prop xmlns:D="DAV:"><D:lockdiscovery>` + activeLock(l, depth) + "</D:lockdiscovery></D:prop>")
	q.send(http.StatusOK, xmlType, b)
	return nil
}

func (q *request) unlock(p string, old *svn.Lock, breakLock bool) error {
	if old == nil || q.r.Header.Get(davxml.LockToken) != "<"+old.Token+">" {
		return httpError(400)
	}
	q.lockHeaders(old)
	if err := q.repository.Unlock(q.ctx, p, old.Token, breakLock); err != nil {
		if code, _ := svn.ErrorCode(err); code == svn.ErrFSLockOwnerMismatch {
			return &svn.Error{Code: code, Message: fmt.Sprintf("User '%s' is trying to use a lock owned by '%s' in filesystem '%s'", q.repository.Username(), old.Owner, q.uuid)}
		}
		return errctx.Wrap("unlock path", err)
	}
	q.w.WriteHeader(204)
	return nil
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

func (x *lockInfo) comment(client bool) (string, bool) {
	if x.Owner == nil {
		return "", false
	}
	if client {
		return x.Owner.Text, false
	}
	comment := escape(x.Owner.Text)
	if x.Owner.Href != nil {
		comment = "<ns0:href>" + escape(*x.Owner.Href) + "</ns0:href>"
	}
	return `<ns0:owner xmlns:ns0="DAV:">` + comment + "</ns0:owner>", true
}

func (q *request) checkLockCondition(p string, old *svn.Lock, client, refresh bool) error {
	if q.r.Header.Get("If") == "" {
		if refresh {
			return httpError(400)
		}
		return nil
	}
	tokens, e := q.tokens(p, lockList{})
	if e != nil {
		return httpError(400)
	}
	if client || old == nil || tokens[p] != old.Token || old.Owner != q.repository.Username() {
		return httpError(412)
	}
	return nil
}

func (q *request) checkLockTarget() error {
	kind, err := q.CheckPath(q.ctx, q.name, q.youngest)
	if err != nil {
		return errctx.Wrap("check lock target", err)
	}
	if kind == svn.NodeNone {
		return httpError(405)
	}
	if kind == svn.NodeDir && q.name == "" {
		return &svn.Error{Code: svn.ErrFSNotFile, Message: fmt.Sprintf("'/' is not a file in filesystem '%s'", q.uuid)}
	}
	return nil
}

func lockExpiration(timeout string) time.Time {
	var expires time.Time
	for v := range strings.SplitSeq(timeout, ",") {
		v = strings.TrimSpace(v)
		if v == "Infinite" {
			break
		}
		if s, ok := strings.CutPrefix(v, "Second-"); ok {
			if n, e := strconv.ParseUint(s, 10, 32); e == nil {
				expires = time.Unix(time.Now().Unix()+int64(n), 0)
				break
			}
		}
	}
	return expires
}

func (q *request) lockError(err error, p string, rev svn.Revnum, client bool) error {
	code, _ := svn.ErrorCode(err)
	switch code { //nolint:exhaustive // only LOCK-specific SVN errors need DAV translations
	case svn.ErrFSNoSuchRevision:
		q.rev = rev
		return errctx.Wrap("lock revision", err)
	case svn.ErrFSOutOfDate:
		return &svn.Error{Code: code, Message: fmt.Sprintf("Lock failed: newer version of '%s' exists", p)}
	case svn.ErrFSNotFile:
		return &svn.Error{Code: code, Message: fmt.Sprintf("'%s' is not a file in filesystem '%s'", p, q.uuid)}
	case svn.ErrFSPathAlreadyLocked:
		old, e := q.GetLock(q.ctx, q.name)
		if e != nil {
			return errctx.Wrap("read conflicting lock", e)
		}
		if old == nil || !client {
			return httpError(423)
		}
		return &svn.Error{Code: code, Message: fmt.Sprintf("Path '%s' is already locked by user '%s' in filesystem '%s'", p, old.Owner, q.uuid)}
	case svn.ErrReposPostLockHookFailed: // The lock exists; the client must receive its token.
		return nil
	default:
		return errctx.Wrap("lock path", err)
	}
}
