package fsfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/fsaccess"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

const (
	opaqueLockScheme          = "opaquelocktoken:"
	lockDigestStackBytes      = 256
	inlineVisitedLocksCap     = 8
	maxInitialLockChildrenCap = 256
	asciiSpace                = ' '
	asciiDEL                  = 0x7f
)

//nolint:gochecknoglobals // read-only 1-byte slices reused when serializing lock hashfiles
var (
	lockDAVFalseBytes = []byte("0")
	lockDAVTrueBytes  = []byte("1")
)

func lockError(code svn.Code, detail string) *svn.Error {
	return svn.NewError(code, code.DefaultMessage()+": "+detail)
}

// validLockToken enforces non-empty printable 7-bit ASCII bytes without
// control characters (0x20..0x7e, matching subversion/libsvn_fs/fs-loader.c:svn_fs_lock_many
// svn_ctype_isascii && !svn_ctype_iscntrl and repos.validateLockToken).
func validLockToken(value string) bool {
	if value == "" {
		return false
	}
	for i := range len(value) {
		if b := value[i]; b < asciiSpace || b >= asciiDEL {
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

func (filesystem *FS) openOptionalDBRoot() (*os.Root, error) {
	dbRoot, err := filesystem.openDBRoot()
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return dbRoot, err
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
	dbRoot, err := filesystem.openOptionalDBRoot()
	if err != nil || dbRoot == nil {
		return nil, err
	}
	defer func() { _ = dbRoot.Close() }()
	relPath := lockRelPath(lockDigest(canonical))
	lock, _, err := readLockFileInRoot(ctx.Done(), ctx.Err, dbRoot, relPath, filesystem.lockPathFromRel(relPath))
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

// Lock publishes a lock on nodePath, replacing any active lock only when steal
// is set. When token is empty, Lock generates a fresh "opaquelocktoken:<uuid>"
// URI (matching subversion/libsvn_fs_fs/lock.c:lock_body). Non-zero expiration
// timestamps before the Unix epoch fail with [svn.ErrIncorrectParams].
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
// Targets with an empty Token receive a generated "opaquelocktoken:<uuid>" URI;
// non-zero expiration timestamps prior to the Unix epoch fail upfront with
// [svn.ErrIncorrectParams] (matching libsvn_fs/fs-loader.c:svn_fs_lock_many).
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
	// Apache Subversion 1.15.0 libsvn_fs/fs-loader.c:svn_fs_lock_many rejects
	// negative apr_time_t expiration timestamps (before 1970-01-01T00:00:00Z).
	if !expiration.IsZero() && expiration.UnixMicro() < 0 {
		return nil, lockError(svn.ErrIncorrectParams, "negative lock expiration date")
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
	dbRoot, err := filesystem.openDBRoot()
	if err != nil {
		return err
	}
	defer func() { _ = dbRoot.Close() }()
	perm := lockReferencePermInRoot(dbRoot)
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
		lk, digest, children, stepErr := filesystem.prepareLockUnderLock(ctx, dbRoot, t, head, root, owner, comment, now, expiration, steal, inBatchMap)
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
	if err = filesystem.applyLockIndexUpdatesInRoot(ctx.Done(), ctx.Err, dbRoot, dirty, true, perm); err != nil {
		return err
	}
	filesystem.publishBatchLockLeavesInRoot(ctx, dbRoot, prepared, dirty, perm, results)
	return nil
}

func (filesystem *FS) publishBatchLockLeaves(
	ctx context.Context,
	prepared []preparedBatchLock,
	dirty map[string][]string,
	perm os.FileMode,
	results []fsapi.BatchLockResult,
) {
	if len(prepared) == 0 {
		return
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		for _, p := range prepared {
			results[p.index].Err = ctxErr
		}
		return
	}
	dbRoot, err := filesystem.openDBRoot()
	if err != nil {
		for _, p := range prepared {
			results[p.index].Err = err
		}
		return
	}
	defer func() { _ = dbRoot.Close() }()
	filesystem.publishBatchLockLeavesInRoot(ctx, dbRoot, prepared, dirty, perm, results)
}

func (filesystem *FS) publishBatchLockLeavesInRoot(
	ctx context.Context,
	dbRoot *os.Root,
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
		if writeErr := filesystem.writeLockLeafInRoot(dbRoot, p.digest, p.lock, children, perm); writeErr != nil {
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
	dbRoot *os.Root,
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
	if canonical == "/" {
		return nil, "", nil, lockError(svn.ErrIncorrectParams, "invalid lock parameters")
	}
	// Apache Subversion 1.15.0 libsvn_fs_fs/lock.c:lock_body generates a fresh
	// opaquelocktoken:<uuid> when the caller omits target->token.
	token := t.Token
	if token == "" {
		token = opaqueLockScheme + randomUUID()
	} else if !validLockToken(token) {
		return nil, "", nil, lockError(svn.ErrIncorrectParams, "invalid lock parameters")
	}
	if t.CheckRevision {
		if checkErr := filesystem.checkLockTargetWithRoot(ctx, head, root, canonical, t.Revision); checkErr != nil {
			return nil, "", nil, checkErr
		}
	}
	digest := lockDigest(canonical)
	relPath := lockRelPath(digest)
	existing, children, err := readLockFileInRoot(ctx.Done(), ctx.Err, dbRoot, relPath, filesystem.lockPathFromRel(relPath))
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
		Token:          token,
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

func (filesystem *FS) writeLockLeafInRoot(dbRoot *os.Root, digest string, lock *svn.Lock, children []string, perm os.FileMode) error {
	davFlag := lockDAVFalseBytes
	if lock.IsDAVComment {
		davFlag = lockDAVTrueBytes
	}
	values := svn.Props{
		"path":           []byte(lock.Path),
		"token":          []byte(lock.Token),
		"owner":          []byte(lock.Owner),
		"comment":        []byte(lock.Comment),
		"is_dav_comment": davFlag,
		"creation_date":  []byte(svn.FormatDate(lock.CreationDate)),
	}
	if !lock.ExpirationDate.IsZero() {
		values["expiration_date"] = []byte(svn.FormatDate(lock.ExpirationDate.UTC()))
	}
	if len(children) > 0 {
		values["children"] = formatLockChildrenSlice(children)
	}
	relPath := lockRelPath(digest)
	return writeLockFileInRoot(dbRoot, relPath, filesystem.lockPathFromRel(relPath), values, perm)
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
		dbRoot, err := filesystem.openDBRoot()
		if err != nil {
			return err
		}
		defer func() { _ = dbRoot.Close() }()
		perm := lockReferencePermInRoot(dbRoot)
		now := time.Now()
		var dirty map[string][]string
		for i, t := range targets {
			if ctxErr := ctx.Err(); ctxErr != nil {
				errs[i] = ctxErr
				continue
			}
			canonical, digest, stepErr := filesystem.unlockOneUnderLock(ctx, dbRoot, t, now, breakLock, perm)
			if stepErr != nil {
				errs[i] = stepErr
				continue
			}
			if dirty == nil {
				dirty = make(map[string][]string)
			}
			scheduleLockAncestors(dirty, canonical, digest)
		}
		return filesystem.applyLockIndexUpdatesInRoot(ctx.Done(), ctx.Err, dbRoot, dirty, false, perm)
	})
	if err != nil {
		return nil, err
	}
	return errs, nil
}

func (filesystem *FS) unlockOneUnderLock(
	ctx context.Context,
	dbRoot *os.Root,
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
	relPath := lockRelPath(digest)
	label := filesystem.lockPathFromRel(relPath)
	lock, children, err := readLockFileInRoot(ctx.Done(), ctx.Err, dbRoot, relPath, label)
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
		if writeErr := writeLockFileInRoot(dbRoot, relPath, label, svn.Props{"children": formatLockChildrenSlice(children)}, perm); writeErr != nil {
			return "", "", writeErr
		}
	} else if rmErr := removeLockFileInRoot(dbRoot, relPath); rmErr != nil {
		return "", "", rmErr
	}
	return canonical, digest, nil
}

// scheduleLockAncestors records childDigest on every ancestor directory of
// canonical nodePath up to "/" (matching libsvn_fs_fs/lock.c:schedule_index_update)
// using prefix slicing without repeated path.Clean allocations.
func scheduleLockAncestors(dirty map[string][]string, nodePath, childDigest string) {
	for cur := nodePath; cur != "/"; {
		slash := strings.LastIndexByte(cur, '/')
		parent := "/"
		if slash > 0 {
			parent = cur[:slash]
		}
		dirty[parent] = append(dirty[parent], childDigest)
		cur = parent
	}
}

func (filesystem *FS) applyLockIndexUpdates(dirty map[string][]string, add bool, perm os.FileMode) error {
	if len(dirty) == 0 {
		return nil
	}
	dbRoot, err := filesystem.openDBRoot()
	if err != nil {
		return err
	}
	defer func() { _ = dbRoot.Close() }()
	return filesystem.applyLockIndexUpdatesInRoot(nil, nil, dbRoot, dirty, add, perm)
}

func (filesystem *FS) applyLockIndexUpdatesInRoot(done <-chan struct{}, ctxErr func() error, dbRoot *os.Root, dirty map[string][]string, add bool, perm os.FileMode) error {
	if len(dirty) == 0 {
		return nil
	}
	parents := make([]string, 0, len(dirty))
	for parent := range dirty {
		parents = append(parents, parent)
	}
	slices.Sort(parents)
	for _, parent := range parents {
		relPath := lockRelPath(lockDigest(parent))
		if err := updateLockIndexBatchInRoot(done, ctxErr, dbRoot, relPath, filesystem.lockPathFromRel(relPath), dirty[parent], add, perm); err != nil {
			return err
		}
	}
	return nil
}

func lockReferencePermInRoot(dbRoot *os.Root) os.FileMode {
	if info, statErr := dbRoot.Lstat("current"); statErr == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() {
		return info.Mode().Perm()
	}
	return txnHashFileMode
}

func (filesystem *FS) lockReferencePerm() os.FileMode {
	dbRoot, err := filesystem.openDBRoot()
	if err != nil {
		return txnHashFileMode
	}
	perm := lockReferencePermInRoot(dbRoot)
	_ = dbRoot.Close()
	return perm
}

const (
	// maxLockFileBytes caps lock and parent-index file reads so corrupt files
	// cannot exhaust memory.
	maxLockFileBytes   int64 = 16 << 20
	lockShardDirPerm         = 0o755
	lockShardPrefixLen       = 3
)

func splitLockConfinementRoot(name string) (string, string) {
	cleanPath := filepath.Clean(name)
	shardDir := filepath.Dir(cleanPath)
	locksDir := filepath.Dir(shardDir)
	if filepath.Base(locksDir) == "locks" {
		return filepath.Dir(locksDir), filepath.Join("locks", filepath.Base(shardDir), filepath.Base(cleanPath))
	}
	return shardDir, filepath.Base(cleanPath)
}

func hasNonDirLockAncestorInRoot(root *os.Root, relPath string) bool {
	for dir := filepath.Dir(relPath); dir != "." && dir != ""; dir = filepath.Dir(dir) {
		if st, err := root.Lstat(dir); err == nil && !st.IsDir() {
			return true
		}
	}
	return false
}

func openLockFileInRootOnce(root *os.Root, relPath string, retries int) (*os.File, bool, error) {
	f, openErr := openNoFollowInRoot(root, relPath, os.O_RDONLY)
	if openErr == nil {
		return f, false, nil
	}
	if errors.Is(openErr, os.ErrNotExist) {
		return nil, false, nil
	}
	if errors.Is(openErr, svn.ErrFSCorrupt) {
		// Preserve ENOENT semantics for an in-root dangling leaf symlink via
		// metadata-only fstatat (never opening/closing any target fd that could
		// release F_SETLK), while rejecting symlinked ancestors, live in-root
		// symlinks (e.g. ../../write-lock), and escaping symlinks.
		if !hasNonDirLockAncestorInRoot(root, relPath) {
			if _, statErr := root.Stat(relPath); errors.Is(statErr, os.ErrNotExist) {
				return nil, false, nil
			}
		}
		return nil, false, lockError(svn.ErrFSCorrupt, "lock file is not a regular file")
	}
	if !errors.Is(openErr, os.ErrPermission) {
		if st, stErr := root.Lstat(relPath); stErr == nil && !st.Mode().IsRegular() {
			return nil, false, lockError(svn.ErrFSCorrupt, "lock file is not a regular file")
		}
		if hasNonDirLockAncestorInRoot(root, relPath) {
			return nil, false, lockError(svn.ErrFSCorrupt, "lock file is not a regular file")
		}
	}
	if shouldRetryConfinedOpen(openErr, retries) {
		return nil, true, nil
	}
	return nil, false, fmt.Errorf("open lock file %q: %w", relPath, openErr)
}

func readLockBytes(name string) ([]byte, error) {
	rootDir, relPath := splitLockConfinementRoot(name)
	root, err := os.OpenRoot(rootDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open lock root %q: %w", rootDir, err)
	}
	defer func() { _ = root.Close() }()
	return readLockBytesInRoot(nil, nil, root, relPath, name)
}

func openLockWithRetryInRoot(done <-chan struct{}, ctxErr func() error, root *os.Root, relPath string) (*os.File, error) {
	delay := time.Millisecond
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for retries := 0; ; retries++ {
		if ctxErr != nil {
			if cErr := ctxErr(); cErr != nil {
				return nil, cErr
			}
		}
		f, retry, err := openLockFileInRootOnce(root, relPath, retries)
		if !retry {
			return f, err
		}
		if sleepErr := sleepMetadataRetry(done, ctxErr, &timer, &delay); sleepErr != nil {
			return nil, sleepErr
		}
	}
}

func readLockBytesInRoot(done <-chan struct{}, ctxErr func() error, root *os.Root, relPath, label string) ([]byte, error) {
	f, err := openLockWithRetryInRoot(done, ctxErr, root, relPath)
	if err != nil || f == nil {
		return nil, err
	}
	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat lock file %q: %w", label, statErr)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, lockError(svn.ErrFSCorrupt, "lock file is not a regular file")
	}
	if info.Size() > maxLockFileBytes {
		_ = f.Close()
		return nil, corruptIndex("metadata file exceeds maximum size")
	}
	var reader io.Reader = f
	if maxLockFileBytes < math.MaxInt64 {
		reader = io.LimitReader(f, maxLockFileBytes+1)
	}
	data, readErr := io.ReadAll(reader)
	closeErr := f.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read lock file %q: %w", label, readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close lock file %q: %w", label, closeErr)
	}
	if int64(len(data)) > maxLockFileBytes {
		return nil, corruptIndex("metadata file exceeds maximum size")
	}
	return data, nil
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

func nextASCIIFieldString(data string) (string, string) {
	i := 0
	for i < len(data) && (data[i] == ' ' || data[i] == '\t' || data[i] == '\r' || data[i] == '\n') {
		i++
	}
	start := i
	for i < len(data) && data[i] != ' ' && data[i] != '\t' && data[i] != '\r' && data[i] != '\n' {
		i++
	}
	return data[start:i], data[i:]
}

func canonicalLowerHexString(s string) string {
	for i := range len(s) {
		c := s[i]
		if c >= 'A' && c <= 'F' {
			var lower [md5.Size * 2]byte
			copy(lower[:], s)
			for j := i; j < len(s); j++ {
				if lower[j] >= 'A' && lower[j] <= 'F' {
					lower[j] += 'a' - 'A'
				}
			}
			return string(lower[:len(s)])
		}
	}
	return s
}

func parseLockChildrenBytes(raw []byte) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	shared := string(raw)
	// Bound initial slice capacity by valid 33-byte MD5 digest lines and a small
	// ceiling so whitespace/newline padding cannot amplify allocations.
	initCap := min(len(raw)/(md5.Size*2+1)+1, maxInitialLockChildrenCap)
	var children []string
	for rest := shared; ; {
		field, after := nextASCIIFieldString(rest)
		if field == "" {
			return children, nil
		}
		if !validHexDigest(field, md5.Size) {
			return nil, lockError(svn.ErrFSCorrupt, "invalid lock digest")
		}
		if children == nil {
			children = make([]string, 0, initCap)
		}
		children = append(children, canonicalLowerHexString(field))
		rest = after
	}
}

