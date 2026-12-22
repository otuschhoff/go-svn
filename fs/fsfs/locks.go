package fsfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/internal/fsaccess"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

// GetLock returns the active lock on nodePath, or nil if there is none.
func (filesystem *FS) GetLock(ctx context.Context, nodePath string) (*svn.Lock, error) {
	if err := ctx.Err(); err != nil {
		return nil, errctx.Wrap("look up lock", err)
	}
	canonical, err := cleanPath(nodePath)
	if err != nil {
		return nil, err
	}
	lock, _, err := readLockFile(filesystem.lockPath(lockDigest(canonical)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if lock != nil && lock.Path != canonical {
		return nil, fmt.Errorf("%w: lock path digest mismatch", svn.ErrFSCorrupt)
	}
	if lock != nil && !lock.ExpirationDate.IsZero() && time.Now().After(lock.ExpirationDate) {
		return nil, nil
	}
	return lock, nil
}

// Lock publishes a lock on nodePath, replacing any active lock only when steal is set.
func (filesystem *FS) Lock(ctx context.Context, nodePath, token, owner, comment string, expiration time.Time, steal bool) (*svn.Lock, error) {
	canonical, err := cleanPath(nodePath)
	if err != nil {
		return nil, err
	}
	if canonical == "/" || token == "" || owner == "" {
		return nil, fmt.Errorf("%w: invalid lock parameters", svn.ErrIncorrectParams)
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
			return fmt.Errorf("%w: %s", svn.ErrFSPathAlreadyLocked, canonical)
		}
		result = &svn.Lock{Path: canonical, Token: token, Owner: owner, Comment: comment, IsDAVComment: target.DAVComment, CreationDate: time.Now().UTC(), ExpirationDate: expiration}
		return filesystem.writeLock(result)
	})
	return result, err
}

