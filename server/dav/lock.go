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
		return err
	}
	p := "/" + q.name
	if q.r.Method == "UNLOCK" {
		if old == nil || h.Get(davxml.LockToken) != "<"+old.Token+">" {
			return httpError(400)
		}
		q.lockHeaders(old)
		if err = q.repository.Unlock(q.ctx, p, old.Token, strings.Contains(options, "lock-break")); err != nil {
			if code, _ := svn.ErrorCode(err); code == svn.ErrFSLockOwnerMismatch {
				return svn.NewError(code, fmt.Sprintf("User '%s' is trying to use a lock owned by '%s' in filesystem '%s'", q.repository.Username(), old.Owner, q.uuid))
			}
			return err
		}
		q.w.WriteHeader(204)
		return nil
	}
	depth := h.Get(davxml.Depth)
	if depth == "" {
		depth = "infinity"
	}
	if depth != "0" && depth != "infinity" {
		return httpError(400)
	}
	var x struct {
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
	err = q.decode(&x)
	refresh := errors.Is(err, io.EOF)
	if refresh && h.Get("If") == "" {
		return httpError(400)
	}
	if !refresh && (err != nil || x.Scope.Exclusive == nil || x.Type.Write == nil) {
		return httpError(400)
	}
	client := strings.HasPrefix(q.r.UserAgent(), "SVN/")
	if refresh || h.Get("If") != "" {
		tokens, e := q.tokens(p, lockList{})
		if e != nil {
			return httpError(400)
		}
		if client || old == nil || tokens[p] != old.Token || old.Owner != q.repository.Username() {
			return httpError(412)
		}
	}
	kind, err := q.CheckPath(q.ctx, q.name, q.youngest)
	if err != nil {
		return err
	}
	if kind == svn.NodeNone {
		return httpError(405)
	}
	if kind == svn.NodeDir && q.name == "" {
		return svn.NewError(svn.ErrFSNotFile, fmt.Sprintf("'/' is not a file in filesystem '%s'", q.uuid))
	}
	target := fsaccess.LockTarget{Revision: svn.InvalidRevnum}
	token, comment, steal := fsaccess.NewLockToken(), "", strings.Contains(options, "lock-steal")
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
		if x.Owner != nil {
			comment = x.Owner.Text
			if !client {
				target.DAVComment = true
				comment = escape(comment)
				if x.Owner.Href != nil {
					comment = "<ns0:href>" + escape(*x.Owner.Href) + "</ns0:href>"
				}
				comment = `<ns0:owner xmlns:ns0="DAV:">` + comment + "</ns0:owner>"
			}
		}
	}
	var expires time.Time
	for v := range strings.SplitSeq(h.Get("Timeout"), ",") {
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
	l, err := q.repository.Lock(fsaccess.WithLockTarget(q.ctx, target), p, token, q.repository.Username(), comment, expires, steal)
	code, _ := svn.ErrorCode(err)
	switch code {
	case svn.ErrFSNoSuchRevision:
		q.rev = target.Revision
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
		if old == nil || !client {
			return httpError(423)
		}
		return svn.NewError(code, fmt.Sprintf("Path '%s' is already locked by user '%s' in filesystem '%s'", p, old.Owner, q.uuid))
	case svn.ErrReposPostLockHookFailed: // The lock exists; the client must receive its token.
	default:
		if err != nil {
			return err
		}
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