func formatLockChildrenSlice(children []string) []byte {
	total := 0
	for _, child := range children {
		total += len(child) + 1
	}
	out := make([]byte, 0, total)
	for _, child := range children {
		out = append(out, child...)
		out = append(out, '\n')
	}
	return out
}

func formatSortedLockChildren(set map[string]struct{}) []byte {
	children := make([]string, 0, len(set))
	for child := range set {
		children = append(children, child)
	}
	slices.Sort(children)
	return formatLockChildrenSlice(children)
}

func buildUpdatedLockChildren(raw []byte, childDigests []string, add bool) (map[string]struct{}, int, error) {
	var set map[string]struct{}
	if len(raw) > 0 {
		shared := string(raw)
		initCap := min(len(raw)/(md5.Size*2+1)+1, maxInitialLockChildrenCap) + len(childDigests)
		for rest := shared; ; {
			field, after := nextASCIIFieldString(rest)
			if field == "" {
				break
			}
			rest = after
			if !validHexDigest(field, md5.Size) {
				return nil, 0, lockError(svn.ErrFSCorrupt, "invalid lock digest")
			}
			if set == nil {
				set = make(map[string]struct{}, initCap)
			}
			set[canonicalLowerHexString(field)] = struct{}{}
		}
	}
	origCount := len(set)
	if add && set == nil && len(childDigests) > 0 {
		set = make(map[string]struct{}, len(childDigests))
	}
	for _, d := range childDigests {
		canon := canonicalLowerHexString(d)
		if add {
			set[canon] = struct{}{}
		} else {
			delete(set, canon)
		}
	}
	return set, origCount, nil
}