// libsvn_fs_fs/lock.c:715-814: check HEAD under the same write lock as publication.
func (filesystem *FS) checkLockTarget(ctx context.Context, canonical string, revision svn.Revnum) error {
	head, err := filesystem.YoungestRevision(ctx)
	if err != nil {
		return err
	}
	root, err := filesystem.revisionRoot(ctx, head)
	if err != nil {
		return err
	}
	kind, err := root.CheckPath(ctx, canonical)
	if err != nil {
		return err
	}
	if kind != svn.NodeFile {
		return svn.ErrFSNotFile
	}
	if revision > head {
		return svn.ErrFSNoSuchRevision
	}
	if !revision.IsValid() {
		return nil
	}
	created, err := root.NodeCreatedRevision(ctx, canonical)
	if err != nil {
		return err
	}
	if created > revision {
		return svn.ErrFSOutOfDate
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
	canonical, err := cleanPath(nodePath)
	if err != nil {
		return err
	}
	return filesystem.withDBLock(ctx, "write-lock", func() error {
		lock, err := filesystem.GetLock(ctx, canonical)
		if err != nil {
			return err
		}
		if lock == nil {
			return fmt.Errorf("%w: %s", svn.ErrFSNoSuchLock, canonical)
		}
		if !breakLock {
			if token != lock.Token {
				return fmt.Errorf("%w: %s", svn.ErrFSBadLockToken, canonical)
			}
			if err := fsaccess.CheckOwner(ctx, lock); err != nil {
				return err //nolint:wrapcheck // CheckOwner returns the bare svn.ErrFSNoUser or a detailed *svn.Error.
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
	for parent := filepath.ToSlash(filepath.Dir(nodePath)); ; parent = filepath.ToSlash(filepath.Dir(parent)) {
		if !strings.HasPrefix(parent, "/") {
			parent = "/" + parent
		}
		if err := updateLockIndex(filesystem.lockPath(lockDigest(parent)), childDigest, add); err != nil {
			return err
		}
		if parent == "/" {
			return nil
		}
	}
}

func updateLockIndex(name, childDigest string, add bool) error {
	values := make(svn.Props)
	data, err := os.ReadFile(name) //nolint:gosec // The parent index path is derived from a local MD5 digest.
	if err == nil {
		values, err = hashfile.Read(bytes.NewReader(data))
		if err != nil {
			return errctx.Wrap("parse parent lock index", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return errctx.Wrap("read parent lock index", err)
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
	sort.Strings(children)
	if len(children) == 0 {
		return removeLockFile(name)
	}
	values["children"] = []byte(strings.Join(children, "\n") + "\n")
	return writeLockFile(name, values)
}

func writeLockFile(name string, values svn.Props) error {
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil { //nolint:gosec // FSFS lock shards use repository directory permissions subject to umask.
		return errctx.Wrap("create lock shard", err)
	}
	return writeHashAtomic(name, values)
}

func removeLockFile(name string) error {
	err := os.Remove(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return errctx.Wrap("remove lock file", err)
}

func lockDigest(nodePath string) string {
	digest := md5.Sum([]byte(nodePath))
	return hex.EncodeToString(digest[:])
}

func (filesystem *FS) lockPath(digest string) string {
	return filepath.Join(filesystem.path, "db", "locks", digest[:3], digest)
}

// GetLocks lists active locks at and below nodePath within the requested depth.
func (filesystem *FS) GetLocks(ctx context.Context, nodePath string, depth svn.Depth) (map[string]*svn.Lock, error) {
	canonical, err := cleanPath(nodePath)
	if err != nil {
		return nil, err
	}
	result := make(map[string]*svn.Lock)
	// lock.c:schedule_index_update puts every leaf in each ancestor's index.
	digest := lockDigest(canonical)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, errctx.Wrap("list locks", ctxErr)
	}
	children, err := filesystem.collectLock(digest, canonical, depth, result)
	if err != nil {
		return nil, err
	}
	if depth == svn.DepthEmpty {
		return result, nil
	}
	for _, child := range children {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, errctx.Wrap("list child locks", ctxErr)
		}
		if len(child) != md5.Size*2 {
			return nil, fmt.Errorf("%w: invalid lock digest", svn.ErrFSCorrupt)
		}
		if _, err := hex.DecodeString(child); err != nil {
			return nil, fmt.Errorf("%w: invalid lock digest", svn.ErrFSCorrupt)
		}
		if _, err := filesystem.collectLock(child, canonical, depth, result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (filesystem *FS) collectLock(digest, canonical string, depth svn.Depth, result map[string]*svn.Lock) ([]string, error) {
	lock, children, err := readLockFile(filesystem.lockPath(digest))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if lock == nil {
		return children, nil
	}
	if lockDigest(lock.Path) != digest {
		return nil, fmt.Errorf("%w: lock path digest mismatch", svn.ErrFSCorrupt)
	}
	if (lock.ExpirationDate.IsZero() || time.Now().Before(lock.ExpirationDate)) && lockWithinDepth(canonical, lock.Path, depth) {
		result[lock.Path] = lock
	}
	return children, nil
}

func readLockFile(name string) (*svn.Lock, []string, error) {
	data, err := os.ReadFile(name) //nolint:gosec // The lock path uses a computed or hex-validated MD5 digest.
	if err != nil {
		return nil, nil, errctx.Wrap("read lock file", err)
	}
	values, err := hashfile.Read(bytes.NewReader(data))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: parse lock file: %w", svn.ErrFSCorrupt, err)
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
		return nil, fmt.Errorf("%w: invalid is_dav_comment in lock file", svn.ErrFSCorrupt)
	}
	lock := &svn.Lock{
		Path:         string(values["path"]),
		Token:        string(values["token"]),
		Owner:        string(values["owner"]),
		Comment:      string(values["comment"]),
		IsDAVComment: davComment == "1",
	}
	if lock.Token == "" || lock.Owner == "" || len(values["is_dav_comment"]) == 0 || len(values["creation_date"]) == 0 {
		return nil, fmt.Errorf("%w: incomplete lock for %s", svn.ErrFSCorrupt, lock.Path)
	}
	lock.CreationDate, err = svn.ParseDate(string(values["creation_date"]))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid lock creation date", svn.ErrFSCorrupt)
	}
	if len(values["expiration_date"]) != 0 {
		lock.ExpirationDate, err = svn.ParseDate(string(values["expiration_date"]))
		if err != nil {
			return nil, fmt.Errorf("%w: invalid lock expiration date", svn.ErrFSCorrupt)
		}
	}
	return lock, nil
}

func lockWithinDepth(parent, child string, depth svn.Depth) bool {
	if child == parent {
		return true
	}
	relative := strings.TrimPrefix(child, strings.TrimSuffix(parent, "/")+"/")
	if relative == child || relative == "" {
		return false
	}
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
