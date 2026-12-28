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
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/internal/fsaccess"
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
	if lock != nil && !lock.ExpirationDate.IsZero() && time.Now().After(lock.ExpirationDate) {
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
	canonical, err := cleanPath(nodePath)
	if err != nil {
		return nil, err
	}
	if canonical == "/" || !validLockToken(token) || owner == "" || strings.IndexByte(owner, 0) >= 0 || strings.IndexByte(comment, 0) >= 0 {
		return nil, lockError(svn.ErrIncorrectParams, "invalid lock parameters")
	}
	var result *svn.Lock
	err = filesystem.withDBLock(ctx, "write-lock", func() error {
		target, check := fsaccess.GetLockTarget(ctx)
		if check {
			if checkErr := filesystem.checkLockTarget(ctx, canonical, target.Revision); checkErr != nil {
				return checkErr
			}
		}
		existing, getLockErr := filesystem.GetLock(ctx, canonical)
		if getLockErr != nil {
			return getLockErr
		}
		if existing != nil && !steal {
			return svn.NewError(svn.ErrFSPathAlreadyLocked, fmt.Sprintf("Path '%s' is already locked by user '%s' in filesystem '%s'", canonical, existing.Owner, filesystem.currentUUID()))
		}
		result = &svn.Lock{Path: canonical, Token: token, Owner: owner, Comment: comment, IsDAVComment: target.DAVComment, CreationDate: time.Now().UTC(), ExpirationDate: expiration}
		return filesystem.writeLock(result)
	})
	return result, err
}

// Check HEAD under the same write lock as publication.
//
// Ported from subversion/libsvn_fs_fs/lock.c (1.15.0): check_lock.
func (filesystem *FS) checkLockTarget(ctx context.Context, canonical string, revision svn.Revnum) error {
	head, err := filesystem.YoungestRevision(ctx)
	if err != nil {
		return err
	}
	root, err := filesystem.RevisionRoot(ctx, head)
	if err != nil {
		return err
	}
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

func (filesystem *FS) writeLock(lock *svn.Lock) error {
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
	digest := lockDigest(lock.Path)
	if err := writeLockFile(filesystem.lockPath(digest), values); err != nil {
		return err
	}
	return filesystem.updateLockParents(lock.Path, digest, true)
}

// Unlock removes a lock after checking its token and owner unless breakLock is set.
func (filesystem *FS) Unlock(ctx context.Context, nodePath, token string, breakLock bool) error {
	if filesystem == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	canonical, err := cleanPath(nodePath)
	if err != nil {
		return err
	}
	return filesystem.withDBLock(ctx, "write-lock", func() error {
		lock, err := filesystem.GetLock(ctx, canonical)
		if err != nil {
			return err
		}
		if lock == nil || !breakLock && token != lock.Token {
			return svn.NewError(svn.ErrFSNoSuchLock, fmt.Sprintf("No lock on path '%s' in filesystem '%s'", canonical, filesystem.currentUUID()))
		}
		if !breakLock {
			if err := fsaccess.CheckUnlockOwner(ctx, lock, filesystem.currentUUID()); err != nil {
				return err
			}
		}
		digest := lockDigest(canonical)
		if err := removeLockFile(filesystem.lockPath(digest)); err != nil {
			return err
		}
		return filesystem.updateLockParents(canonical, digest, false)
	})
}

func (filesystem *FS) updateLockParents(nodePath, childDigest string, add bool) error {
	// Repository paths are always '/'-separated; use path.Dir rather than
	// filepath.Dir so Windows volume/UNC rules never alter repository paths.
	for parent := path.Dir(nodePath); ; parent = path.Dir(parent) {
		if err := updateLockIndex(filesystem.lockPath(lockDigest(parent)), childDigest, add); err != nil {
			return err
		}
		if parent == "/" {
			return nil
		}
	}
}

const (
	// maxLockFileBytes caps lock and parent-index file reads so corrupt files
	// cannot exhaust memory.
	maxLockFileBytes   int64 = 16 << 20
	lockShardDirPerm         = 0o755
	lockShardPrefixLen       = 3
)

func updateLockIndex(name, childDigest string, add bool) error {
	values := make(svn.Props)
	data, err := readBoundedFile(name, maxLockFileBytes)
	if err == nil {
		values, err = hashfile.Read(bytes.NewReader(data))
		if err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		if errors.Is(err, svn.ErrFSCorrupt) {
			return err
		}
		return fmt.Errorf("read parent lock index: %w", err)
	}
	children := strings.Fields(string(values["children"]))
	set := make(map[string]bool, len(children)+1)
	for _, child := range children {
		set[child] = true
	}
	if add {
		set[childDigest] = true
	} else {
		delete(set, childDigest)
	}
	children = children[:0]
	for child := range set {
		children = append(children, child)
	}
	slices.Sort(children)
	if len(children) == 0 {
		return removeLockFile(name)
	}
	values["children"] = []byte(strings.Join(children, "\n") + "\n")
	return writeLockFile(name, values)
}

func writeLockFile(name string, values svn.Props) error {
	if err := os.MkdirAll(filepath.Dir(name), lockShardDirPerm); err != nil {
		return fmt.Errorf("create lock shard: %w", err)
	}
	return writeHashAtomic(name, values)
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
	children, err := filesystem.collectLock(digest, canonical, depth, result)
	if err != nil {
		return nil, err
	}
	if depth == svn.DepthEmpty {
		return result, nil
	}
	var hexScratch [md5.Size]byte
	for _, child := range children {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if len(child) != md5.Size*2 {
			return nil, lockError(svn.ErrFSCorrupt, "invalid lock digest")
		}
		if _, err := hex.Decode(hexScratch[:], []byte(child)); err != nil {
			return nil, lockError(svn.ErrFSCorrupt, "invalid lock digest")
		}
		if _, err := filesystem.collectLock(child, canonical, depth, result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (filesystem *FS) collectLock(digest, canonical string, depth svn.Depth, result map[string]*svn.Lock) ([]string, error) {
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
	if (lock.ExpirationDate.IsZero() || time.Now().Before(lock.ExpirationDate)) && lockWithinDepth(canonical, lock.Path, depth) {
		result[lock.Path] = lock
	}
	return children, nil
}

func readLockFile(name string) (*svn.Lock, []string, error) {
	data, err := readBoundedFile(name, maxLockFileBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		if errors.Is(err, svn.ErrFSCorrupt) {
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("read lock file: %w", err)
	}
	values, err := hashfile.Read(bytes.NewReader(data))
	if err != nil {
		return nil, nil, svn.Wrap(svn.ErrFSCorrupt, fmt.Sprintf("%s: parse lock file: %s", svn.ErrFSCorrupt, err), err)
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
	if lock.Token == "" || lock.Owner == "" || len(values["is_dav_comment"]) == 0 || len(values["creation_date"]) == 0 {
		return nil, lockError(svn.ErrFSCorrupt, "incomplete lock for "+lock.Path)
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