func updateLockIndexBatch(name string, childDigests []string, add bool, perm os.FileMode) error {
	rootDir, relPath := splitLockConfinementRoot(name)
	root, err := os.OpenRoot(rootDir)
	if errors.Is(err, os.ErrNotExist) && !add {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open lock root %q: %w", rootDir, err)
	}
	defer func() { _ = root.Close() }()
	return updateLockIndexBatchInRoot(nil, nil, root, relPath, name, childDigests, add, perm)
}

func updateLockIndexBatchInRoot(done <-chan struct{}, ctxErr func() error, root *os.Root, relPath, label string, childDigests []string, add bool, perm os.FileMode) error {
	data, err := readLockBytesInRoot(done, ctxErr, root, relPath, label)
	if err != nil || (!add && data == nil) {
		return err
	}
	if data == nil && len(childDigests) == 1 {
		return writeLockFileInRoot(root, relPath, label, svn.Props{"children": formatLockChildrenSlice(childDigests)}, perm)
	}
	values, err := readLockHash(data)
	if err != nil {
		return err
	}
	set, origCount, err := buildUpdatedLockChildren(values["children"], childDigests, add)
	if err != nil {
		return err
	}
	// Matching lock.c:add_to_digest / remove_from_digest, skip rewriting
	// unchanged parent indexes while still cleaning up empty orphan files.
	if len(set) == origCount && (add || len(set) > 0 || len(values["path"]) > 0) {
		return nil
	}
	if len(set) == 0 && len(values["path"]) == 0 {
		return removeLockFileInRoot(root, relPath)
	}
	if len(set) == 0 {
		delete(values, "children")
	} else {
		values["children"] = formatSortedLockChildren(set)
	}
	return writeLockFileInRoot(root, relPath, label, values, perm)
}

