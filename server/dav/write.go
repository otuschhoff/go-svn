package dav

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/otuschhoff/go-svn/internal/flightlru"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server/authz"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/skel"
)

const (
	activitySweepInterval = 15 * time.Minute
	staleActivityTTL      = 24 * time.Hour
	activityAbortTimeout  = 5 * time.Second
	maxSweepEntries       = 512
	maxTrackedSweepDirs   = 256
	maxActivityFileBytes  = 4 << 10
	activitiesDirPerm     = 0o750
	svnSkelContentType    = "application/vnd.svn-skel"
	headerSVNVTxnName     = "SVN-VTxn-Name"
	headerSVNTxnName      = "SVN-Txn-Name"
	headerDestination     = "Destination"
	headerOverwrite       = "Overwrite"
	davOptionKeepLocks    = "keep-locks"
)

type activitySweepGate struct {
	mu     sync.Mutex
	sweeps flightlru.Shard[string, int64]
}

func (g *activitySweepGate) tryAcquire(dir string, nowNs int64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if lastNs, ok := g.sweeps.Get(dir); ok && nowNs-lastNs < int64(activitySweepInterval) {
		return false
	}
	g.sweeps.Put(dir, nowNs, 1, maxTrackedSweepDirs)
	return true
}

//nolint:gochecknoglobals // process-wide coalesced throttle gate for DAV activities.d sweeps
var activitySweeps activitySweepGate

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
	sum := md5.Sum([]byte(id))
	return filepath.Join(q.repository.Path(), "dav", "activities.d", hex.EncodeToString(sum[:]))
}

func (q *request) storeActivity(id, name string) error {
	file := q.activity(id)
	dir := filepath.Dir(file)
	if e := os.MkdirAll(dir, activitiesDirPerm); e != nil {
		return fmt.Errorf("create activities directory: %w", e)
	}
	maybeSweepActivities(q.ctx, q.repository, dir, time.Now())
	f, e := os.CreateTemp(dir, "activity-")
	if e != nil {
		return fmt.Errorf("create activity file: %w", e)
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, e = fmt.Fprintf(f, "%s\n%s\n", name, id)
	closeErr := f.Close()
	if e != nil {
		return e
	}
	if closeErr != nil {
		return fmt.Errorf("close activity file: %w", closeErr)
	}
	if name != "" {
		// Never replace another client's live activity.
		e = os.Link(f.Name(), file)
	} else {
		e = os.Rename(f.Name(), file)
	}
	if e != nil {
		return fmt.Errorf("publish activity file: %w", e)
	}
	return nil
}

func maybeSweepActivities(ctx context.Context, repo *repos.Repository, dir string, now time.Time) {
	if !activitySweeps.tryAcquire(dir, now.UnixNano()) {
		return
	}
	sweepStaleActivities(ctx, repo, dir, now.Add(-staleActivityTTL))
}

func sweepStaleActivities(ctx context.Context, repo *repos.Repository, dir string, cutoff time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for i, entry := range entries {
		if i >= maxSweepEntries || ctx.Err() != nil {
			return
		}
		if entry.IsDir() {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		fullPath := filepath.Join(dir, entry.Name())
		if !strings.HasPrefix(entry.Name(), "activity-") && repo != nil {
			abortActivityTxn(ctx, repo, fullPath)
		}
		_ = os.Remove(fullPath)
	}
}

func readActivityTxnName(activityPath string) (string, error) {
	f, err := os.Open(activityPath) //nolint:gosec // activityPath is a local MD5 digest or DirEntry under repository activities.d
	if err != nil {
		return "", fmt.Errorf("open activity file: %w", err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, maxActivityFileBytes))
	_ = f.Close()
	if readErr != nil {
		return "", fmt.Errorf("read activity file: %w", readErr)
	}
	txnName, _, _ := strings.Cut(string(raw), "\n")
	return txnName, nil
}

func abortActivityTxn(ctx context.Context, repo *repos.Repository, activityPath string) {
	txnName, err := readActivityTxnName(activityPath)
	if err != nil || txnName == "" {
		return
	}
	abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), activityAbortTimeout)
	defer cancel()
	if txn, openErr := repo.OpenTxn(abortCtx, txnName); openErr == nil {
		_ = txn.Abort(abortCtx)
	}
}

