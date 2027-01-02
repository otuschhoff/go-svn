package repos

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	repoFormatFile         = "format"
	repoReadmeFile         = "README.txt"
	repoConfDir            = "conf"
	repoHooksDir           = "hooks"
	repoLocksDir           = "locks"
	repoDBLockFile         = "locks/db.lock"
	repoDBLogsLockFile     = "locks/db-logs.lock"
	repoMinUnpackedRel     = "db/min-unpacked-rev"
	repoFSTypeRel          = "db/fs-type"
	repoConfigRel          = "db/fsfs.conf"
	repoWrapperDirMode     = 0o755
	repoLockSeedMode       = 0o666
	hotcopyStagingMode     = 0o600
	ownerWritePerm         = 0o200
	defaultRepoFormatNum   = 5
	legacyRepoFormatNum    = 3
	maxRepoFormatNum       = 1000
	minMergeinfoRepoFormat = 5
	minMergeinfoFSFormat   = 3
	hotcopyCopyBufBytes    = 64 << 10
	hotcopyScanBatchSize   = 256
	maxHotcopySubtreeDepth = 32
	maxSmallRepoMetaBytes  = 64
	maxHotcopyTempRetries  = 64
	uuidCanonLen           = 36
)

//nolint:gochecknoglobals // process-wide 64 KiB buffer pool for repository wrapper hotcopy I/O
var hotcopyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, hotcopyCopyBufBytes)
		return &buf
	},
}

//nolint:gochecknoglobals // monotonic counter for collision-free staging filenames in os.Root
var reposTmpSeq atomic.Uint64

// VerifyOptions configures [Repository.Verify] (matching Apache Subversion's
// svn_repos_verify_fs3 and svnadmin verify).
type VerifyOptions struct {
	// MetadataOnly restricts verification to revision trailers/pack manifests
	// (physical addressing) or L2P/P2L indexes (logical addressing), skipping
	// full tree, representation stream, revprop, and rep-cache walks.
	MetadataOnly bool

	// SkipRepCache skips walking and re-hashing db/rep-cache.db entries inside
	// the requested revision range (for example on read-only media when SQLite
	// cannot open rep-cache.db in read-write mode).
	SkipRepCache bool

	// Notify, if non-nil, is invoked after each verified revision. Returning a
	// non-nil error aborts verification.
	Notify func(revision svn.Revnum) error
}

// HotcopyOptions configures [Repository.Hotcopy] and [Hotcopy] (matching
// Apache Subversion's svn_repos_hotcopy3).
type HotcopyOptions struct {
	// Incremental updates an existing hotcopy destination sharing the same
	// format and repository UUID instead of requiring a non-existent target.
	Incremental bool

	// OpenOptions configures source repository opening when calling the
	// package-level [Hotcopy] helper.
	OpenOptions OpenOptions
}

// Info summarizes repository and storage-backend metadata (matching the fields
// reported by Apache Subversion's svnadmin info).
type Info struct {
	Path              string
	UUID              string
	Revisions         svn.Revnum
	RepositoryFormat  int
	CompatibleVersion string
	Capabilities      []string
	FSType            string
	FSFormat          int
	Sharded           bool
	ShardSize         int64
	ShardsPacked      int64
	ShardsTotal       int64
	LogicalAddressing bool
	ConfigFile        string
}

// Pack compacts all completed loose revision and revision-property shards in
// the underlying filesystem (matching svn_repos_fs_pack2 / svnadmin pack).
func (repository *Repository) Pack(ctx context.Context, notify fs.PackNotifyFunc) error {
	if repository == nil || repository.fs == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	packer, ok := repository.fs.(fs.Packer)
	if !ok {
		return svn.NewError(svn.ErrFSUnsupportedFormat, "filesystem does not support packing")
	}
	return packer.Pack(ctx, notify)
}