func openLockTempFileInRoot(root *os.Root, relDir string, perm os.FileMode) (*os.File, string, error) {
	prefix := ".tmp-"
	if relDir != "." && relDir != "" {
		prefix = filepath.Join(relDir, ".tmp-")
	}
	var suffix [16]byte
	createdShard := false
	for range maxTxnTempRetries {
		tmpRel := prefix + string(strconv.AppendUint(suffix[:0], txnHashTmpSeq.Add(1), txnSequenceBase))
		tmp, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if errors.Is(err, os.ErrNotExist) && !createdShard && relDir != "." && relDir != "" {
			if mkErr := root.MkdirAll(relDir, lockShardDirPerm); mkErr != nil {
				return nil, tmpRel, fmt.Errorf("create lock shard: %w", mkErr)
			}
			createdShard = true
			tmp, err = root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		}
		if err == nil {
			return tmp, tmpRel, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, tmpRel, fmt.Errorf("create lock temp file %s: %w", tmpRel, err)
		}
	}
	tmpRel := prefix + randomUUID()
	tmp, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return nil, tmpRel, fmt.Errorf("create lock temp file %s: %w", tmpRel, err)
	}
	return tmp, tmpRel, nil
}

func stageLockTemp(tmp *os.File, data []byte, perm os.FileMode) (os.FileInfo, error) {
	tmpInfo, err := tmp.Stat()
	if err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil {
		// Apply final read-only/permission attributes directly on the open staged
		// handle BEFORE closing or renaming so any attribute error leaves an
		// existing destination lock untouched; on POSIX keep owner-read (0400)
		// until pinLockTempBeforeClose opens the separate O_RDONLY pin.
		stagePerm := perm
		if runtime.GOOS != "windows" {
			stagePerm |= 0o400
		}
		err = tmp.Chmod(stagePerm)
	}
	if err != nil {
		_ = tmp.Close()
		return tmpInfo, fmt.Errorf("write lock temp file: %w", err)
	}
	return tmpInfo, nil
}