// posts/create_txn.c:35-123 and activity.c:231-273.
func (q *request) createTxn() error {
	// repos.c:4956-4984: POST accepts only a skel on the me resource.
	if q.r.Header.Get(httpHeaderContentType) != svnSkelContentType {
		return davError{http.StatusBadRequest, "Unsupported POST request type."}
	}
	body := q.r.Body
	if body == nil {
		body = http.NoBody
	}
	n, e := skel.Read(http.MaxBytesReader(q.w, body, maxDAVXMLRequestBytes))
	if e != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](e); ok {
			// writeError maps *http.MaxBytesError to 413 Request Entity Too Large.
			return e
		}
		return davError{http.StatusBadRequest, "Error parsing skel POST request body."}
	}
	if len(n.Children) == 0 || n.Children[0] == nil {
		return davError{http.StatusBadRequest, "Unable to identify skel POST request flavor."}
	}
	props, e := createTxnProps(n)
	if e != nil {
		return e
	}
	id := q.r.Header.Get(headerSVNVTxnName)
	if !valid(id) || strings.Contains(id, "/") {
		return svn.ErrIncorrectParams
	}
	return q.beginActivity(id, props)
}

func createTxnProps(n *skel.Node) (svn.Props, error) {
	switch string(n.Children[0].Atom) {
	case "create-txn":
		return nil, nil
	case "create-txn-with-props":
	default:
		return nil, davError{http.StatusBadRequest, "Unsupported skel POST request flavor."}
	}
	if len(n.Children) != 2 {
		return nil, svn.ErrIncorrectParams
	}
	props, e := skel.ProplistToProps(n.Children[1])
	if e != nil {
		return nil, svn.ErrIncorrectParams
	}
	for k, v := range props {
		if v == nil {
			v = []byte{}
			props[k] = v
		}
		if e = repos.ValidateWriteProp(k, v); e != nil {
			return nil, e
		}
	}
	return props, nil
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
	if id == "" {
		q.w.Header().Set(headerSVNTxnName, txn.Name())
		q.w.WriteHeader(http.StatusCreated)
		return nil
	}
	if e = q.storeActivity(id, txn.Name()); e != nil {
		abortCtx, cancel := context.WithTimeout(context.WithoutCancel(q.ctx), activityAbortTimeout)
		_ = txn.Abort(abortCtx)
		cancel()
		if errors.Is(e, os.ErrExist) {
			return httpError(http.StatusConflict)
		}
		return e
	}
	if q.kind == "act" {
		q.created()
		return nil
	}
	q.w.Header().Set(headerSVNVTxnName, id)
	q.w.WriteHeader(http.StatusCreated)
	return nil
}

// repos.c:949-1043,1121-1142. Never reuse a transaction handle across requests.
func (q *request) openTxn() error {
	if !q.v2 && q.kind != "act" && q.kind != "wrk" && q.kind != "wbl" {
		return svn.ErrFSNotFound
	}
	name, e := q.txnName()
	if e != nil || name == "" {
		return e
	}
	q.txn, e = q.repository.OpenTxn(q.ctx, name)
	if e != nil {
		return e
	}
	if e = q.claimTxn(); e != nil {
		return e
	}
	q.rev = q.txn.BaseRevision()
	if !q.stub() {
		q.tree, e = q.txn.Root(q.ctx)
	}
	return e
}

// txnName resolves an activity to its transaction. The name is empty only when
// deleting an activity whose transaction was already committed.
func (q *request) txnName() (string, error) {
	if q.kind == "txn" || q.kind == "txr" {
		return q.id, nil
	}
	name, e := readActivityTxnName(q.activity(q.id))
	if e != nil || name == "" && (q.kind != "act" || q.r.Method != "DELETE") {
		return "", svn.ErrFSNotFound
	}
	return name, nil
}