// Verify checks structural, index, tree, representation, revprop, and optional
// rep-cache integrity across start..end inclusive (matching svn_repos_verify_fs3).
// Passing [svn.InvalidRevnum] (-1) for start defaults to revision 0; passing
// [svn.InvalidRevnum] (-1) for end defaults to HEAD.
func (repository *Repository) Verify(ctx context.Context, start, end svn.Revnum, opts VerifyOptions) error {
	if repository == nil || repository.fs == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if start < svn.InvalidRevnum || end < svn.InvalidRevnum {
		return svn.NewError(svn.ErrReposBadArgs, fmt.Sprintf("invalid verify revision range %d:%d", start, end))
	}
	youngest, err := repository.Youngest(ctx)
	if err != nil {
		return err
	}
	if start == svn.InvalidRevnum {
		start = 0
	}
	if end == svn.InvalidRevnum {
		end = youngest
	}
	if start > youngest {
		return svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("No such revision %d", start))
	}
	if end > youngest {
		return svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("No such revision %d", end))
	}
	if start > end {
		return svn.NewError(svn.ErrReposBadArgs, fmt.Sprintf("Start revision %d is greater than end revision %d", start, end))
	}
	if fv, ok := repository.fs.(fs.FullVerifier); ok {
		return fv.VerifyWithOptions(ctx, start, end, fs.VerifyOptions{
			MetadataOnly: opts.MetadataOnly,
			SkipRepCache: opts.SkipRepCache,
			Notify:       opts.Notify,
		})
	}
	if opts.MetadataOnly {
		if v, ok := repository.fs.(fs.Verifier); ok {
			return verifyMetadataFallback(ctx, v, start, end, opts.Notify)
		}
	}
	return svn.NewError(svn.ErrFSUnsupportedFormat, "filesystem does not support verification")
}

func verifyMetadataFallback(ctx context.Context, v fs.Verifier, start, end svn.Revnum, notify func(svn.Revnum) error) error {
	if notify == nil {
		return v.Verify(ctx, start, end)
	}
	for r := start; r <= end; r++ {
		if err := v.Verify(ctx, r, r); err != nil {
			return err
		}
		if err := notify(r); err != nil {
			return err
		}
	}
	return nil
}

// ListTransactions returns the sorted names of all uncommitted transactions in
// the repository (matching svn_fs_list_transactions / svnadmin lstxns).
func (repository *Repository) ListTransactions(ctx context.Context) ([]string, error) {
	if repository == nil || repository.fs == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	admin, ok := repository.fs.(fs.TxnAdmin)
	if !ok {
		return nil, svn.NewError(svn.ErrFSUnsupportedFormat, "filesystem does not support transaction administration")
	}
	return admin.ListTransactions(ctx)
}

// PurgeTransactions removes the named uncommitted transactions, including
// crashed or incomplete transaction directories (matching svnadmin rmtxns).
func (repository *Repository) PurgeTransactions(ctx context.Context, names []string) error {
	if repository == nil || repository.fs == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	admin, ok := repository.fs.(fs.TxnAdmin)
	if !ok {
		return svn.NewError(svn.ErrFSUnsupportedFormat, "filesystem does not support transaction administration")
	}
	return admin.PurgeTransactions(ctx, names)
}

// ChangeTxnProp sets or deletes (when value is nil) an unversioned property on
// uncommitted transaction txnName after validating Subversion property syntax
// (matching svn_repos_fs_change_txn_prop / svnadmin setrevprop -t and delrevprop -t).
func (repository *Repository) ChangeTxnProp(ctx context.Context, txnName, propName string, value []byte) error {
	if repository == nil || repository.fs == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateWriteProp(propName, value); err != nil {
		return err
	}
	txn, err := repository.OpenTxn(ctx, txnName)
	if err != nil {
		return err
	}
	return txn.ChangeProperty(ctx, propName, value)
}

// RemoveLocks unconditionally breaks locks on each repository path without
// running pre-unlock/post-unlock hooks or checking lock ownership (matching
// svnadmin rmlocks). Each boolean reports whether a lock was present and
// removed at the corresponding index in paths.
func (repository *Repository) RemoveLocks(ctx context.Context, paths []string) ([]bool, error) {
	if repository == nil || repository.fs == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, nil
	}
	targets := make([]fs.BatchUnlockTarget, len(paths))
	for i, raw := range paths {
		if invalidEditPath(raw) {
			return nil, svn.ErrFSPathSyntax
		}
		cleaned := cleanCommitPath(raw)
		if cleaned == "/" {
			return nil, svn.NewError(svn.ErrIncorrectParams, "cannot unlock repository root '/'")
		}
		targets[i] = fs.BatchUnlockTarget{Path: cleaned}
	}
	if bl, ok := repository.fs.(fs.BatchLocker); ok && len(targets) > 1 {
		return removeLocksBatch(ctx, bl, targets)
	}
	removed := make([]bool, len(targets))
	for i, t := range targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		okRemoved, normErr := classifyAdminUnlockErr(repository.fs.Unlock(ctx, t.Path, "", true))
		if normErr != nil {
			return nil, normErr
		}
		removed[i] = okRemoved
	}
	return removed, nil
}