func pinLockTempBeforeClose(root *os.Root, tmpRel string, tmp *os.File, tmpInfo os.FileInfo, perm os.FileMode, corruptMsg string) (*os.File, error) {
	if runtime.GOOS == "windows" {
		if closeErr := tmp.Close(); closeErr != nil {
			return nil, fmt.Errorf("close lock temp file: %w", closeErr)
		}
		return nil, nil //nolint:nilnil // Windows closes all handles before rename so replacement succeeds
	}
	// Open a separate read-only descriptor with kernel O_NOFOLLOW (never
	// traversing even an in-root symlink such as ../../write-lock), then close
	// and check the writable tmp handle BEFORE renaming so delayed writeback
	// errors abort without overwriting an existing lock.
	pin, err := openReadOnlyPinNoFollow(root, tmpRel, tmpInfo, corruptMsg)
	if err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if perm&0o400 == 0 {
		if chmodErr := tmp.Chmod(perm); chmodErr != nil {
			if pin != nil {
				_ = pin.Close()
			}
			_ = tmp.Close()
			return nil, fmt.Errorf("chmod lock temp file: %w", chmodErr)
		}
	}
	if closeErr := tmp.Close(); closeErr != nil {
		if pin != nil {
			_ = pin.Close()
		}
		return nil, fmt.Errorf("close lock temp file: %w", closeErr)
	}
	return pin, nil
}

type lockBackup struct {
	root     *os.Root
	prevInfo os.FileInfo
	linkRel  string
	fallback destBackup
}

func (b *lockBackup) close() {
	if b.linkRel != "" && b.root != nil {
		removeVerifiedLinkInRoot(b.root, b.linkRel, b.prevInfo)
	}
	b.linkRel = ""
	b.fallback.close()
}

func lockBackupTempPrefix(relPath, base string) string {
	relDir := filepath.Dir(relPath)
	if relDir == "." || relDir == "" {
		return base
	}
	return filepath.Join(relDir, base)
}

func prepareLockWindowsBackup(root *os.Root, relPath string, dstInfo os.FileInfo) (os.FileInfo, destBackup, error) {
	src, err := openNoFollowInRoot(root, relPath, os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return nil, destBackup{}, nil
	}
	if errors.Is(err, svn.ErrFSCorrupt) {
		return nil, destBackup{}, lockError(svn.ErrFSCorrupt, "lock file is not a regular file")
	}
	if err != nil {
		return nil, destBackup{}, fmt.Errorf("open lock backup %s: %w", relPath, err)
	}
	srcInfo, sErr := src.Stat()
	if sErr != nil || !srcInfo.Mode().IsRegular() || !os.SameFile(dstInfo, srcInfo) || aliasesDBLockFile(root, srcInfo) {
		_ = src.Close()
		return nil, destBackup{}, lockError(svn.ErrFSCorrupt, "lock file changed before replacement")
	}
	data, readErr := io.ReadAll(io.LimitReader(src, maxLockFileBytes+1))
	closeErr := src.Close()
	if readErr != nil {
		return nil, destBackup{}, fmt.Errorf("read lock backup %s: %w", relPath, readErr)
	}
	if closeErr != nil {
		return nil, destBackup{}, fmt.Errorf("close lock backup %s: %w", relPath, closeErr)
	}
	if int64(len(data)) > maxLockFileBytes {
		return nil, destBackup{}, corruptIndex("metadata file exceeds maximum size")
	}
	return srcInfo, destBackup{hasPrev: true, perm: srcInfo.Mode().Perm(), prevBytes: data}, nil
}