// claimTxn records the user as the transaction author, or checks that they already are.
func (q *request) claimTxn() error {
	user := q.repository.Username()
	if user == "" {
		return nil
	}
	props, e := q.txn.Properties(q.ctx)
	if e != nil {
		return e
	}
	if author, ok := props[svnprops.Author]; ok {
		if string(author) != user {
			return davError{http.StatusNotImplemented, "Multi-author commits not supported."}
		}
		return nil
	}
	if q.stub() {
		return nil
	}
	return q.txn.ChangeProperty(q.ctx, svnprops.Author, []byte(user))
}

func (q *request) target(raw string) (resource, error) {
	// Like mod_dav_svn, ignore the host: behind a reverse proxy it is not the one of this request.
	u, e := url.Parse(raw)
	if e != nil || (u.Scheme != "" && !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https")) || strings.Contains(strings.ToLower(u.EscapedPath()), "%2f") {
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
	rel := q.root + "/!svn/" + q.kind + "/" + uri(strings.TrimSuffix(q.id+"/"+q.name, "/"))
	if validHTTPRequestHost(q.r.Host) {
		scheme := "http"
		if q.r.TLS != nil {
			scheme = "https"
		}
		rel = scheme + "://" + q.r.Host + rel
	}
	q.w.Header().Set(headerLocation, rel)
	q.w.WriteHeader(http.StatusCreated)
}

// mod_dav_svn/version.c:596-794. CHECKOUT selects a working URL; the
// transaction belongs to the activity, not to the HTTP connection.
func (q *request) checkout() error {
	if q.kind != "ver" && q.kind != "bln" && q.kind != "vcc" {
		return httpError(http.StatusMethodNotAllowed)
	}
	var body struct {
		XMLName        xml.Name  `xml:"DAV: checkout"`
		Href           []string  `xml:"DAV: activity-set>href"`
		ApplyToVersion *struct{} `xml:"DAV: apply-to-version"`
	}
	if decodeErr := q.decode(&body); decodeErr != nil || len(body.Href) != 1 {
		if _, ok := errors.AsType[*http.MaxBytesError](decodeErr); ok {
			return decodeErr
		}
		return svn.ErrIncorrectParams
	}
	// mod_dav_svn/version.c:663-678: CHECKOUT on the VCC (/!svn/vcc/default)
	// requires <D:apply-to-version/> and checks out the youngest baseline.
	if q.kind == "vcc" && body.ApplyToVersion == nil {
		return httpError(http.StatusMethodNotAllowed)
	}
	a, err := q.target(strings.TrimSpace(body.Href[0]))
	if err != nil || a.kind != "act" {
		return svn.ErrIncorrectParams
	}
	v := q.rev
	q.id = a.id
	if q.kind == "bln" || q.kind == "vcc" {
		if q.kind == "vcc" {
			v = q.youngest
		} else if v != q.youngest {
			sendError(q.w, http.StatusConflict, svn.ErrApmodBadBaseline, "The specified baseline is not the latest baseline, so it may not be checked out")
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
		q.name = strconv.FormatInt(int64(v), 10)
	} else if err = q.checkCheckout("/"+q.name, v); err != nil {
		return err
	}
	q.created()
	return nil
}

// checkCheckout rejects a version resource that does not match the node in the transaction.
func (q *request) checkCheckout(p string, v svn.Revnum) error {
	cr, err := q.createdRev(p)
	if err != nil {
		return err
	}
	if v < cr {
		return svn.NewError(svn.ErrFSConflict, "resource out of date; try updating")
	}
	if !cr.IsValid() || v == cr {
		return nil
	}
	same, err := q.baseUnchanged(p, v)
	if err != nil {
		return err
	}
	if !same {
		return svn.NewError(svn.ErrFSConflict, "version resource newer than txn (restart the commit)")
	}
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
		return q.post()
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
		if q.stub() {
			return q.deleteStub()
		}
	}
	return q.editTree()
}

func (q *request) post() error {
	if !q.v2 {
		return httpError(http.StatusMethodNotAllowed)
	}
	if q.kind == "me" {
		return q.createTxn()
	}
	q.w.WriteHeader(http.StatusBadRequest)
	return nil
}

// repos.c:4297-4315.
func (q *request) deleteStub() error {
	if q.kind == "act" {
		if e := q.openTxn(); e != nil {
			return e
		}
	}
	if q.txn != nil {
		abortCtx, cancel := context.WithTimeout(context.WithoutCancel(q.ctx), activityAbortTimeout)
		e := q.txn.Abort(abortCtx)
		cancel()
		if e != nil {
			return e
		}
	}
	if q.kind == "vtxn" || q.kind == "act" {
		if e := os.Remove(q.activity(q.id)); e != nil {
			return fmt.Errorf("remove activity file: %w", e)
		}
	}
	q.w.WriteHeader(http.StatusNoContent)
	return nil
}

// editTree applies a method to one path of the open transaction.
func (q *request) editTree() error {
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
		return q.makeDir(p, kind)
	case "PUT":
		return q.put(p, kind)
	case "DELETE":
		return q.deletePath(p, kind, lock)
	case "PROPPATCH":
		if kind == svn.NodeNone {
			return svn.ErrFSNotFound
		}
		return q.patch()
	default:
		q.w.WriteHeader(http.StatusMethodNotAllowed)
		return nil
	}
}