func removeLocksBatch(ctx context.Context, bl fs.BatchLocker, targets []fs.BatchUnlockTarget) ([]bool, error) {
	errs, fatalErr := bl.UnlockBatch(ctx, targets, true)
	if fatalErr != nil {
		return nil, fatalErr
	}
	removed := make([]bool, len(targets))
	for i, stepErr := range errs {
		okRemoved, normErr := classifyAdminUnlockErr(stepErr)
		if normErr != nil {
			return nil, normErr
		}
		removed[i] = okRemoved
	}
	return removed, nil
}

func classifyAdminUnlockErr(err error) (bool, error) {
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, svn.ErrFSNoSuchLock), errors.Is(err, svn.ErrFSPathNotLocked):
		return false, nil
	default:
		return false, err
	}
}

// SetUUID replaces the repository UUID (without altering any format >= 7
// instance identifier), matching svn_repos_fs_set_uuid / svnadmin setuuid.
// When uuid is empty, a fresh random RFC 4122 v4 UUID is generated. Non-empty
// values must match canonical 36-character hex UUID syntax (8-4-4-4-12) or
// [svn.ErrBadUUID] is returned.
func (repository *Repository) SetUUID(ctx context.Context, uuid string) error {
	if repository == nil || repository.fs == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	setter, ok := repository.fs.(fs.UUIDSetter)
	if !ok {
		return svn.NewError(svn.ErrFSUnsupportedFormat, "filesystem does not support changing UUID")
	}
	if uuid == "" {
		generated, err := generateRandomUUIDv4()
		if err != nil {
			return err
		}
		uuid = generated
	} else if !isValidCanonicalUUID(uuid) {
		return svn.NewError(svn.ErrBadUUID, fmt.Sprintf("Malformed UUID '%s'", uuid))
	}
	return setter.SetUUID(ctx, uuid)
}