func prepareLockBackupInRoot(root *os.Root, relPath string) (os.FileInfo, lockBackup, error) {
	dstInfo, statErr := root.Lstat(relPath)
	if errors.Is(statErr, os.ErrNotExist) {
		return nil, lockBackup{}, nil
	}
	if statErr != nil {
		return nil, lockBackup{}, fmt.Errorf("stat lock file %s: %w", relPath, statErr)
	}
	if dstInfo.Mode()&os.ModeSymlink != 0 || !dstInfo.Mode().IsRegular() || aliasesDBLockFile(root, dstInfo) {
		return nil, lockBackup{}, lockError(svn.ErrFSCorrupt, "lock file is not a regular file")
	}
	if runtime.GOOS == "windows" {
		srcInfo, fb, err := prepareLockWindowsBackup(root, relPath, dstInfo)
		return srcInfo, lockBackup{root: root, prevInfo: srcInfo, fallback: fb}, err
	}
	// On POSIX, back up the existing lock entry via linkat(..., 0) without
	// opening or closing any file descriptor, so hard-link aliases (in-repo or
	// cross-repo) can never release process-owned POSIX F_SETLK locks during
	// LockBatch, UnlockBatch, or Commit.
	linkRel, err := linkNamedBackupInRoot(root, relPath, lockBackupTempPrefix(relPath, ".lock-bak-"), dstInfo, "lock file changed before replacement")
	if err == nil {
		return dstInfo, lockBackup{root: root, prevInfo: dstInfo, linkRel: linkRel}, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, lockBackup{}, nil
	}
	if errors.Is(err, svn.ErrFSCorrupt) {
		return nil, lockBackup{}, lockError(svn.ErrFSCorrupt, "lock file changed before replacement")
	}
	return nil, lockBackup{}, err
}

func preserveLockBackupErr(root *os.Root, bak *lockBackup, relPath string, cause error) error {
	preservedPath := filepath.Join(root.Name(), bak.linkRel)
	bak.linkRel = ""
	return fmt.Errorf("restore %s (backup preserved at %s): %w", relPath, preservedPath, cause)
}

func restoreLockLinkBackupInRoot(root *os.Root, relPath string, bak *lockBackup, prevInfo os.FileInfo, corruptMsg string, afterRestoreRename func()) error {
	if curInfo, err := root.Lstat(relPath); err == nil && curInfo.Mode()&os.ModeSymlink == 0 && curInfo.Mode().IsRegular() && prevInfo != nil && os.SameFile(prevInfo, curInfo) {
		return nil
	}
	bakInfo, err := root.Lstat(bak.linkRel)
	if err != nil {
		return preserveLockBackupErr(root, bak, relPath, fmt.Errorf("stat lock backup: %w", err))
	}
	if bakInfo.Mode()&os.ModeSymlink != 0 || !bakInfo.Mode().IsRegular() || prevInfo == nil || !os.SameFile(prevInfo, bakInfo) {
		return svn.NewError(svn.ErrFSCorrupt, corruptMsg)
	}
	restoreRel, err := linkNamedBackupInRoot(root, bak.linkRel, lockBackupTempPrefix(relPath, ".lock-restore-"), prevInfo, corruptMsg)
	if err != nil {
		return preserveLockBackupErr(root, bak, relPath, err)
	}
	if cur, cErr := root.Lstat(relPath); cErr == nil && (cur.Mode()&os.ModeSymlink != 0 || cur.IsDir()) {
		_ = root.Remove(relPath)
	}
	if err = renameInDBRootRetry(root, restoreRel, relPath); err != nil {
		removeVerifiedLinkInRoot(root, restoreRel, prevInfo)
		return preserveLockBackupErr(root, bak, relPath, err)
	}
	if afterRestoreRename != nil {
		afterRestoreRename()
	}
	if err = verifyStagedEntryInRoot(root, relPath, prevInfo, corruptMsg); err != nil {
		return preserveLockBackupErr(root, bak, relPath, err)
	}
	return nil
}

func restoreLockBackupInRoot(root *os.Root, relPath string, bak *lockBackup, prevInfo os.FileInfo, corruptMsg string) error {
	defer bak.close()
	if bak.linkRel != "" {
		return restoreLockLinkBackupInRoot(root, relPath, bak, prevInfo, corruptMsg, nil)
	}
	return restorePinnedBackupInRoot(root, relPath, &bak.fallback, prevInfo, corruptMsg)
}

type lockPublishState struct {
	tmpRel      string
	relPath     string
	tmp         *os.File
	tmpInfo     os.FileInfo
	perm        os.FileMode
	prevInfo    os.FileInfo
	bak         lockBackup
	afterRename func()
}

