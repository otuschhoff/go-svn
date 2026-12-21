package dav

import (
	"context"
	"crypto/md5"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server/authz"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/skel"
)

func (a resource) stub() bool {
	return a.kind == "txn" || a.kind == "vtxn" || a.kind == "act" || a.kind == "wbl"
}
func (q *request) writing() bool {
	switch q.r.Method {
	case "MKACTIVITY", "CHECKOUT":
		return true
	case "POST":
		return q.kind == "me"
	case "MERGE", "LOCK", "UNLOCK":
		return q.kind == ""
	case "PROPPATCH":
		return q.id != "" || q.kind == "rev" || q.kind == "bln"
	case "PUT", "DELETE", "MKCOL":
		return q.id != ""
	}
	return false
}
func (q *request) allowed(p string, need authz.Access) bool {
	return q.rules == nil || q.rules.Check(q.repo, p, q.authzUser, need)
}

// activity.c:50-68,188-222; repos.c:2364-2370. The alias must work across processes.
func (q *request) activity(id string) string {
	return filepath.Join(q.repository.Path(), "dav", "activities.d", fmt.Sprintf("%x", md5.Sum([]byte(id))))
}
func (q *request) storeActivity(id, name string) error {
	file := q.activity(id)
	dir := filepath.Dir(file)
	if e := os.MkdirAll(dir, 0755); e != nil {
		return e
	}
	f, e := os.CreateTemp(dir, "activity-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	_, e = fmt.Fprintf(f, "%s\n%s\n", name, id)
	closeErr := f.Close()
	if e != nil {
		return e
	}
	if closeErr != nil {
		return closeErr
	}
	if name != "" {
		// Never replace another client's live activity.
		return os.Link(f.Name(), file)
	}
	return os.Rename(f.Name(), file)
}

// posts/create_txn.c:35-123 and activity.c:231-273.
func (q *request) createTxn() error {
	// repos.c:4956-4984: POST accepts only a skel on the me resource.
	if q.r.Header.Get("Content-Type") != "application/vnd.svn-skel" {
		return davError{http.StatusBadRequest, "Unsupported POST request type."}
	}
	n, e := skel.Read(q.r.Body)
	if e != nil {
		return davError{http.StatusBadRequest, "Error parsing skel POST request body."}
	}
	if len(n.Children) == 0 {
		return davError{http.StatusBadRequest, "Unable to identify skel POST request flavor."}
	}
	var props svn.Props
	switch string(n.Children[0].Atom) {
	case "create-txn":
	case "create-txn-with-props":
		if len(n.Children) != 2 {
			return svn.ErrIncorrectParams
		}
		props, e = skel.ProplistToProps(n.Children[1])
		if e != nil {
			return svn.ErrIncorrectParams
		}
		for k, v := range props {
			if v == nil {
				v = []byte{}
				props[k] = v
			}
			if e = repos.ValidateWriteProp(k, v); e != nil {
				return e
			}
		}
	default:
		return davError{http.StatusBadRequest, "Unsupported skel POST request flavor."}
	}
	id := q.r.Header.Get("SVN-VTxn-Name")
	if !valid(id) || strings.Contains(id, "/") {
		return svn.ErrIncorrectParams
	}
	return q.beginActivity(id, props)
}

func (q *request) beginActivity(id string, props svn.Props) error {
	// repos.c:2418-2424.
	repo := q.repository
	if strings.Contains(strings.Join(q.r.Header.Values("DAV"), ","), "/svn/mergeinfo") {
		repo = repo.WithClientCapabilities([]string{"mergeinfo"})
	}
	txn, e := repo.BeginTxnForCommit(q.ctx, repos.CommitOptions{Properties: props})
	if e != nil {
		return e
	}
	if id != "" {
		if e = q.storeActivity(id, txn.Name()); e != nil {
			_ = txn.Abort(q.ctx)
			if errors.Is(e, os.ErrExist) {
				return httpError(http.StatusConflict)
			}
			return e
		}
		if q.kind == "act" {
			q.created()
			return nil
		}
		q.w.Header().Set("SVN-VTxn-Name", id)
	} else {
		q.w.Header().Set("SVN-Txn-Name", txn.Name())
	}
	q.w.WriteHeader(http.StatusCreated)
	return nil
}

// repos.c:949-1043,1121-1142. Never reuse a transaction handle across requests.
func (q *request) openTxn() error {
	if !q.v2 && q.kind != "act" && q.kind != "wrk" && q.kind != "wbl" {
		return svn.ErrFSNotFound
	}
	name := q.id
	if q.kind != "txn" && q.kind != "txr" {
		data, e := os.ReadFile(q.activity(q.id))
		if e != nil {
			return svn.ErrFSNotFound
		}
		name, _, _ = strings.Cut(string(data), "\n")
		if name == "" {
			if q.kind == "act" && q.r.Method == "DELETE" {
				return nil
			}
			return svn.ErrFSNotFound
		}
	}
	var e error
	q.txn, e = q.repository.OpenTxn(q.ctx, name)
	if e != nil {
		return e
	}
	if user := q.repository.Username(); user != "" {
		props, e := q.txn.Properties(q.ctx)
		if e != nil {
			return e
		}
		if author, ok := props["svn:author"]; ok {
			if string(author) != user {
				return davError{http.StatusNotImplemented, "Multi-author commits not supported."}
			}
		} else if !q.stub() {
			if e = q.txn.ChangeProperty(q.ctx, "svn:author", []byte(user)); e != nil {
				return e
			}
		}
	}
	q.rev = q.txn.BaseRevision()
	if !q.stub() {
		q.tree, e = q.txn.Root(q.ctx)
	}
	return e
}
func (q *request) target(raw string) (resource, error) {
	u, e := url.Parse(raw)
	if e != nil || u.Host != "" && !strings.EqualFold(u.Host, q.r.Host) || strings.Contains(strings.ToLower(u.EscapedPath()), "%2f") {
		return resource{}, svn.ErrIncorrectParams
	}
	// mod_dav_svn/repos.c:4215 validates the COPY destination, not the source.
	if q.r.Method == "COPY" && hasControl(u.Path) {
		return resource{}, svn.ErrFSPathSyntax
	}
	p, e := q.relative(raw)
	if e != nil {
		return resource{}, e
	}
	return parseResource(p, "", q.youngest)
}
func (q *request) created() {
	scheme := "http"
	if q.r.TLS != nil {
		scheme = "https"
	}
	q.w.Header().Set("Location", scheme+"://"+q.r.Host+q.root+"/!svn/"+q.kind+"/"+uri(strings.TrimSuffix(q.id+"/"+q.name, "/")))
	q.w.WriteHeader(http.StatusCreated)
}

// mod_dav_svn/version.c:596-794. CHECKOUT selects a working URL; the
// transaction belongs to the activity, not to the HTTP connection.
func (q *request) checkout() error {
	if q.kind != "ver" && q.kind != "bln" {
		return httpError(http.StatusMethodNotAllowed)
	}
	var body struct {
		XMLName xml.Name `xml:"DAV: checkout"`
		Href    []string `xml:"DAV: activity-set>href"`
	}
	if q.decode(&body) != nil || len(body.Href) != 1 {
		return svn.ErrIncorrectParams
	}
	a, err := q.target(strings.TrimSpace(body.Href[0]))
	if err != nil || a.kind != "act" {
		return svn.ErrIncorrectParams
	}
	v := q.rev
	q.id = a.id
	if q.kind == "bln" {
		if v != q.youngest {
			sendError(q.w, 409, svn.ErrApmodBadBaseline, "The specified baseline is not the latest baseline, so it may not be checked out")
			return nil
		}
		q.kind = "wbl"
	} else {
		q.kind = "wrk"
	}
	if err = q.openTxn(); err != nil {
		return err
	}
	if q.kind == "wbl" {
		q.name = fmt.Sprint(v)
	} else {
		p := "/" + q.name
		cr, err := q.createdRev(p)
		if err != nil {
			return err
		}
		if v < cr {
			return svn.NewError(svn.ErrFSConflict, "resource out of date; try updating")
		}
		if cr.IsValid() && v > cr {
			same, err := q.baseUnchanged(p, v)
			if err != nil {
				return err
			}
			if !same {
				return svn.NewError(svn.ErrFSConflict, "version resource newer than txn (restart the commit)")
			}
		}
	}
	q.created()
	return nil
}

func (q *request) writeRequest() error {
	switch q.r.Method {
	case "MKACTIVITY":
		if q.kind == "act" {
			return q.beginActivity(q.id, nil)
		}
		return httpError(http.StatusMethodNotAllowed)
	case "CHECKOUT":
		return q.checkout()
	case "POST":
		if !q.v2 {
			return httpError(http.StatusMethodNotAllowed)
		}
		if q.kind == "me" {
			return q.createTxn()
		}
		q.w.WriteHeader(http.StatusBadRequest)
		return nil
	case "MERGE":
		if q.kind == "" {
			return q.merge()
		}
	case "COPY":
		return q.copyResource()
	case "PROPPATCH":
		if q.kind == "rev" && !q.v2 {
			return httpError(http.StatusMethodNotAllowed)
		}
		if q.kind == "bln" {
			q.kind = "rev"
		}
		if q.stub() || q.kind == "rev" {
			return q.patch()
		}
	case "DELETE":
		if q.kind == "act" {
			if e := q.openTxn(); e != nil {
				return e
			}
		}
		if q.stub() { // repos.c:4297-4315.
			if q.txn != nil {
				if e := q.txn.Abort(q.ctx); e != nil {
					return e
				}
			}
			if q.kind == "vtxn" || q.kind == "act" {
				if e := os.Remove(q.activity(q.id)); e != nil {
					return e
				}
			}
			q.w.WriteHeader(http.StatusNoContent)
			return nil
		}
	}
	// repos.c:4424-4448: MOVE requires two public URLs and autoversioning.
	if q.tree == nil {
		q.w.WriteHeader(http.StatusMethodNotAllowed)
		return nil
	}
	p := "/" + q.name
	kind, e := q.tree.CheckPath(q.ctx, p)
	if e != nil {
		return e
	}
	if q.r.Method != "MKCOL" {
		if e = q.checkVersion(p, kind); e != nil {
			return e
		}
	}
	lock, e := q.checkLocks(p, q.r.Method == "DELETE")
	if e != nil {
		return e
	}
	switch q.r.Method {
	case "MKCOL":
		if kind != svn.NodeNone {
			// repos.c:1063-1082.
			if strings.HasPrefix(q.r.UserAgent(), "SVN/") {
				return svn.NewError(svn.ErrFSAlreadyExists, fmt.Sprintf("Path already exists, path '%s'", p))
			}
			q.w.WriteHeader(http.StatusMethodNotAllowed)
			return nil
		}
		if e = q.tree.MakeDir(q.ctx, p); e != nil {
			return e
		}
		q.created()
	case "PUT":
		return q.put(p, kind)
	case "DELETE":
		if kind == svn.NodeNone {
			return svn.ErrFSNotFound
		}
		if e = q.tree.Delete(q.ctx, p); e != nil {
			return e
		}
		// mod_dav_svn/lock.c:885-935: DELETE releases a direct lock before MERGE.
		if lock != nil && !strings.Contains(q.r.Header.Get(davxml.Options), "keep-locks") {
			if e = q.repository.Unlock(q.ctx, p, lock.Token, false); e != nil {
				return e
			}
		}
		q.w.WriteHeader(http.StatusNoContent)
	case "PROPPATCH":
		if kind == svn.NodeNone {
			return svn.ErrFSNotFound
		}
		return q.patch()
	default:
		q.w.WriteHeader(http.StatusMethodNotAllowed)
	}
	return nil
}
func (q *request) createdRev(p string) (svn.Revnum, error) {
	root, ok := q.tree.(interface {
		NodeCreatedRevision(context.Context, string) (svn.Revnum, error)
	})
	if !ok {
		return -1, svn.ErrUnsupportedFeature
	}
	return root.NodeCreatedRevision(q.ctx, p)
}

func (q *request) baseUnchanged(p string, v svn.Revnum) (bool, error) {
	root, ok := q.tree.(interface {
		BaseNodeUnchanged(context.Context, string, svn.Revnum) (bool, error)
	})
	if !ok {
		return false, svn.ErrUnsupportedFeature
	}
	return root.BaseNodeUnchanged(q.ctx, p, v)
}

// repos.c:1919-2052,4337-4378. Mutable directories still need the
// base-node comparison when their children were edited first (issue 4480).
func (q *request) checkVersion(p string, kind svn.NodeKind) error {
	s := q.r.Header.Get(davxml.VersionName)
	if s == "" || s == "-1" {
		return nil
	}
	v, e := revision(s)
	if e != nil {
		return e
	}
	if kind == svn.NodeNone {
		return svn.ErrFSNotFound
	}
	cr, e := q.createdRev(p)
	if e != nil {
		return e
	}
	if !cr.IsValid() && (kind != svn.NodeDir || q.r.Method == "DELETE" || v == q.rev) {
		return nil
	}
	if v > q.rev {
		q.rev = v
		return svn.ErrFSNoSuchRevision
	}
	stale := v < cr
	if !cr.IsValid() {
		same, e := q.baseUnchanged(p, v)
		if e != nil {
			return e
		}
		stale = !same
	}
	if stale {
		noun := "File"
		if kind == svn.NodeDir {
			noun = "Directory"
		}
		return svn.NewError(svn.ErrRAOutOfDate, fmt.Sprintf("%s '%s' is out of date", noun, p))
	}
	return nil
}

// repos.c:4165-4250: svn_fs_copy always copies the whole subtree.
func (q *request) copyResource() error {
	if q.kind != "" && q.kind != "rvr" && q.kind != "bc" {
		q.w.WriteHeader(http.StatusMethodNotAllowed)
		return nil
	}
	dst, e := q.target(q.r.Header.Get("Destination"))
	if e != nil {
		return e
	}
	if dst.kind != "txr" && dst.kind != "vtxr" && dst.kind != "wrk" {
		q.w.WriteHeader(http.StatusMethodNotAllowed)
		return nil
	}
	src := q.resource
	p := "/" + dst.name
	if !q.allowed(p, authz.Write|authz.Recursive) {
		return svn.ErrAuthzUnwritable
	}
	kind, e := q.CheckPath(q.ctx, src.name, src.rev)
	if e != nil {
		return e
	}
	if kind == svn.NodeNone {
		return svn.ErrFSNotFound
	}
	if kind == svn.NodeFile {
		l, err := q.GetLock(q.ctx, src.name)
		if err != nil {
			return err
		}
		if l != nil {
			q.lockHeaders(l)
		}
	}
	if src.name == "" && q.rules != nil {
		root, _, e := q.repository.Root(q.ctx, src.rev)
		if e != nil {
			return e
		}
		entries, e := root.DirEntries(q.ctx, "/")
		if e != nil {
			return e
		}
		for _, d := range entries {
			if !q.allowed("/"+d.Name, authz.Read|authz.Recursive) {
				return svn.ErrAuthzUnreadable
			}
		}
	}
	switch q.r.Header.Get("Depth") {
	case "", "infinity", "0":
	default:
		return svn.ErrIncorrectParams
	}
	q.resource = dst
	if e = q.openTxn(); e != nil {
		return e
	}
	old, e := q.tree.CheckPath(q.ctx, p)
	if e != nil {
		return e
	}
	if old != svn.NodeNone && q.r.Header.Get("Overwrite") == "F" {
		q.w.WriteHeader(http.StatusPreconditionFailed)
		return nil
	}
	if _, e = q.checkLocks(p, true); e != nil {
		return e
	}
	if old != svn.NodeNone {
		if e = q.tree.Delete(q.ctx, p); e != nil {
			return e
		}
	}
	if e = q.tree.Copy(q.ctx, src.rev, "/"+src.name, p); e != nil {
		return e
	}
	if old == svn.NodeNone {
		q.created()
	} else {
		q.w.WriteHeader(http.StatusNoContent)
	}
	return nil
}