func (q *request) makeDir(p string, kind svn.NodeKind) error {
	if kind != svn.NodeNone {
		// repos.c:1063-1082.
		if strings.HasPrefix(q.r.UserAgent(), svnUserAgentPrefix) {
			return svn.NewError(svn.ErrFSAlreadyExists, fmt.Sprintf("Path already exists, path '%s'", p))
		}
		q.w.WriteHeader(http.StatusMethodNotAllowed)
		return nil
	}
	if e := q.tree.MakeDir(q.ctx, p); e != nil {
		return e
	}
	q.created()
	return nil
}

func (q *request) deletePath(p string, kind svn.NodeKind, lock *svn.Lock) error {
	if kind == svn.NodeNone {
		return svn.ErrFSNotFound
	}
	if e := q.tree.Delete(q.ctx, p); e != nil {
		return e
	}
	// mod_dav_svn/lock.c:885-935: DELETE releases a direct lock before MERGE.
	if lock != nil && !strings.Contains(q.r.Header.Get(davxml.Options), davOptionKeepLocks) {
		if e := q.repository.Unlock(q.ctx, p, lock.Token, false); e != nil {
			return e
		}
	}
	q.w.WriteHeader(http.StatusNoContent)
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
	dst, e := q.target(q.r.Header.Get(headerDestination))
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
	if e = q.checkCopySource(src); e != nil {
		return e
	}
	switch q.r.Header.Get(davxml.Depth) {
	case "", davDepthInfinity, davDepthZero:
	default:
		return svn.ErrIncorrectParams
	}
	q.resource = dst
	if e = q.openTxn(); e != nil {
		return e
	}
	return q.copyTree(src, p)
}

func (q *request) checkCopySource(src resource) error {
	kind, e := q.CheckPath(q.ctx, src.name, src.rev)
	if e != nil {
		return e
	}
	if kind == svn.NodeNone {
		return svn.ErrFSNotFound
	}
	if kind == svn.NodeFile {
		l, lockErr := q.GetLock(q.ctx, src.name)
		if lockErr != nil {
			return lockErr
		}
		if l != nil {
			q.lockHeaders(l)
		}
	}
	if src.name != "" || q.rules == nil {
		return nil
	}
	root, _, e := q.repository.Root(q.ctx, src.rev)
	if e != nil {
		return e
	}
	entries, e := root.DirEntries(q.ctx, "/")
	if e != nil {
		return e
	}
	for _, d := range entries {
		if ctxErr := q.ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if !q.allowed("/"+d.Name, authz.Read|authz.Recursive) {
			return svn.ErrAuthzUnreadable
		}
	}
	return nil
}

// copyTree replaces p in the open transaction with a copy of src.
func (q *request) copyTree(src resource, p string) error {
	old, e := q.tree.CheckPath(q.ctx, p)
	if e != nil {
		return e
	}
	if old != svn.NodeNone && q.r.Header.Get(headerOverwrite) == "F" {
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