func publishPinnedLockInRoot(root *os.Root, st *lockPublishState) error {
	const corruptMsg = "staged lock file changed during publication"
	defer st.bak.close()
	pin, err := pinLockTempBeforeClose(root, st.tmpRel, st.tmp, st.tmpInfo, st.perm, corruptMsg)
	if err != nil {
		cleanupStagedTempInRoot(root, st.tmpRel, st.tmpInfo)
		return err
	}
	closePin := func() {
		if pin != nil {
			_ = pin.Close()
		}
	}
	if err = verifyStagedEntryInRoot(root, st.tmpRel, st.tmpInfo, corruptMsg); err != nil {
		closePin()
		cleanupStagedTempInRoot(root, st.tmpRel, st.tmpInfo)
		return err
	}
	if err = renameInDBRootRetry(root, st.tmpRel, st.relPath); err != nil {
		closePin()
		return errors.Join(err, restoreLockBackupInRoot(root, st.relPath, &st.bak, st.prevInfo, corruptMsg), cleanupVerifiedTempInRoot(root, st.tmpRel, st.tmpInfo))
	}
	if st.afterRename != nil {
		st.afterRename()
	}
	if err = verifyStagedEntryInRoot(root, st.relPath, st.tmpInfo, corruptMsg); err != nil {
		closePin()
		return errors.Join(err, restoreLockBackupInRoot(root, st.relPath, &st.bak, st.prevInfo, corruptMsg), cleanupVerifiedTempInRoot(root, st.tmpRel, st.tmpInfo))
	}
	if pin != nil {
		if closeErr := pin.Close(); closeErr != nil {
			return errors.Join(fmt.Errorf("finalize lock file %s: %w", st.relPath, closeErr), restoreLockBackupInRoot(root, st.relPath, &st.bak, st.prevInfo, corruptMsg))
		}
	}
	return nil
}

// writeLockFile writes a lock or parent-index digest file via atomic temp-file
// rename without fsync confined under os.OpenRoot(<repo>/db), matching
// subversion/libsvn_fs_fs/lock.c:59-75 (write_digest_file ->
// svn_io_file_rename2(..., flush_to_disk=FALSE) + svn_io_copy_perms). It
// creates the shard directory only on ENOENT, pins staged identity across
// publication, and rolls back to the verified prior destination on post-rename
// verification failure.
func writeLockFile(name string, values svn.Props, perm os.FileMode) error {
	rootDir, relPath := splitLockConfinementRoot(name)
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return fmt.Errorf("open lock root %q: %w", rootDir, err)
	}
	defer func() { _ = root.Close() }()
	return writeLockFileInRoot(root, relPath, name, values, perm)
}

func writeLockFileInRoot(root *os.Root, relPath, label string, values svn.Props, perm os.FileMode) error {
	data := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(data)
	if err := hashfile.Write(data, values); err != nil {
		return fmt.Errorf("encode lock hashfile %s: %w", label, err)
	}
	if hasNonDirLockAncestorInRoot(root, relPath) {
		return lockError(svn.ErrFSCorrupt, "lock file is not a regular file")
	}
	prevInfo, bak, err := prepareLockBackupInRoot(root, relPath)
	if err != nil {
		return err
	}
	openMode := perm | 0o600
	tmp, tmpRel, err := openLockTempFileInRoot(root, filepath.Dir(relPath), openMode)
	if err != nil {
		bak.close()
		return err
	}
	tmpInfo, err := stageLockTemp(tmp, data.Bytes(), perm)
	if err != nil {
		bak.close()
		cleanupStagedTempInRoot(root, tmpRel, tmpInfo)
		return err
	}
	return publishPinnedLockInRoot(root, &lockPublishState{
		tmpRel:   tmpRel,
		relPath:  relPath,
		tmp:      tmp,
		tmpInfo:  tmpInfo,
		perm:     perm,
		prevInfo: prevInfo,
		bak:      bak,
	})
}

func removeLockFile(name string) error {
	rootDir, relPath := splitLockConfinementRoot(name)
	root, err := os.OpenRoot(rootDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open lock root %q: %w", rootDir, err)
	}
	defer func() { _ = root.Close() }()
	return removeLockFileInRoot(root, relPath)
}

func removeLockFileInRoot(root *os.Root, relPath string) error {
	if hasNonDirLockAncestorInRoot(root, relPath) {
		return lockError(svn.ErrFSCorrupt, "lock file is not a regular file")
	}
	if st, stErr := root.Lstat(relPath); stErr == nil && (st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular()) {
		return lockError(svn.ErrFSCorrupt, "lock file is not a regular file")
	}
	return removeInDBRootIfExists(root, relPath)
}

const lowerHexDigits = "0123456789abcdef"

func lockDigest(nodePath string) string {
	var digest [md5.Size]byte
	if len(nodePath) <= lockDigestStackBytes {
		var stack [lockDigestStackBytes]byte
		n := copy(stack[:], nodePath)
		digest = md5.Sum(stack[:n])
	} else {
		digest = lockDigestLong(nodePath)
	}
	var hexBuf [md5.Size * 2]byte
	for i, b := range digest {
		hexBuf[i*2] = lowerHexDigits[b>>4]
		hexBuf[i*2+1] = lowerHexDigits[b&0x0f]
	}
	return string(hexBuf[:])
}

