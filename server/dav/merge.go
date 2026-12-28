package dav

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/fsaccess"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server/authz"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	davMethodDelete          = "DELETE"
	resourceKindWBL          = "wbl"
	resourceKindAct          = "act"
	resourceKindVTxn         = "vtxn"
	davOptionReleaseLocks    = "release-locks"
	davOptionNoMergeResponse = "no-merge-response"
	davVCCDefaultPath        = "/!svn/vcc/default"
	davVersionPathPrefix     = "/!svn/ver/"
	davInvalidLockTokenChars = "\r\n\x00|<>"
	minIfConditionLen        = 3 // "<x>": enclosing angle brackets plus at least one token byte

	postCommitTimeout = 30 * time.Second

	mergeSourceErrMsg         = "MERGE can only be performed using an activity or transaction resource as the source"
	mergeResponseHeader       = declaration + `<D:merge-response xmlns:D="DAV:" xmlns:S="svn:"><D:updated-set><D:response>`
	mergeResponseBaselineProp = `</D:href><D:propstat><D:prop><D:resourcetype><D:baseline/></D:resourcetype>`
	mergePostCommitErrOpen    = "<S:post-commit-err>"
	mergePostCommitErrClose   = "</S:post-commit-err>"
	mergeVersionNameOpen      = "<D:version-name>"
	mergeVersionNameClose     = "</D:version-name>"
	mergeCreationDateOpen     = "<D:creationdate>"
	mergeCreationDateClose    = "</D:creationdate>"
	mergeAuthorOpen           = "<D:creator-displayname>"
	mergeAuthorClose          = "</D:creator-displayname>"
	mergePropsEnd             = `</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`
	mergeResponseFooter       = `</D:updated-set></D:merge-response>`
	mergeChangeOpen           = "<D:response><D:href>"
	mergeChangePropOpen       = "</D:href><D:propstat><D:prop><D:resourcetype>"
	mergeCollectionTag        = "<D:collection/>"
	mergeChangeCheckedInOpen  = "</D:resourcetype><D:checked-in><D:href>"
	mergeChangeCheckedInClose = "</D:href></D:checked-in>"
)

type lockList struct {
	Locks []struct {
		Path  string `xml:"lock-path"`
		Token string `xml:"lock-token"`
	} `xml:"lock"`
}

// version.c:1250-1390; repos.c:4380-4399. SVN sends tagged If lists on
// edits, and paths relative to the request target in the MERGE/DELETE body.
func (q *request) tokens(p string, list lockList) (map[string]string, error) {
	tokens := make(map[string]string, len(list.Locks))
	for _, l := range list.Locks {
		if err := q.ctx.Err(); err != nil {
			return nil, err
		}
		if !valid(l.Path) || strings.HasPrefix(l.Path, "/") {
			return nil, svn.ErrIncorrectParams
		}
		tokens[path.Join(p, l.Path)] = strings.TrimSpace(l.Token)
	}
	if e := q.addIfTokens(p, tokens); e != nil {
		return nil, e
	}
	for name, t := range tokens {
		if err := q.ctx.Err(); err != nil {
			return nil, err
		}
		if strings.ContainsAny(t, davInvalidLockTokenChars) {
			return nil, svn.ErrIncorrectParams
		}
		if !q.allowed(name, authz.Write) {
			return nil, svn.ErrAuthzUnwritable
		}
	}
	return tokens, nil
}