func isValidCanonicalUUID(s string) bool {
	if len(s) != uuidCanonLen {
		return false
	}
	for i := range uuidCanonLen {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

func generateRandomUUIDv4() (string, error) {
	var raw [16]byte
	if _, err := io.ReadFull(rand.Reader, raw[:]); err != nil {
		return "", fmt.Errorf("read random UUID entropy: %w", err)
	}
	raw[6] = raw[6]&0x0f | 0x40
	raw[8] = raw[8]&0x3f | 0x80
	var out [uuidCanonLen]byte
	hex.Encode(out[0:8], raw[0:4])
	out[8] = '-'
	hex.Encode(out[9:13], raw[4:6])
	out[13] = '-'
	hex.Encode(out[14:18], raw[6:8])
	out[18] = '-'
	hex.Encode(out[19:23], raw[8:10])
	out[23] = '-'
	hex.Encode(out[24:36], raw[10:16])
	return string(out[:]), nil
}

// Info inspects the repository and its underlying storage metadata (matching
// Apache Subversion's svnadmin info).
func (repository *Repository) Info(ctx context.Context) (Info, error) {
	if repository == nil || repository.fs == nil {
		return Info{}, svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	uuid, err := repository.UUID(ctx)
	if err != nil {
		return Info{}, err
	}
	youngest, err := repository.Youngest(ctx)
	if err != nil {
		return Info{}, err
	}
	repoRoot, repoFormat, err := openOptionalInfoRoot(repository.path)
	if err != nil {
		return Info{}, err
	}
	if repoRoot != nil {
		defer func() { _ = repoRoot.Close() }()
	}
	info := Info{
		Path:             repository.path,
		UUID:             uuid,
		Revisions:        youngest,
		RepositoryFormat: repoFormat,
	}
	if fsfsFS, ok := repository.fs.(*fsfs.FS); ok {
		populateFSFSInfo(&info, repoRoot, fsfsFS, youngest)
		return info, nil
	}
	if repoRoot != nil {
		if rawType, readErr := readSmallRegularInRoot(repoRoot, repoFSTypeRel); readErr == nil {
			info.FSType = strings.TrimSpace(string(rawType))
		}
	}
	info.CompatibleVersion = compatibleVersionForFormat(info.RepositoryFormat, info.FSFormat)
	return info, nil
}

func openOptionalInfoRoot(repoPath string) (*os.Root, int, error) {
	if repoPath == "" {
		return nil, defaultRepoFormatNum, nil
	}
	repoRoot, err := os.OpenRoot(repoPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, defaultRepoFormatNum, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("open repository root: %w", err)
	}
	if parsedFmt, ok := readOptionalSmallIntInRoot(repoRoot, repoFormatFile); ok && parsedFmt <= maxRepoFormatNum {
		return repoRoot, int(parsedFmt), nil
	}
	return repoRoot, defaultRepoFormatNum, nil
}

func populateFSFSInfo(info *Info, repoRoot *os.Root, fsfsFS *fsfs.FS, youngest svn.Revnum) {
	f := fsfsFS.Format()
	if info.RepositoryFormat == defaultRepoFormatNum && f.Number == 1 {
		// When <repo>/format was absent on an in-memory/synthetic handle, reflect format 1 -> repo format 3.
		if repoRoot == nil {
			info.RepositoryFormat = legacyRepoFormatNum
		}
	}
	info.FSType = "fsfs"
	info.FSFormat = f.Number
	info.CompatibleVersion = compatibleVersionForFormat(info.RepositoryFormat, f.Number)
	if info.RepositoryFormat >= minMergeinfoRepoFormat && f.Number >= minMergeinfoFSFormat {
		info.Capabilities = []string{"mergeinfo"}
	}
	info.Sharded = f.Layout == fsfs.LayoutSharded
	info.LogicalAddressing = f.Addressing == fsfs.AddressingLogical
	if info.Path != "" {
		info.ConfigFile = filepath.Join(info.Path, filepath.FromSlash(repoConfigRel))
	}
	if info.Sharded && f.ShardSize > 0 {
		info.ShardSize = f.ShardSize
		minUnpacked := int64(max(fsfsFS.MinUnpackedRevision(), 0))
		if repoRoot != nil {
			if onDiskMin, ok := readOptionalSmallIntInRoot(repoRoot, repoMinUnpackedRel); ok && onDiskMin >= 0 {
				minUnpacked = onDiskMin
			}
		}
		info.ShardsPacked = minUnpacked / f.ShardSize
		info.ShardsTotal = (int64(youngest) + 1) / f.ShardSize
	}
}

func compatibleVersionForFormat(repoFormat, fsFormat int) string {
	if repoFormat <= legacyRepoFormatNum || fsFormat <= 1 {
		return "1.0.0"
	}
	switch fsFormat {
	case 2:
		return "1.4.0"
	case 3:
		return "1.5.0"
	case 4, 5:
		return "1.6.0"
	case 6:
		return "1.8.0"
	case 7:
		return "1.9.0"
	default:
		return "1.10.0"
	}
}

func readSmallRegularInRoot(root *os.Root, rel string) ([]byte, error) {
	st, err := root.Lstat(filepath.FromSlash(rel))
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", rel, err)
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() || st.Size() > maxSmallRepoMetaBytes {
		return nil, svn.ErrFSCorrupt
	}
	f, err := root.Open(filepath.FromSlash(rel))
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", rel, err)
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxSmallRepoMetaBytes))
}

func readOptionalSmallIntInRoot(root *os.Root, rel string) (int64, bool) {
	raw, err := readSmallRegularInRoot(root, rel)
	if err != nil || len(raw) == 0 {
		return 0, false
	}
	line := raw
	if idx := bytes.IndexAny(raw, "\r\n"); idx >= 0 {
		line = raw[:idx]
	}
	n, pErr := strconv.ParseInt(string(line), 10, 64)
	if pErr != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// Hotcopy opens the repository at srcPath and copies a consistent live snapshot
// of both its filesystem layer (db/ and format) and its repository wrapper
// directories (conf/, hooks/, locks/, and README.txt) to dstPath (matching
// Apache Subversion 1.15.0 libsvn_repos/repos.c:svn_repos_hotcopy3).
func Hotcopy(ctx context.Context, srcPath, dstPath string, opts HotcopyOptions) error {
	ctx = nonNilCoreCtx(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	repo, err := OpenWithOptions(ctx, srcPath, opts.OpenOptions)
	if err != nil {
		return err
	}
	defer func() { _ = repo.Close() }()
	return repo.Hotcopy(ctx, dstPath, opts)
}

// Hotcopy copies a live snapshot of repository (including db/, format, conf/,
// hooks/, locks/, and optional README.txt) to dstPath.
//
// Security boundary: both the source and destination wrapper trees are accessed
// exclusively under [os.OpenRoot] confinement. Symbolic links or non-regular
// entries inside conf/, hooks/, locks/, or README.txt are rejected with
// [svn.ErrFSCorrupt] rather than followed or materialized into the destination,
// preventing arbitrary host file exfiltration through tampered hook/config
// trees. Destination locks/db.lock and locks/db-logs.lock are recreated cleanly
// without copying held source lock descriptors. Administrator-managed wrapper
// files outside db/ (conf/, hooks/, README.txt, format) are assumed not to be
// hard-linked onto db/write-lock or db/pack-lock (accepted POSIX F_SETLK
// boundary; see DESIGN.md §6.3).
func (repository *Repository) Hotcopy(ctx context.Context, dstPath string, opts HotcopyOptions) error {
	if repository == nil || repository.fs == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if dstPath == "" || strings.IndexByte(dstPath, 0) >= 0 {
		return svn.NewError(svn.ErrFSPathSyntax, "invalid hotcopy destination path")
	}
	hc, ok := repository.fs.(fs.Hotcopier)
	if !ok {
		return svn.NewError(svn.ErrFSUnsupportedFormat, "filesystem does not support hotcopy")
	}
	dstAbs, err := filepath.Abs(dstPath)
	if err != nil {
		return fmt.Errorf("resolve hotcopy destination %q: %w", dstPath, err)
	}
	if repository.path != "" && isDestinationInsideSource(repository.path, dstAbs) {
		return svn.NewError(svn.ErrIncorrectParams, "hotcopy destination cannot be the same as or inside source repository")
	}

	if err = hc.Hotcopy(ctx, dstAbs, fs.HotcopyOptions{Incremental: opts.Incremental}); err != nil {
		return err
	}
	if repository.path == "" {
		return nil
	}
	if err = syncReposWrapperInRoot(ctx, repository.path, dstAbs); err != nil {
		// Only remove dstAbs when !opts.Incremental: in non-incremental mode
		// hc.Hotcopy atomically created dstAbs via os.Mkdir, whereas in
		// incremental mode dstAbs may be a pre-existing or concurrently created
		// backup whose committed db/ state must never be deleted on wrapper error.
		if !opts.Incremental {
			return errors.Join(err, removeOwnedHotcopyDir(dstAbs))
		}
		return err
	}
	return nil
}

func isDestinationInsideSource(srcPath, dstAbs string) bool {
	srcAbs, err := filepath.Abs(srcPath)
	if err != nil {
		srcAbs = filepath.Clean(srcPath)
	}
	if isSameOrSubpath(srcAbs, dstAbs) {
		return true
	}
	resolvedSrc, okSrc := resolveExistingPathPrefix(srcAbs)
	resolvedDst, okDst := resolveExistingPathPrefix(dstAbs)
	return okSrc && okDst && isSameOrSubpath(resolvedSrc, resolvedDst)
}

func isSameOrSubpath(parent, candidate string) bool {
	rel, err := filepath.Rel(filepath.Clean(parent), filepath.Clean(candidate))
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func resolveExistingPathPrefix(target string) (string, bool) {
	cur := filepath.Clean(target)
	var suffix []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for _, part := range slices.Backward(suffix) {
				resolved = filepath.Join(resolved, part)
			}
			return filepath.Clean(resolved), true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
	}
}

func removeOwnedHotcopyDir(dstAbs string) error {
	root, err := os.OpenRoot(dstAbs)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open failed hotcopy destination for cleanup: %w", err)
	}
	makeErr := makeOwnedSubtreeRemovableInRoot(root, 0)
	_ = root.Close()
	if rmErr := os.RemoveAll(dstAbs); rmErr != nil {
		return errors.Join(makeErr, fmt.Errorf("remove failed hotcopy destination: %w", rmErr))
	}
	return makeErr
}

func makeOwnedSubtreeRemovableInRoot(root *os.Root, depth int) error {
	if depth > maxHotcopySubtreeDepth+4 {
		return nil
	}
	dirF, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("read failed hotcopy directory: %w", err)
	}
	names, rErr := dirF.Readdirnames(-1)
	_ = dirF.Close()
	if rErr != nil {
		return fmt.Errorf("scan failed hotcopy directory: %w", rErr)
	}
	for _, name := range names {
		makeOwnedChildRemovableInRoot(root, name, depth)
	}
	return nil
}

func makeOwnedChildRemovableInRoot(root *os.Root, name string, depth int) {
	info, err := root.Lstat(name)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return
	}
	if info.IsDir() {
		_ = root.Chmod(name, info.Mode().Perm()|0o700)
		child, oErr := root.OpenRoot(name)
		if oErr != nil {
			return
		}
		_ = makeOwnedSubtreeRemovableInRoot(child, depth+1)
		_ = child.Close()
		return
	}
	if info.Mode().Perm()&ownerWritePerm == 0 {
		_ = root.Chmod(name, info.Mode().Perm()|ownerWritePerm)
	}
}