func lockDigestLong(nodePath string) [md5.Size]byte {
	bufPtr, ok := fnvChecksumBufferPool.Get().(*[fnvChecksumChunkSize]byte)
	if !ok || bufPtr == nil {
		bufPtr = new([fnvChecksumChunkSize]byte)
	}
	defer fnvChecksumBufferPool.Put(bufPtr)
	h := acquireRepHash(&repMD5Pool, md5.New)
	defer releasePooledMD5(h)
	buf := bufPtr[:]
	for off := 0; off < len(nodePath); {
		n := copy(buf, nodePath[off:])
		_, _ = h.Write(buf[:n])
		off += n
	}
	var digest [md5.Size]byte
	copy(digest[:], h.Sum(buf[:0]))
	return digest
}

type visitedLockDigests struct {
	inline [inlineVisitedLocksCap]string
	count  int
	spill  map[string]struct{}
}

func (v *visitedLockDigests) mark(digest string) bool {
	for i := range min(v.count, len(v.inline)) {
		if v.inline[i] == digest {
			return false
		}
	}
	if v.spill != nil {
		if _, exists := v.spill[digest]; exists {
			return false
		}
		v.spill[digest] = struct{}{}
		return true
	}
	if v.count < len(v.inline) {
		v.inline[v.count] = digest
		v.count++
		return true
	}
	v.spill = make(map[string]struct{}, len(v.inline)+4)
	for _, existing := range v.inline {
		v.spill[existing] = struct{}{}
	}
	v.spill[digest] = struct{}{}
	return true
}

func lockRelPath(digest string) string {
	prefix := digest
	if len(prefix) > lockShardPrefixLen {
		prefix = prefix[:lockShardPrefixLen]
	}
	return "locks" + string(filepath.Separator) + prefix + string(filepath.Separator) + digest
}

func (filesystem *FS) lockPathFromRel(relPath string) string {
	return filesystem.path + string(filepath.Separator) + "db" + string(filepath.Separator) + relPath
}

func (filesystem *FS) lockPath(digest string) string {
	return filesystem.lockPathFromRel(lockRelPath(digest))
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
	dbRoot, err := filesystem.openOptionalDBRoot()
	if err != nil || dbRoot == nil {
		return result, err
	}
	defer func() { _ = dbRoot.Close() }()
	now := time.Now()
	children, err := filesystem.collectLockInRoot(ctx, dbRoot, digest, canonical, depth, now, result)
	if err != nil || depth == svn.DepthEmpty || len(children) == 0 {
		return result, err
	}
	var visited visitedLockDigests
	visited.mark(digest)
	for _, child := range children {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if !validHexDigest(child, md5.Size) {
			return nil, lockError(svn.ErrFSCorrupt, "invalid lock digest")
		}
		if !visited.mark(child) {
			continue
		}
		if _, err := filesystem.collectLockInRoot(ctx, dbRoot, child, canonical, depth, now, result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (filesystem *FS) collectLockInRoot(ctx context.Context, dbRoot *os.Root, digest, canonical string, depth svn.Depth, now time.Time, result map[string]*svn.Lock) ([]string, error) {
	relPath := lockRelPath(digest)
	lock, children, err := readLockFileInRoot(ctx.Done(), ctx.Err, dbRoot, relPath, filesystem.lockPathFromRel(relPath))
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
	return decodeLockAndChildren(data)
}

func readLockFileInRoot(done <-chan struct{}, ctxErr func() error, root *os.Root, relPath, label string) (*svn.Lock, []string, error) {
	data, err := readLockBytesInRoot(done, ctxErr, root, relPath, label)
	if err != nil || data == nil {
		return nil, nil, err
	}
	return decodeLockAndChildren(data)
}

func decodeLockAndChildren(data []byte) (*svn.Lock, []string, error) {
	values, err := readLockHash(data)
	if err != nil {
		return nil, nil, err
	}
	lock, err := parseLock(values)
	if err != nil {
		return nil, nil, err
	}
	children, err := parseLockChildrenBytes(values["children"])
	if err != nil {
		return nil, nil, err
	}
	return lock, children, nil
}

func parseLock(values svn.Props) (*svn.Lock, error) {
	var err error
	if len(values["path"]) == 0 {
		return nil, nil
	}
	davComment := values["is_dav_comment"]
	if len(davComment) != 1 || (davComment[0] != '0' && davComment[0] != '1') {
		return nil, lockError(svn.ErrFSCorrupt, "invalid is_dav_comment in lock file")
	}
	lock := &svn.Lock{
		Path:         string(values["path"]),
		Token:        string(values["token"]),
		Owner:        string(values["owner"]),
		Comment:      string(values["comment"]),
		IsDAVComment: davComment[0] == '1',
	}
	if !isCanonicalLockPath(lock.Path) {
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

func isCanonicalLockPath(value string) bool {
	if len(value) <= 1 || value[0] != '/' || value[len(value)-1] == '/' || hasASCIIControl(value) {
		return false
	}
	for seg := range strings.SplitSeq(value[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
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