// addIfTokens reads the If header. A list without a tag applies to p.
func (q *request) addIfTokens(p string, tokens map[string]string) error {
	lines := q.r.Header.Values(davHeaderIf)
	if len(lines) == 0 {
		return nil
	}
	var s string
	if len(lines) == 1 {
		s = strings.TrimSpace(lines[0])
	} else {
		s = strings.TrimSpace(strings.Join(lines, " "))
	}
	for s != "" {
		name := p
		if strings.HasPrefix(s, "<") {
			tag, rest, ok := strings.Cut(s[1:], ">")
			if !ok {
				return svn.ErrIncorrectParams
			}
			a, e := q.target(tag)
			if e != nil {
				return e
			}
			name = "/" + a.name
			s = strings.TrimSpace(rest)
		}
		if !strings.HasPrefix(s, "(") {
			return svn.ErrIncorrectParams
		}
		condition, rest, ok := strings.Cut(s[1:], ")")
		condition = strings.TrimSpace(condition)
		if !ok || len(condition) < minIfConditionLen || condition[0] != '<' || condition[len(condition)-1] != '>' {
			return svn.ErrIncorrectParams
		}
		tokens[name] = condition[1 : len(condition)-1]
		s = strings.TrimSpace(rest)
	}
	return nil
}

func (q *request) checkLocks(p string, recursive bool) (*svn.Lock, error) {
	var list lockList
	if q.r.Method == davMethodDelete && q.r.ContentLength != 0 {
		// Ignore io.EOF so chunked DELETE requests with an empty body (ContentLength == -1) succeed.
		if e := q.decode(&list); e != nil && !errors.Is(e, io.EOF) {
			return nil, e
		}
	}
	tokens, e := q.tokens(p, list)
	if e != nil {
		return nil, e
	}
	depth := svn.DepthEmpty
	if recursive {
		depth = svn.DepthInfinity
	}
	locks, e := q.repository.GetLocks(q.ctx, p, depth)
	if e != nil {
		return nil, e
	}
	// ra_serf/merge.c:311-334 keeps commit-relative paths for DELETE.
	// FSFS verifies descendants by token, not path (lock.c:622).
	var submitted map[string]bool
	if len(list.Locks) > 0 {
		submitted = make(map[string]bool, len(tokens))
		for _, token := range tokens {
			submitted[token] = true
		}
	}
	if e = q.verifyLocks(p, locks, tokens, submitted); e != nil {
		return nil, e
	}
	if locks[p] != nil {
		q.lockHeaders(locks[p])
	}
	return locks[p], nil
}

func (q *request) verifyLocks(p string, locks map[string]*svn.Lock, tokens map[string]string, submitted map[string]bool) error {
	for name, l := range locks {
		if err := q.ctx.Err(); err != nil {
			return err
		}
		if l == nil {
			continue
		}
		if tokens[name] != l.Token && (name == p || !submitted[l.Token]) {
			if name != p {
				return svn.NewError(svn.ErrFSBadLockToken, fmt.Sprintf("Cannot verify lock on path '%s'; no matching lock-token available", name))
			}
			return svn.ErrFSPathAlreadyLocked
		}
		if e := fsaccess.CheckOwner(fsaccess.WithUser(q.ctx, q.repository.Username()), l); e != nil {
			return e
		}
	}
	return nil
}

// version.c:1458-1626. Lock release runs through repositories after publication.
func (q *request) merge() error {
	var m struct {
		XMLName xml.Name `xml:"DAV: merge"`
		Source  struct {
			Href string `xml:"DAV: href"`
		} `xml:"DAV: source"`
		List lockList `xml:"lock-token-list"`
	}
	if e := q.decode(&m); e != nil {
		if errors.Is(e, io.EOF) {
			return svn.ErrIncorrectParams
		}
		return e
	}
	a, e := q.target(strings.TrimSpace(m.Source.Href))
	if e != nil {
		return e
	}
	if !a.stub() || a.kind == resourceKindWBL {
		return davError{http.StatusMethodNotAllowed, mergeSourceErrMsg}
	}
	tokens, e := q.tokens("/"+q.name, m.List)
	if e != nil {
		return e
	}
	q.resource = a
	if e = q.openTxn(); e != nil {
		return e
	}
	info, e := q.repository.CommitTxn(q.ctx, q.txn, repos.CommitOptions{LockTokens: tokens, KeepLocks: true})
	if e != nil {
		return e
	}
	postCommitCtx, cancel := context.WithTimeout(context.WithoutCancel(q.ctx), postCommitTimeout)
	defer cancel()
	q.ctx = postCommitCtx
	switch a.kind {
	case resourceKindAct:
		// version.c:1587-1597: DELETE must not abort a published transaction.
		if e = q.storeActivity(a.id, ""); e != nil {
			return e
		}
	case resourceKindVTxn:
		_ = os.Remove(q.activity(a.id))
	}
	if hasDAVOption(q.r.Header, davOptionReleaseLocks) && len(tokens) > 0 {
		_ = q.repository.UnlockMany(q.ctx, "/", tokens, false, nil)
	}
	q.mergeResponse(info, hasDAVOption(q.r.Header, davOptionNoMergeResponse))
	return nil
}

