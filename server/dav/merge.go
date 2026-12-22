package dav

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/internal/fsaccess"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server/authz"
	"github.com/otuschhoff/go-svn/svn"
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
	tokens := map[string]string{}
	for _, l := range list.Locks {
		if !valid(l.Path) || strings.HasPrefix(l.Path, "/") {
			return nil, svn.ErrIncorrectParams
		}
		tokens[path.Join(p, l.Path)] = strings.TrimSpace(l.Token)
	}
	if err := q.readIfTokens(p, tokens); err != nil {
		return nil, err
	}
	for name, t := range tokens {
		if strings.ContainsAny(t, "\r\n\x00|<>") || !q.allowed(name, authz.Write) {
			return nil, svn.ErrAuthzUnwritable
		}
	}
	return tokens, nil
}

func (q *request) readIfTokens(p string, tokens map[string]string) error {
	s := strings.TrimSpace(strings.Join(q.r.Header.Values("If"), " "))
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
		if !ok || len(condition) < 3 || condition[0] != '<' || condition[len(condition)-1] != '>' {
			return svn.ErrIncorrectParams
		}
		tokens[name] = condition[1 : len(condition)-1]
		s = strings.TrimSpace(rest)
	}
	return nil
}

func (q *request) checkLocks(p string, recursive bool) (*svn.Lock, error) {
	var list lockList
	if q.r.Method == "DELETE" && q.r.ContentLength != 0 {
		if e := q.decode(&list); e != nil {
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
		return nil, errctx.Wrap("read locks for edit", e)
	}
	if e = q.verifyLocks(p, locks, tokens, len(list.Locks) > 0); e != nil {
		return nil, e
	}
	if locks[p] != nil {
		q.lockHeaders(locks[p])
	}
	return locks[p], nil
}

func (q *request) verifyLocks(p string, locks map[string]*svn.Lock, tokens map[string]string, fromBody bool) error {
	// ra_serf/merge.c:311-334 keeps commit-relative paths for DELETE.
	// FSFS verifies descendants by token, not path (lock.c:622).
	var submitted map[string]bool
	if fromBody {
		submitted = make(map[string]bool, len(tokens))
		for _, token := range tokens {
			submitted[token] = true
		}
	}
	for name, l := range locks {
		if tokens[name] != l.Token && (name == p || !submitted[l.Token]) {
			if name != p {
				return &svn.Error{Code: svn.ErrFSBadLockToken, Message: fmt.Sprintf("Cannot verify lock on path '%s'; no matching lock-token available", name)}
			}
			return svn.ErrFSPathAlreadyLocked
		}
		if e := fsaccess.CheckOwner(fsaccess.WithUser(q.ctx, q.repository.Username()), l); e != nil {
			return errctx.Wrap("verify lock owner", e)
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
		return e
	}
	a, e := q.target(strings.TrimSpace(m.Source.Href))
	if e != nil {
		return e
	}
	if !a.stub() || a.kind == "wbl" {
		return davError{http.StatusMethodNotAllowed, "MERGE can only be performed using an activity or transaction resource as the source"}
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
		return errctx.Wrap("commit MERGE transaction", e)
	}
	q.ctx = context.WithoutCancel(q.ctx)
	switch a.kind {
	case "act":
		// version.c:1587-1597: DELETE must not abort a published transaction.
		if e = q.storeActivity(a.id, ""); e != nil {
			return e
		}
	case "vtxn":
		_ = os.Remove(q.activity(a.id))
	}
	options := q.r.Header.Get(davxml.Options)
	if strings.Contains(options, "release-locks") && len(tokens) > 0 {
		_ = q.repository.UnlockMany(q.ctx, "/", tokens, false, nil)
	}
	q.mergeResponse(info, strings.Contains(options, "no-merge-response"))
	return nil
}

// merge.c:78-207,254-396. The first response identifies the VCC, not a node.
func (q *request) mergeResponse(info *ra.CommitInfo, brief bool) {
	b := acquireBuffer()
	defer releaseBuffer(b)
	b.WriteString(declaration + `<D:merge-response xmlns:D="DAV:" xmlns:S="svn:"><D:updated-set><D:response>` + href(q.root+"/!svn/vcc/default") + `<D:propstat><D:prop><D:resourcetype><D:baseline/></D:resourcetype>`)
	if info.PostCommitError != "" {
		b.WriteString("<S:post-commit-err>" + escape(info.PostCommitError) + "</S:post-commit-err>")
	}
	fmt.Fprintf(b, "<D:version-name>%d</D:version-name>", info.Revision)
	if !info.Date.IsZero() {
		b.WriteString("<D:creationdate>" + svn.FormatDate(info.Date) + "</D:creationdate>")
	}
	if info.Author != "" {
		b.WriteString("<D:creator-displayname>" + escape(info.Author) + "</D:creator-displayname>")
	}
	b.WriteString(mergeResponseEnd)
	if !brief {
		q.mergeChanges(b, info.Revision)
	}
	b.WriteString(`</D:updated-set></D:merge-response>`)
	q.send(http.StatusOK, xmlType, b)
}

const mergeResponseEnd = `</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`

func (q *request) mergeChanges(b *bytes.Buffer, rev svn.Revnum) {
	root, _, e := q.repository.Root(q.ctx, rev)
	if e != nil {
		return
	}
	changes, _ := root.PathsChanged(q.ctx)
	sent := map[string]bool{}
	send := func(p string, dir bool) {
		if sent[p] || !q.allowed(p, authz.Read) {
			return
		}
		sent[p] = true
		typ := ""
		if dir {
			typ = "<D:collection/>"
		}
		b.WriteString("<D:response>" + href(q.root+uri(p)) + "<D:propstat><D:prop><D:resourcetype>" + typ + "</D:resourcetype><D:checked-in>" + href(fmt.Sprintf("%s/!svn/ver/%d%s", q.root, rev, uri(p))) + "</D:checked-in>" + mergeResponseEnd)
	}
	for _, p := range slices.Sorted(maps.Keys(changes)) {
		c := changes[p]
		if c.Kind != fs.ChangeDelete {
			send(p, c.NodeKind == svn.NodeDir)
		}
		if c.Kind != fs.ChangeModify {
			send(path.Dir(p), true)
		}
	}
}