func syncReposWrapperInRoot(ctx context.Context, srcPath, dstAbs string) error {
	srcRoot, err := os.OpenRoot(srcPath)
	if err != nil {
		return fmt.Errorf("open hotcopy source root: %w", err)
	}
	defer func() { _ = srcRoot.Close() }()

	dstRoot, err := os.OpenRoot(dstAbs)
	if err != nil {
		return fmt.Errorf("open hotcopy destination root: %w", err)
	}
	defer func() { _ = dstRoot.Close() }()

	// Match Apache Subversion svn_io_dir_make (0755 under process umask) for
	// absent skeleton dirs while enforcing exact source dir permissions (including
	// 0700 or 0000) on conf/ and hooks/ before populating their contents.
	for _, dir := range [...]string{repoConfDir, repoHooksDir, repoLocksDir} {
		if err = ctx.Err(); err != nil {
			return err
		}
		perm, enforce := wrapperDirPermFromSource(srcRoot, dir)
		if err = ensureRegularDirInRoot(dstRoot, dir, dir, perm, enforce); err != nil {
			return err
		}
	}
	for _, lockRel := range [...]string{repoDBLockFile, repoDBLogsLockFile} {
		if err = ensureHotcopyLockSeedInRoot(dstRoot, filepath.FromSlash(lockRel)); err != nil {
			return err
		}
	}
	if err = copyOptionalRegularInRoot(ctx, srcRoot, dstRoot, repoReadmeFile); err != nil {
		return err
	}
	if err = copyOptionalSubtreeInRoot(ctx, srcRoot, dstRoot, repoConfDir); err != nil {
		return err
	}
	return copyOptionalSubtreeInRoot(ctx, srcRoot, dstRoot, repoHooksDir)
}

