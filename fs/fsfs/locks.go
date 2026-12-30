package fsfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/fsaccess"
	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

func lockError(code svn.Code, detail string) *svn.Error {
	return svn.NewError(code, code.DefaultMessage()+": "+detail)
}

func validLockToken(value string) bool {
	if value == "" {
		return false
	}
	for i := range len(value) {
		if b := value[i]; b < ' ' || b == 0x7f {
			return false
		}
	}
	return true
}

func isLockExpired(lock *svn.Lock, now time.Time) bool {
	return lock != nil && !lock.ExpirationDate.IsZero() && now.After(lock.ExpirationDate)
}

type preparedBatchLock struct {
	index    int
	digest   string
	lock     *svn.Lock
	children []string
}

// GetLock returns the active lock on nodePath, or nil if there is none.
func (filesystem *FS) GetLock(ctx context.Context, nodePath string) (*svn.Lock, error) {
	if filesystem == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	canonical, err := cleanPath(nodePath)
	if err != nil {
		return nil, err
	}
	lock, _, err := readLockFile(filesystem.lockPath(lockDigest(canonical)))
	if err != nil {
		return nil, err
	}
	if lock != nil && lock.Path != canonical {
		return nil, lockError(svn.ErrFSCorrupt, "lock path digest mismatch")
	}
	if isLockExpired(lock, time.Now()) {
		return nil, nil
	}
	return lock, nil
}

// Lock publishes a lock on nodePath, replacing any active lock only when steal is set.
func (filesystem *FS) Lock(ctx context.Context, nodePath, token, owner, comment string, expiration time.Time, steal bool) (*svn.Lock, error) {
	if filesystem == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	target, check := fsaccess.GetLockTarget(ctx)
	results, err := filesystem.LockBatch(ctx, []fsapi.BatchLockTarget{{
		Path:          nodePath,
		Token:         token,
		Revision:      target.Revision,
		CheckRevision: check,
		DAVComment:    target.DAVComment,
	}}, owner, comment, expiration, steal)
	if err != nil {
		return nil, err
	}
	return results[0].Lock, results[0].Err
}