// merge.c:78-207,254-396. The first response identifies the VCC, not a node.
func (q *request) mergeResponse(info *ra.CommitInfo, brief bool) {
	if info == nil {
		info = &ra.CommitInfo{}
	}
	b := acquireBuffer()
	defer releaseBuffer(b)
	b.WriteString(mergeResponseHeader)
	b.WriteString(davHrefOpen)
	b.WriteString(escape(q.root))
	b.WriteString(davVCCDefaultPath)
	b.WriteString(mergeResponseBaselineProp)
	if info.PostCommitError != "" {
		b.WriteString(mergePostCommitErrOpen)
		b.WriteString(escape(info.PostCommitError))
		b.WriteString(mergePostCommitErrClose)
	}
	b.WriteString(mergeVersionNameOpen)
	var revBuf [24]byte
	revBytes := strconv.AppendInt(revBuf[:0], int64(info.Revision), revnumBase)
	b.Write(revBytes)
	b.WriteString(mergeVersionNameClose)
	if !info.Date.IsZero() {
		b.WriteString(mergeCreationDateOpen)
		b.WriteString(svn.FormatDate(info.Date))
		b.WriteString(mergeCreationDateClose)
	}
	if info.Author != "" {
		b.WriteString(mergeAuthorOpen)
		b.WriteString(escape(info.Author))
		b.WriteString(mergeAuthorClose)
	}
	b.WriteString(mergePropsEnd)
	if !brief {
		q.writeMergeChanges(b, info.Revision, string(revBytes))
	}
	b.WriteString(mergeResponseFooter)
	q.send(http.StatusOK, xmlType, b)
}

func (q *request) writeMergeChanges(b *bytes.Buffer, rev svn.Revnum, revStr string) {
	root, _, e := q.repository.Root(q.ctx, rev)
	if e != nil {
		return
	}
	changes, e := root.PathsChanged(q.ctx)
	if e != nil {
		return
	}
	escapedRoot := escape(q.root)
	sent := make(map[string]struct{}, len(changes))
	send := func(p string, dir bool) {
		if _, ok := sent[p]; ok || !q.allowed(p, authz.Read) {
			return
		}
		sent[p] = struct{}{}
		escapedPath := escape(uri(p))
		b.WriteString(mergeChangeOpen)
		b.WriteString(escapedRoot)
		b.WriteString(escapedPath)
		b.WriteString(mergeChangePropOpen)
		if dir {
			b.WriteString(mergeCollectionTag)
		}
		b.WriteString(mergeChangeCheckedInOpen)
		b.WriteString(escapedRoot)
		b.WriteString(davVersionPathPrefix)
		b.WriteString(revStr)
		b.WriteString(escapedPath)
		b.WriteString(mergeChangeCheckedInClose)
		b.WriteString(mergePropsEnd)
	}
	for _, p := range slices.Sorted(maps.Keys(changes)) {
		if q.ctx.Err() != nil {
			return
		}
		c := changes[p]
		if c.Kind != fs.ChangeDelete {
			send(p, c.NodeKind == svn.NodeDir)
		}
		if c.Kind != fs.ChangeModify {
			send(path.Dir(p), true)
		}
	}
}