func wrapperDirPermFromSource(srcRoot *os.Root, dir string) (os.FileMode, bool) {
	if dir == repoLocksDir {
		return repoWrapperDirMode, false
	}
	srcInfo, err := srcRoot.Lstat(dir)
	if err == nil && srcInfo.IsDir() && srcInfo.Mode()&os.ModeSymlink == 0 {
		return srcInfo.Mode().Perm(), true
	}
	return repoWrapperDirMode, false
}

func ensureRegularDirInRoot(root *os.Root, name, label string, perm os.FileMode, enforcePerm bool) error {
	writablePerm := os.FileMode(repoWrapperDirMode)
	if enforcePerm {
		writablePerm = perm | 0o700
	}
	info, err := root.Lstat(name)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return svn.NewError(svn.ErrFSCorrupt, "destination "+label+" is not a regular directory")
		}
	case errors.Is(err, os.ErrNotExist):
		if mkErr := root.Mkdir(name, writablePerm); mkErr != nil {
			return fmt.Errorf("create destination %s: %w", label, mkErr)
		}
	default:
		return fmt.Errorf("stat destination %s: %w", label, err)
	}
	if enforcePerm && runtime.GOOS != "windows" {
		if cErr := root.Chmod(name, writablePerm); cErr != nil {
			return fmt.Errorf("chmod destination %s: %w", label, cErr)
		}
	}
	return nil
}