// LockBatch acquires locks across targets under a single repository write-lock
// acquisition, sharing one HEAD RevisionRoot snapshot and coalescing dirty
// ancestor lock-index rewrites per directory (porting libsvn_fs_fs/lock.c:lock_body).
func (filesystem *FS) LockBatch(ctx context.Context, targets []fsapi.BatchLockTarget, owner, comment string, expiration time.Time, steal bool) ([]fsapi.BatchLockResult, error) {
	if filesystem == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, nil
	}
	if owner == "" || strings.IndexByte(owner, 0) >= 0 || strings.IndexByte(comment, 0) >= 0 {
		return nil, lockError(svn.ErrIncorrectParams, "invalid lock parameters")
	}
	results := make([]fsapi.BatchLockResult, len(targets))
	err := filesystem.withDBLock(ctx, "write-lock", func() error {
		return filesystem.lockBatchUnderLock(ctx, targets, owner, comment, expiration, steal, results)
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

func (filesystem *FS) lockBatchUnderLock(
	ctx context.Context,
	targets []fsapi.BatchLockTarget,
	owner, comment string,
	expiration time.Time,
	steal bool,
	results []fsapi.BatchLockResult,
) error {
	head, root, err := filesystem.openBatchLockRoot(ctx, targets)
	if err != nil {
		return err
	}
	perm := filesystem.lockReferencePerm()
	now := time.Now().UTC()
	var (
		dirty      map[string][]string
		prepared   []preparedBatchLock
		inBatchMap map[string]*svn.Lock
	)
	for i, t := range targets {
		if ctxErr := ctx.Err(); ctxErr != nil {
			results[i].Err = ctxErr
			continue
		}
		lk, digest, children, stepErr := filesystem.prepareLockUnderLock(ctx, t, head, root, owner, comment, now, expiration, steal, inBatchMap)
		if stepErr != nil {
			results[i].Err = stepErr
			continue
		}
		if dirty == nil {
			dirty = make(map[string][]string)
			inBatchMap = make(map[string]*svn.Lock, len(targets))
		}
		inBatchMap[lk.Path] = lk
		scheduleLockAncestors(dirty, lk.Path, digest)
		prepared = append(prepared, preparedBatchLock{index: i, digest: digest, lock: lk, children: children})
	}
	// Apache Subversion 1.15.0 libsvn_fs_fs/lock.c:697-714 updates ancestor
	// digest indexes BEFORE publishing leaf lock files so an interrupted
	// batch never leaves unindexed leaf locks invisible to GetLocks/Delete.
	if err = filesystem.applyLockIndexUpdates(dirty, true, perm); err != nil {
		return err
	}
	filesystem.publishBatchLockLeaves(ctx, prepared, dirty, perm, results)
	return nil
}

func (filesystem *FS) publishBatchLockLeaves(
	ctx context.Context,
	prepared []preparedBatchLock,
	dirty map[string][]string,
	perm os.FileMode,
	results []fsapi.BatchLockResult,
) {
	for _, p := range prepared {
		if ctxErr := ctx.Err(); ctxErr != nil {
			results[p.index].Err = ctxErr
			continue
		}
		children := mergeLockChildren(p.children, dirty[p.lock.Path])
		if writeErr := filesystem.writeLockLeaf(p.digest, p.lock, children, perm); writeErr != nil {
			results[p.index].Err = writeErr
			continue
		}
		results[p.index].Lock = p.lock
	}
}

func mergeLockChildren(existing, added []string) []string {
	if len(added) == 0 {
		return existing
	}
	set := make(map[string]struct{}, len(existing)+len(added))
	for _, c := range existing {
		set[c] = struct{}{}
	}
	for _, c := range added {
		set[c] = struct{}{}
	}
	merged := make([]string, 0, len(set))
	for c := range set {
		merged = append(merged, c)
	}
	slices.Sort(merged)
	return merged
}

func (filesystem *FS) openBatchLockRoot(ctx context.Context, targets []fsapi.BatchLockTarget) (svn.Revnum, fsapi.Root, error) {
	needRoot := false
	for _, t := range targets {
		if t.CheckRevision {
			needRoot = true
			break
		}
	}
	if !needRoot {
		return svn.InvalidRevnum, nil, nil
	}
	head, err := filesystem.YoungestRevision(ctx)
	if err != nil {
		return 0, nil, err
	}
	// openBatchLockRoot runs under db/write-lock immediately after reading head.
	root, err := filesystem.revisionRootChecked(ctx, head)
	if err != nil {
		return 0, nil, err
	}
	return head, root, nil
}

func (filesystem *FS) prepareLockUnderLock(
	ctx context.Context,
	t fsapi.BatchLockTarget,
	head svn.Revnum,
	root fsapi.Root,
	owner, comment string,
	now, expiration time.Time,
	steal bool,
	inBatch map[string]*svn.Lock,
) (*svn.Lock, string, []string, error) {
	canonical, err := cleanValidNewPath(t.Path)
	if err != nil {
		return nil, "", nil, err
	}
	if canonical == "/" || !validLockToken(t.Token) {
		return nil, "", nil, lockError(svn.ErrIncorrectParams, "invalid lock parameters")
	}
	if t.CheckRevision {
		if checkErr := filesystem.checkLockTargetWithRoot(ctx, head, root, canonical, t.Revision); checkErr != nil {
			return nil, "", nil, checkErr
		}
	}
	digest := lockDigest(canonical)
	existing, children, err := readLockFile(filesystem.lockPath(digest))
	if err != nil {
		return nil, "", nil, err
	}
	if existing != nil && existing.Path != canonical {
		return nil, "", nil, lockError(svn.ErrFSCorrupt, "lock path digest mismatch")
	}
	if isLockExpired(existing, now) {
		existing = nil
	}
	if prev := inBatch[canonical]; prev != nil && !isLockExpired(prev, now) {
		existing = prev
	}
	if existing != nil && !steal {
		return nil, "", nil, svn.NewError(svn.ErrFSPathAlreadyLocked, fmt.Sprintf("Path '%s' is already locked by user '%s' in filesystem '%s'", canonical, existing.Owner, filesystem.currentUUID()))
	}
	lock := &svn.Lock{
		Path:           canonical,
		Token:          t.Token,
		Owner:          owner,
		Comment:        comment,
		IsDAVComment:   t.DAVComment,
		CreationDate:   now,
		ExpirationDate: expiration,
	}
	return lock, digest, children, nil
}

// Check HEAD under the same write lock as publication.
//
// Ported from subversion/libsvn_fs_fs/lock.c (1.15.0): check_lock.
func (filesystem *FS) checkLockTargetWithRoot(ctx context.Context, head svn.Revnum, root fsapi.Root, canonical string, revision svn.Revnum) error {
	kind, err := root.CheckPath(ctx, canonical)
	if err != nil {
		return err
	}
	if kind == svn.NodeNone {
		code := svn.ErrFSNotFound
		if revision.IsValid() {
			code = svn.ErrFSOutOfDate
		}
		return svn.NewError(code, fmt.Sprintf("Path '%s' doesn't exist in HEAD revision", canonical))
	}
	if kind != svn.NodeFile {
		return svn.NewError(svn.ErrFSNotFile, fmt.Sprintf("'%s' is not a file in filesystem '%s'", canonical, filesystem.currentUUID()))
	}
	if revision > head {
		return svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("No such revision %d", revision))
	}
	if !revision.IsValid() {
		return nil
	}
	created, err := root.NodeCreatedRevision(ctx, canonical)
	if err != nil {
		return err
	}
	if created > revision {
		return svn.NewError(svn.ErrFSOutOfDate, fmt.Sprintf("Lock failed: newer version of '%s' exists", canonical))
	}
	return nil
}

func (filesystem *FS) writeLockLeaf(digest string, lock *svn.Lock, children []string, perm os.FileMode) error {
	values := svn.Props{
		"path":           []byte(lock.Path),
		"token":          []byte(lock.Token),
		"owner":          []byte(lock.Owner),
		"comment":        []byte(lock.Comment),
		"is_dav_comment": []byte("0"),
		"creation_date":  []byte(svn.FormatDate(lock.CreationDate)),
	}
	if lock.IsDAVComment {
		values["is_dav_comment"] = []byte("1")
	}
	if !lock.ExpirationDate.IsZero() {
		values["expiration_date"] = []byte(svn.FormatDate(lock.ExpirationDate.UTC()))
	}
	if len(children) > 0 {
		values["children"] = []byte(strings.Join(children, "\n") + "\n")
	}
	return writeLockFile(filesystem.lockPath(digest), values, perm)
}

// Unlock removes a lock after checking its token and owner unless breakLock is set.
func (filesystem *FS) Unlock(ctx context.Context, nodePath, token string, breakLock bool) error {
	if filesystem == nil {
		return svn.ErrIncorrectParams
	}
	errs, err := filesystem.UnlockBatch(ctx, []fsapi.BatchUnlockTarget{{Path: nodePath, Token: token}}, breakLock)
	if err != nil {
		return err
	}
	return errs[0]
}

// UnlockBatch removes locks across targets under a single repository write-lock
// acquisition and coalesces ancestor lock-index updates per directory
// (porting libsvn_fs_fs/lock.c:unlock_body).
func (filesystem *FS) UnlockBatch(ctx context.Context, targets []fsapi.BatchUnlockTarget, breakLock bool) ([]error, error) {
	if filesystem == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, nil
	}
	errs := make([]error, len(targets))
	err := filesystem.withDBLock(ctx, "write-lock", func() error {
		perm := filesystem.lockReferencePerm()
		now := time.Now()
		var dirty map[string][]string
		for i, t := range targets {
			if ctxErr := ctx.Err(); ctxErr != nil {
				errs[i] = ctxErr
				continue
			}
			canonical, digest, stepErr := filesystem.unlockOneUnderLock(ctx, t, now, breakLock, perm)
			if stepErr != nil {
				errs[i] = stepErr
				continue
			}
			if dirty == nil {
				dirty = make(map[string][]string)
			}
			scheduleLockAncestors(dirty, canonical, digest)
		}
		return filesystem.applyLockIndexUpdates(dirty, false, perm)
	})
	if err != nil {
		return nil, err
	}
	return errs, nil
}

func (filesystem *FS) unlockOneUnderLock(
	ctx context.Context,
	t fsapi.BatchUnlockTarget,
	now time.Time,
	breakLock bool,
	perm os.FileMode,
) (string, string, error) {
	canonical, err := cleanPath(t.Path)
	if err != nil {
		return "", "", err
	}
	digest := lockDigest(canonical)
	filePath := filesystem.lockPath(digest)
	lock, children, err := readLockFile(filePath)
	if err != nil {
		return "", "", err
	}
	if lock != nil && lock.Path != canonical {
		return "", "", lockError(svn.ErrFSCorrupt, "lock path digest mismatch")
	}
	if isLockExpired(lock, now) {
		lock = nil
	}
	if lock == nil || (!breakLock && t.Token != lock.Token) {
		return "", "", svn.NewError(svn.ErrFSNoSuchLock, fmt.Sprintf("No lock on path '%s' in filesystem '%s'", canonical, filesystem.currentUUID()))
	}
	if !breakLock {
		if ownerErr := fsaccess.CheckUnlockOwner(ctx, lock, filesystem.currentUUID()); ownerErr != nil {
			return "", "", ownerErr
		}
	}
	if len(children) > 0 {
		if writeErr := writeLockFile(filePath, svn.Props{"children": []byte(strings.Join(children, "\n") + "\n")}, perm); writeErr != nil {
			return "", "", writeErr
		}
	} else if rmErr := removeLockFile(filePath); rmErr != nil {
		return "", "", rmErr
	}
	return canonical, digest, nil
}