func ensureHotcopyLockSeedInRoot(dstRoot *os.Root, rel string) error {
	info, err := dstRoot.Lstat(rel)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return svn.NewError(svn.ErrFSCorrupt, rel+" is not a regular file")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat destination %s: %w", rel, err)
	}
	f, err := dstRoot.OpenFile(rel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, repoLockSeedMode)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil
		}
		return fmt.Errorf("create destination %s: %w", rel, err)
	}
	if closeErr := f.Close(); closeErr != nil {
		return fmt.Errorf("close destination %s: %w", rel, closeErr)
	}
	return nil
}

func copyOptionalRegularInRoot(ctx context.Context, srcRoot, dstRoot *os.Root, name string) error {
	info, err := srcRoot.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat source %s: %w", name, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return svn.NewError(svn.ErrFSCorrupt, "source "+name+" is not a regular file")
	}
	return copyRegularAtomicInSubRoot(ctx, srcRoot, dstRoot, name, info)
}

func copyOptionalSubtreeInRoot(ctx context.Context, srcRoot, dstRoot *os.Root, dirName string) error {
	info, err := srcRoot.Lstat(dirName)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat source %s: %w", dirName, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return svn.NewError(svn.ErrFSCorrupt, "source "+dirName+" is not a regular directory")
	}
	srcSub, err := srcRoot.OpenRoot(dirName)
	if err != nil {
		return fmt.Errorf("open source %s: %w", dirName, err)
	}
	defer func() { _ = srcSub.Close() }()

	dstSub, err := dstRoot.OpenRoot(dirName)
	if err != nil {
		return fmt.Errorf("open destination %s: %w", dirName, err)
	}
	defer func() { _ = dstSub.Close() }()

	if err := copyDirEntriesInSubRoot(ctx, srcSub, dstSub, dirName, 0); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		if cErr := dstRoot.Chmod(dirName, info.Mode().Perm()); cErr != nil {
			return fmt.Errorf("chmod destination %s: %w", dirName, cErr)
		}
	}
	return nil
}

func copyDirEntriesInSubRoot(ctx context.Context, srcSub, dstSub *os.Root, label string, depth int) error {
	if depth > maxHotcopySubtreeDepth {
		return svn.NewError(svn.ErrFSCorrupt, "hotcopy directory nesting exceeds limit in "+label)
	}
	dirF, err := srcSub.Open(".")
	if err != nil {
		return fmt.Errorf("read %s: %w", label, err)
	}
	defer func() { _ = dirF.Close() }()

	for {
		if err = ctx.Err(); err != nil {
			return err
		}
		names, rErr := dirF.Readdirnames(hotcopyScanBatchSize)
		for _, name := range names {
			if err = copyOneSubtreeEntry(ctx, srcSub, dstSub, label, name, depth); err != nil {
				return err
			}
		}
		if errors.Is(rErr, io.EOF) {
			return nil
		}
		if rErr != nil {
			return fmt.Errorf("scan %s: %w", label, rErr)
		}
	}
}

func copyOneSubtreeEntry(ctx context.Context, srcSub, dstSub *os.Root, parentLabel, name string, depth int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entryLabel := parentLabel + "/" + name
	info, err := srcSub.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat source %s: %w", entryLabel, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return svn.NewError(svn.ErrFSCorrupt, "source "+entryLabel+" is a symbolic link")
	}
	if info.IsDir() {
		return copyChildSubtreeInSubRoot(ctx, srcSub, dstSub, entryLabel, name, info.Mode().Perm(), depth)
	}
	if !info.Mode().IsRegular() {
		return svn.NewError(svn.ErrFSCorrupt, "source "+entryLabel+" is not a regular file")
	}
	return copyRegularAtomicInSubRoot(ctx, srcSub, dstSub, name, info)
}

func copyChildSubtreeInSubRoot(
	ctx context.Context,
	srcSub, dstSub *os.Root,
	entryLabel, name string,
	subPerm os.FileMode,
	depth int,
) error {
	if err := ensureRegularDirInRoot(dstSub, name, entryLabel, subPerm, true); err != nil {
		return err
	}
	childSrc, err := srcSub.OpenRoot(name)
	if err != nil {
		return fmt.Errorf("open source %s: %w", entryLabel, err)
	}
	defer func() { _ = childSrc.Close() }()
	childDst, err := dstSub.OpenRoot(name)
	if err != nil {
		return fmt.Errorf("open destination %s: %w", entryLabel, err)
	}
	defer func() { _ = childDst.Close() }()
	if err = copyDirEntriesInSubRoot(ctx, childSrc, childDst, entryLabel, depth+1); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		if cErr := dstSub.Chmod(name, subPerm); cErr != nil {
			return fmt.Errorf("chmod destination %s: %w", entryLabel, cErr)
		}
	}
	return nil
}