// scheduleLockAncestors records childDigest on every ancestor directory of
// nodePath up to "/" (matching libsvn_fs_fs/lock.c:schedule_index_update).
func scheduleLockAncestors(dirty map[string][]string, nodePath, childDigest string) {
	for parent := path.Dir(nodePath); ; parent = path.Dir(parent) {
		dirty[parent] = append(dirty[parent], childDigest)
		if parent == "/" {
			return
		}
	}
}

func (filesystem *FS) applyLockIndexUpdates(dirty map[string][]string, add bool, perm os.FileMode) error {
	for parent, digests := range dirty {
		if err := updateLockIndexBatch(filesystem.lockPath(lockDigest(parent)), digests, add, perm); err != nil {
			return err
		}
	}
	return nil
}

func (filesystem *FS) updateLockParents(nodePath, childDigest string, add bool) error {
	dirty := make(map[string][]string)
	scheduleLockAncestors(dirty, nodePath, childDigest)
	return filesystem.applyLockIndexUpdates(dirty, add, filesystem.lockReferencePerm())
}

func (filesystem *FS) lockReferencePerm() os.FileMode {
	if info, err := os.Stat(filepath.Join(filesystem.path, "db", "current")); err == nil {
		return info.Mode().Perm()
	}
	return txnHashFileMode
}

const (
	// maxLockFileBytes caps lock and parent-index file reads so corrupt files
	// cannot exhaust memory.
	maxLockFileBytes   int64 = 16 << 20
	lockShardDirPerm         = 0o755
	lockShardPrefixLen       = 3
)

func readLockBytes(name string) ([]byte, error) {
	data, err := svnio.ReadFileLimit(name, maxLockFileBytes)
	if err == nil {
		return data, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if errors.Is(err, svnio.ErrFileTooLarge) {
		return nil, corruptIndex("metadata file exceeds maximum size")
	}
	return nil, fmt.Errorf("read lock file %q: %w", name, err)
}

func readLockHash(data []byte) (svn.Props, error) {
	if data == nil {
		return make(svn.Props), nil
	}
	var src bytes.Reader
	src.Reset(data)
	reader := acquireRepBufReader(&src)
	defer releaseRepBufReader(reader)
	values, err := hashfile.Read(reader)
	if err != nil {
		return nil, svn.Wrap(svn.ErrFSCorrupt, fmt.Sprintf("%s: parse lock file: %s", svn.ErrFSCorrupt, err), err)
	}
	return values, nil
}

func formatSortedLockChildren(set map[string]struct{}) []byte {
	children := make([]string, 0, len(set))
	for child := range set {
		children = append(children, child)
	}
	slices.Sort(children)
	return []byte(strings.Join(children, "\n") + "\n")
}

func updateLockIndexBatch(name string, childDigests []string, add bool, perm os.FileMode) error {
	data, err := readLockBytes(name)
	if err != nil || (!add && data == nil) {
		return err
	}
	values, err := readLockHash(data)
	if err != nil {
		return err
	}
	existingChildren := strings.Fields(string(values["children"]))
	set := make(map[string]struct{}, len(existingChildren)+len(childDigests))
	for _, child := range existingChildren {
		set[child] = struct{}{}
	}
	origCount := len(set)
	for _, d := range childDigests {
		if add {
			set[d] = struct{}{}
		} else {
			delete(set, d)
		}
	}
	// Matching lock.c:add_to_digest / remove_from_digest, skip rewriting
	// unchanged parent indexes while still cleaning up empty orphan files.
	if len(set) == origCount && (add || len(set) > 0 || len(values["path"]) > 0) {
		return nil
	}
	if len(set) == 0 && len(values["path"]) == 0 {
		return removeLockFile(name)
	}
	if len(set) == 0 {
		delete(values, "children")
	} else {
		values["children"] = formatSortedLockChildren(set)
	}
	return writeLockFile(name, values, perm)
}

func openLockTempFile(dir string, perm os.FileMode) (*os.File, string, error) {
	prefix := filepath.Join(dir, ".tmp-")
	var suffix [16]byte
	createdShard := false
	for range maxTxnTempRetries {
		tmpName := prefix + string(strconv.AppendUint(suffix[:0], txnHashTmpSeq.Add(1), txnSequenceBase))
		tmp, err := os.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm) //nolint:gosec // repository-internal lock shard temp file
		if errors.Is(err, os.ErrNotExist) && !createdShard {
			if mkErr := os.MkdirAll(dir, lockShardDirPerm); mkErr != nil {
				return nil, tmpName, fmt.Errorf("create lock shard: %w", mkErr)
			}
			createdShard = true
			tmp, err = os.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm) //nolint:gosec // repository-internal lock shard temp file
		}
		if err == nil {
			return tmp, tmpName, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, tmpName, fmt.Errorf("create lock temp file %s: %w", tmpName, err)
		}
	}
	tmpName := prefix + randomUUID()
	tmp, err := os.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm) //nolint:gosec // repository-internal lock shard temp file
	if err != nil {
		return nil, tmpName, fmt.Errorf("create lock temp file %s: %w", tmpName, err)
	}
	return tmp, tmpName, nil
}

// writeLockFile writes a lock or parent-index digest file via atomic temp-file
// rename without fsync, matching subversion/libsvn_fs_fs/lock.c:59-75
// (write_digest_file -> svn_io_file_rename2(..., flush_to_disk=FALSE) +
// svn_io_copy_perms). It creates the shard directory only on ENOENT and applies
// tmp.Chmod(perm) before closing so published permissions match db/current
// regardless of the process umask.
func writeLockFile(name string, values svn.Props, perm os.FileMode) error {
	data := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(data)
	if err := hashfile.Write(data, values); err != nil {
		return fmt.Errorf("encode lock hashfile %s: %w", name, err)
	}
	tmp, tmpName, err := openLockTempFile(filepath.Dir(name), perm)
	if err != nil {
		return err
	}
	_, writeErr := tmp.Write(data.Bytes())
	var chmodErr error
	if writeErr == nil && perm != 0 {
		chmodErr = tmp.Chmod(perm)
	}
	closeErr := tmp.Close()
	if writeErr != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("write lock temp file %s: %w", tmpName, writeErr)
	}
	if chmodErr != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("chmod lock temp file %s: %w", tmpName, chmodErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close lock temp file %s: %w", tmpName, closeErr)
	}
	if err := svnio.Rename(tmpName, name); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("publish lock file %s: %w", name, err)
	}
	return nil
}

func removeLockFile(name string) error {
	if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove lock file: %w", err)
	}
	return nil
}

func lockDigest(nodePath string) string {
	digest := md5.Sum([]byte(nodePath))
	return hex.EncodeToString(digest[:])
}

func (filesystem *FS) lockPath(digest string) string {
	prefix := digest
	if len(prefix) > lockShardPrefixLen {
		prefix = prefix[:lockShardPrefixLen]
	}
	return filepath.Join(filesystem.path, "db", "locks", prefix, digest)
}

func validHexDigestString(value string, size int) bool {
	if len(value) != size*2 {
		return false
	}
	for i := range len(value) {
		b := value[i]
		if (b < '0' || b > '9') && (b < 'a' || b > 'f') && (b < 'A' || b > 'F') {
			return false
		}
	}
	return true
}