func copyRegularAtomicInSubRoot(ctx context.Context, srcSub, dstSub *os.Root, name string, lstatInfo os.FileInfo) error {
	if dstInfo, dstErr := dstSub.Lstat(name); dstErr == nil {
		if dstInfo.Mode()&os.ModeSymlink != 0 || !dstInfo.Mode().IsRegular() {
			return svn.NewError(svn.ErrFSCorrupt, "destination "+name+" is not a regular file")
		}
	} else if !errors.Is(dstErr, os.ErrNotExist) {
		return fmt.Errorf("stat destination %s: %w", name, dstErr)
	}
	inF, err := srcSub.Open(name)
	if err != nil {
		return fmt.Errorf("open source %s: %w", name, err)
	}
	defer func() { _ = inF.Close() }()

	openInfo, err := inF.Stat()
	if err != nil {
		return fmt.Errorf("stat opened source %s: %w", name, err)
	}
	if !openInfo.Mode().IsRegular() || !os.SameFile(lstatInfo, openInfo) {
		return svn.NewError(svn.ErrFSCorrupt, "source "+name+" changed or resolved through symlink during hotcopy")
	}
	perm := openInfo.Mode().Perm()

	outF, tmpName, err := createHotcopyTempInRoot(dstSub)
	if err != nil {
		return err
	}
	stagedOK := false
	defer func() {
		if !stagedOK {
			_ = outF.Close()
			_ = dstSub.Remove(tmpName)
		}
	}()

	if err = streamWithContext(ctx, outF, inF); err != nil {
		return err
	}
	if runtime.GOOS != "windows" || perm != 0 {
		if err = outF.Chmod(perm); err != nil {
			return fmt.Errorf("chmod staged %s: %w", name, err)
		}
	}
	if err = outF.Sync(); err != nil {
		return fmt.Errorf("sync staged %s: %w", name, err)
	}
	if err = outF.Close(); err != nil {
		return fmt.Errorf("close staged %s: %w", name, err)
	}
	clearWindowsReadOnlyBeforeReplaceInRoot(dstSub, name)
	if err = dstSub.Rename(tmpName, name); err != nil {
		return fmt.Errorf("publish %s: %w", name, err)
	}
	stagedOK = true
	return nil
}

func clearWindowsReadOnlyBeforeReplaceInRoot(dstSub *os.Root, name string) {
	if runtime.GOOS != "windows" {
		return
	}
	info, err := dstSub.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&ownerWritePerm != 0 {
		return
	}
	_ = dstSub.Chmod(name, info.Mode().Perm()|ownerWritePerm)
}

func createHotcopyTempInRoot(dstSub *os.Root) (*os.File, string, error) {
	var numBuf [20]byte
	for range maxHotcopyTempRetries {
		seq := strconv.AppendUint(numBuf[:0], reposTmpSeq.Add(1), 36)
		tmpName := ".gosvn-hc-tmp-" + string(seq)
		// Stage with owner-only 0600 permissions so restricted config files such
		// as conf/passwd are never world-readable while copying before Chmod.
		f, err := dstSub.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, hotcopyStagingMode)
		if err == nil {
			return f, tmpName, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, "", fmt.Errorf("create hotcopy staging file: %w", err)
		}
	}
	return nil, "", svn.NewError(svn.ErrFSGeneral, "exhausted hotcopy staging file retries")
}

func streamWithContext(ctx context.Context, dst io.Writer, src io.Reader) error {
	bufPtr, _ := hotcopyBufPool.Get().(*[]byte)
	var buf []byte
	if bufPtr != nil {
		buf = *bufPtr
		defer hotcopyBufPool.Put(bufPtr)
	} else {
		buf = make([]byte, hotcopyCopyBufBytes)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rErr := src.Read(buf)
		if n > 0 {
			if _, wErr := dst.Write(buf[:n]); wErr != nil {
				return fmt.Errorf("write hotcopy stream: %w", wErr)
			}
		}
		if errors.Is(rErr, io.EOF) {
			return nil
		}
		if rErr != nil {
			return fmt.Errorf("read hotcopy stream: %w", rErr)
		}
	}
}