// GetLocks lists active locks at and below nodePath within the requested depth.
func (filesystem *FS) GetLocks(ctx context.Context, nodePath string, depth svn.Depth) (map[string]*svn.Lock, error) {
	if filesystem == nil {
		return nil, svn.ErrIncorrectParams
	}
	if depth == svn.DepthExclude || depth < svn.DepthUnknown || depth > svn.DepthInfinity {
		return nil, lockError(svn.ErrIncorrectParams, "invalid lock depth")
	}
	ctx = nonNilContext(ctx)
	canonical, err := cleanPath(nodePath)
	if err != nil {
		return nil, err
	}
	result := make(map[string]*svn.Lock)
	// lock.c:schedule_index_update puts every leaf in each ancestor's index.
	digest := lockDigest(canonical)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	now := time.Now()
	children, err := filesystem.collectLock(digest, canonical, depth, now, result)
	if err != nil {
		return nil, err
	}
	if depth == svn.DepthEmpty {
		return result, nil
	}
	for _, child := range children {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if !validHexDigestString(child, md5.Size) {
			return nil, lockError(svn.ErrFSCorrupt, "invalid lock digest")
		}
		if _, err := filesystem.collectLock(child, canonical, depth, now, result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (filesystem *FS) collectLock(digest, canonical string, depth svn.Depth, now time.Time, result map[string]*svn.Lock) ([]string, error) {
	lock, children, err := readLockFile(filesystem.lockPath(digest))
	if err != nil {
		return nil, err
	}
	if lock == nil {
		return children, nil
	}
	if lockDigest(lock.Path) != digest {
		return nil, lockError(svn.ErrFSCorrupt, "lock path digest mismatch")
	}
	if !isLockExpired(lock, now) && lockWithinDepth(canonical, lock.Path, depth) {
		result[lock.Path] = lock
	}
	return children, nil
}

func readLockFile(name string) (*svn.Lock, []string, error) {
	data, err := readLockBytes(name)
	if err != nil || data == nil {
		return nil, nil, err
	}
	values, err := readLockHash(data)
	if err != nil {
		return nil, nil, err
	}
	lock, err := parseLock(values)
	return lock, strings.Fields(string(values["children"])), err
}

func parseLock(values svn.Props) (*svn.Lock, error) {
	var err error
	if len(values["path"]) == 0 {
		return nil, nil
	}
	davComment := string(values["is_dav_comment"])
	if davComment != "0" && davComment != "1" {
		return nil, lockError(svn.ErrFSCorrupt, "invalid is_dav_comment in lock file")
	}
	lock := &svn.Lock{
		Path:         string(values["path"]),
		Token:        string(values["token"]),
		Owner:        string(values["owner"]),
		Comment:      string(values["comment"]),
		IsDAVComment: davComment == "1",
	}
	canonicalPath, pathErr := cleanPath(lock.Path)
	if pathErr != nil || canonicalPath == "/" || canonicalPath != lock.Path {
		return nil, lockError(svn.ErrFSCorrupt, "invalid path in lock file")
	}
	if !validLockToken(lock.Token) || lock.Owner == "" || len(values["creation_date"]) == 0 {
		return nil, lockError(svn.ErrFSCorrupt, "incomplete or invalid lock for "+lock.Path)
	}
	if strings.IndexByte(lock.Owner, 0) >= 0 || strings.IndexByte(lock.Comment, 0) >= 0 {
		return nil, lockError(svn.ErrFSCorrupt, "NUL byte in lock file")
	}
	lock.CreationDate, err = svn.ParseDate(string(values["creation_date"]))
	if err != nil {
		return nil, lockError(svn.ErrFSCorrupt, "invalid lock creation date")
	}
	if len(values["expiration_date"]) != 0 {
		lock.ExpirationDate, err = svn.ParseDate(string(values["expiration_date"]))
		if err != nil {
			return nil, lockError(svn.ErrFSCorrupt, "invalid lock expiration date")
		}
	}
	return lock, nil
}

func lockWithinDepth(parent, child string, depth svn.Depth) bool {
	if child == parent {
		return true
	}
	base := strings.TrimSuffix(parent, "/")
	if len(child) <= len(base)+1 || child[len(base)] != '/' || !strings.HasPrefix(child, base) {
		return false
	}
	relative := child[len(base)+1:]
	switch depth {
	case svn.DepthInfinity, svn.DepthUnknown:
		return true
	case svn.DepthFiles, svn.DepthImmediates:
		return !strings.Contains(relative, "/")
	case svn.DepthEmpty, svn.DepthExclude:
		return false
	}
	return false
}
