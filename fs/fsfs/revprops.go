package fsfs

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

const (
	maxPackedRevpropBytes                       = 64 << 20
	maxLooseRevpropBytes            int64       = 64 << 20
	maxPackedRevpropFileBytes       int64       = maxPackedRevpropBytes + 16
	maxPackedRevpropExpansionFactor             = 1024
	looseRevpropReadRetries                     = 1
	packedRevpropReadRetries                    = 9
	revpropFileMode                 os.FileMode = 0o444
	revpropPackBaseCost                         = 256
	revpropSliceHeaderCost                      = 24
	packedUintMaxBytes                          = 10
	packedUintBits                              = 7
	packedUintMask                              = 0x7f
	packedUintContBit                           = 0x80
	minCompressedRevpropBytes                   = 32 // MIN_COMPRESS_SIZE in libsvn_subr/compress_zlib.c
	maxRevpropPackInitialCap                    = 4096
)

// emptyZlibStream is a valid 8-byte zlib stream (empty deflate block + Adler-32)
// used to detach pooled zlib readers from large packed-revprop byte slices.
//
//nolint:gochecknoglobals // immutable zero-payload zlib header+trailer for sync.Pool reset
var emptyZlibStream = []byte{0x78, 0x9c, 0x03, 0x00, 0x00, 0x00, 0x00, 0x01}

//nolint:gochecknoglobals // process-wide sync.Pool reusing zlib readers for packed revprops
var revpropZlibReaderPool = sync.Pool{}

//nolint:gochecknoglobals // process-wide sync.Pool reusing default-level zlib writers for packed revprops
var revpropZlibWriterPool = sync.Pool{}

type revpropEditState struct {
	relPath    string
	shardStr   string
	manifest   []string
	start      int64
	values     [][]byte
	index      int
	properties svn.Props
}

var errInRootSymlinkMetadata = errors.New("in-root symlink metadata file")

func classifyNoFollowRevpropErr(dbRoot *os.Root, relPath string) error {
	lstat, lErr := dbRoot.Lstat(relPath)
	if lErr != nil {
		if errors.Is(lErr, os.ErrPermission) {
			return fmt.Errorf("open %q in repository db: %w", relPath, lErr)
		}
		return errNotRegularMetadataFile
	}
	if lstat.Mode()&os.ModeSymlink == 0 {
		return errNotRegularMetadataFile
	}
	_, stErr := dbRoot.Stat(relPath)
	if stErr == nil {
		return errors.Join(errNotRegularMetadataFile, errInRootSymlinkMetadata)
	}
	if errors.Is(stErr, os.ErrPermission) {
		return fmt.Errorf("open %q in repository db: %w", relPath, stErr)
	}
	return errNotRegularMetadataFile
}

func openDBRevpropOnce(dbDir, relPath string, retries int) (*os.File, bool, error) {
	dbRoot, err := os.OpenRoot(dbDir)
	if err != nil {
		return nil, false, fmt.Errorf("open repository db root: %w", err)
	}
	f, openErr := openNoFollowInRoot(dbRoot, relPath, os.O_RDONLY)
	if openErr == nil {
		_ = dbRoot.Close()
		return f, false, nil
	}
	if errors.Is(openErr, svn.ErrFSCorrupt) {
		classified := classifyNoFollowRevpropErr(dbRoot, relPath)
		_ = dbRoot.Close()
		return nil, false, classified
	}
	if !errors.Is(openErr, os.ErrNotExist) && !errors.Is(openErr, os.ErrPermission) {
		if st, stErr := dbRoot.Lstat(relPath); stErr == nil && !st.Mode().IsRegular() {
			_ = dbRoot.Close()
			return nil, false, errNotRegularMetadataFile
		}
	}
	_ = dbRoot.Close()
	if shouldRetryConfinedOpen(openErr, retries) {
		return nil, true, nil
	}
	return nil, false, fmt.Errorf("open %q in repository db: %w", relPath, openErr)
}

func readBoundedRegularHandle(f *os.File, info os.FileInfo, limit int64) ([]byte, os.FileInfo, error) {
	if limit > 0 && info.Size() > limit {
		_ = f.Close()
		return nil, nil, svnio.ErrFileTooLarge
	}
	var reader io.Reader = f
	if limit > 0 && limit < math.MaxInt64 {
		reader = io.LimitReader(f, limit+1)
	}
	data, readErr := io.ReadAll(reader)
	closeErr := f.Close()
	if readErr != nil {
		return nil, nil, fmt.Errorf("read revprop handle: %w", readErr)
	}
	if closeErr != nil {
		return nil, nil, fmt.Errorf("close revprop handle: %w", closeErr)
	}
	if limit > 0 && int64(len(data)) > limit {
		return nil, nil, svnio.ErrFileTooLarge
	}
	return data, info, nil
}

func (filesystem *FS) openDBRevpropWithRetry(done <-chan struct{}, ctxErr func() error, relPath string) (*os.File, error) {
	dbDir := filepath.Join(filesystem.path, "db")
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
		f, retry, err := openDBRevpropOnce(dbDir, relPath, retries)
		if !retry {
			return f, err
		}
		if sleepErr := sleepMetadataRetry(done, ctxErr, &timer, &delay); sleepErr != nil {
			return nil, sleepErr
		}
	}
}

func (filesystem *FS) readDBRevpropBoundedWithInfo(done <-chan struct{}, ctxErr func() error, relPath string, limit int64) ([]byte, os.FileInfo, error) {
	f, err := filesystem.openDBRevpropWithRetry(done, ctxErr, relPath)
	if err != nil {
		return nil, nil, err
	}
	info, statErr := statRegularMetadataHandle(f)
	if statErr != nil {
		return nil, nil, statErr
	}
	return readBoundedRegularHandle(f, info, limit)
}

func (filesystem *FS) statDBRevpropFile(relPath string) (os.FileInfo, error) {
	dbRoot, err := os.OpenRoot(filepath.Join(filesystem.path, "db"))
	if err != nil {
		return nil, fmt.Errorf("open repository db root: %w", err)
	}
	info, statErr := dbRoot.Stat(relPath)
	if statErr != nil {
		if !errors.Is(statErr, os.ErrNotExist) && !errors.Is(statErr, os.ErrPermission) {
			if lstat, lErr := dbRoot.Lstat(relPath); lErr == nil && !lstat.Mode().IsRegular() {
				_ = dbRoot.Close()
				return nil, errNotRegularMetadataFile
			}
		}
		_ = dbRoot.Close()
		return nil, fmt.Errorf("stat %q in repository db: %w", relPath, statErr)
	}
	_ = dbRoot.Close()
	if !info.Mode().IsRegular() {
		return nil, errNotRegularMetadataFile
	}
	return info, nil
}

func classifyLooseRevpropError(revision svn.Revnum, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, os.ErrNotExist) {
		return svn.Wrap(svn.ErrFSNoSuchRevision, fmt.Sprintf("%s: %s", svn.ErrFSNoSuchRevision, err), err)
	}
	if errors.Is(err, svnio.ErrFileTooLarge) {
		return svn.Wrap(svn.ErrFSCorrupt, fmt.Sprintf("%s: %s", svn.ErrFSCorrupt, err), err)
	}
	if errors.Is(err, errNotRegularMetadataFile) {
		return svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("%s: revision %d properties is not a regular file", svn.ErrFSCorrupt, revision))
	}
	return fmt.Errorf("read revision %d properties: %w", revision, err)
}

func classifyPackedRevpropError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, svnio.ErrFileTooLarge) {
		return packedRevpropError("packed revprop file exceeds size limit")
	}
	if errors.Is(err, errNotRegularMetadataFile) {
		return svn.Wrap(svn.ErrFSPackedRevpropReadFailure, svn.ErrFSPackedRevpropReadFailure.Error()+": packed revprop file is not a regular file", err)
	}
	return svn.Wrap(svn.ErrFSPackedRevpropReadFailure, fmt.Sprintf("%s: %s", svn.ErrFSPackedRevpropReadFailure, err), err)
}

func (filesystem *FS) readLooseRevpropBytes(ctx context.Context, relPath string, revision svn.Revnum) ([]byte, error) {
	raw, _, err := filesystem.readDBRevpropBoundedWithInfo(ctx.Done(), ctx.Err, relPath, maxLooseRevpropBytes)
	if err == nil {
		return raw, nil
	}
	return nil, classifyLooseRevpropError(revision, err)
}

func (filesystem *FS) readPackedRevpropSlice(ctx context.Context, relPath string, revision svn.Revnum) (int64, [][]byte, int, error) {
	packed, _, err := filesystem.readDBRevpropBoundedWithInfo(ctx.Done(), ctx.Err, relPath, maxPackedRevpropFileBytes)
	if err != nil {
		return 0, nil, 0, classifyPackedRevpropError(err)
	}
	start, values, err := filesystem.decodeRevpropPack(packed, revision)
	if err != nil {
		return 0, nil, 0, err
	}
	delta := int64(revision) - start
	if delta < 0 || delta >= int64(len(values)) {
		return 0, nil, 0, svn.ErrFSCorruptRevpropManifest
	}
	return start, values, int(delta), nil
}

func (filesystem *FS) loadRevpropStateUnderLock(ctx context.Context, revision svn.Revnum) (revpropEditState, error) {
	youngest, err := filesystem.YoungestRevision(ctx)
	if err != nil {
		return revpropEditState{}, err
	}
	if revision > youngest {
		return revpropEditState{}, svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("%s: revision %d", svn.ErrFSNoSuchRevision, revision))
	}
	relPath, manifest, err := filesystem.revpropRelPathResolved(ctx, revision, true)
	if err != nil {
		return revpropEditState{}, err
	}
	var shardStr string
	if filesystem.format.Layout == LayoutSharded && filesystem.format.ShardSize > 0 {
		shardStr = strconv.FormatInt(int64(revision)/filesystem.format.ShardSize, 10)
	}
	state := revpropEditState{
		relPath:  relPath,
		shardStr: shardStr,
		manifest: manifest,
	}
	var rawProp []byte
	if manifest == nil {
		rawProp, err = filesystem.readLooseRevpropBytes(ctx, relPath, revision)
	} else {
		state.start, state.values, state.index, err = filesystem.readPackedRevpropSlice(ctx, relPath, revision)
		if errors.Is(err, errInRootSymlinkMetadata) {
			err = svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("%s: packed revprop %q is not a regular file", svn.ErrFSCorrupt, relPath))
		}
		if err == nil {
			rawProp = state.values[state.index]
		}
	}
	if err != nil {
		return revpropEditState{}, err
	}
	var src bytes.Reader
	src.Reset(rawProp)
	state.properties, err = hashfile.Read(&src)
	if err != nil {
		return revpropEditState{}, svn.Wrap(svn.ErrFSCorrupt, fmt.Sprintf("%s: revision %d properties: %s", svn.ErrFSCorrupt, revision, err), err)
	}
	return state, nil
}

// ChangeRevisionProp sets or deletes a revision property under the write lock.
// Unless dontCare is set, oldValue must match; nil means the property must be absent.
// Edits whose serialized hashfile or packed container would exceed FSFS revprop
// size bounds fail with [svn.ErrIncorrectParams] before modifying on-disk state.
func (filesystem *FS) ChangeRevisionProp(ctx context.Context, revision svn.Revnum, name string, value, oldValue []byte, dontCare bool) error {
	return filesystem.changeRevisionPropWithLimits(ctx, revision, name, value, oldValue, dontCare, maxLooseRevpropBytes, maxPackedRevpropBytes)
}

func (filesystem *FS) changeRevisionPropWithLimits(
	ctx context.Context,
	revision svn.Revnum,
	name string,
	value, oldValue []byte,
	dontCare bool,
	maxLooseBytes, maxPackBytes int64,
) error {
	if filesystem == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if revision < 0 {
		return svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("%s: revision %d", svn.ErrFSNoSuchRevision, revision))
	}
	if name == "" || strings.ContainsAny(name, "\x00\r\n") {
		return svn.NewError(svn.ErrIncorrectParams, svn.ErrIncorrectParams.Error()+": invalid revision property name")
	}
	return filesystem.withDBLock(ctx, "write-lock", func() error {
		state, err := filesystem.loadRevpropStateUnderLock(ctx, revision)
		if err != nil {
			return err
		}
		changed, err := applyRevpropMutation(state.properties, name, value, oldValue, dontCare)
		if err != nil || !changed {
			return err
		}
		if serializedPropsBytes(state.properties) > maxLooseBytes {
			return svn.NewError(svn.ErrIncorrectParams, svn.ErrIncorrectParams.Error()+": revision properties exceed maximum size")
		}
		return filesystem.writeLoadedRevisionProps(ctx, state, maxPackBytes)
	})
}

func applyRevpropMutation(properties svn.Props, name string, value, oldValue []byte, dontCare bool) (bool, error) {
	actual, found := properties[name]
	if !dontCare && (oldValue == nil && found || oldValue != nil && (!found || !bytes.Equal(actual, oldValue))) {
		return false, svn.NewError(svn.ErrFSPropBasevalueMismatch, svn.ErrFSPropBasevalueMismatch.Error()+": "+name)
	}
	// Apache Subversion 1.15.0 libsvn_fs_fs/fs_fs.c:change_rev_prop_body
	// skips rewriting/fsyncing the revprop file or pack when the edit is a no-op.
	if (!found && value == nil) || (found && value != nil && bytes.Equal(actual, value)) {
		return false, nil
	}
	if value == nil {
		delete(properties, name)
	} else {
		properties[name] = bytes.Clone(value)
	}
	return true, nil
}

func (filesystem *FS) writeLoadedRevisionProps(ctx context.Context, state revpropEditState, maxPackBytes int64) error {
	encoded := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(encoded)
	if err := hashfile.Write(encoded, state.properties); err != nil {
		return err
	}
	dbRoot, err := os.OpenRoot(filepath.Join(filesystem.path, "db"))
	if err != nil {
		return fmt.Errorf("open repository db root: %w", err)
	}
	defer func() { _ = dbRoot.Close() }()
	basePerm := resolveRevpropBasePerm(dbRoot)
	if state.manifest == nil {
		return writeRevpropFileAtomicInRoot(dbRoot, state.relPath, encoded.Bytes(), basePerm)
	}
	values := slices.Clone(state.values)
	values[state.index] = encoded.Bytes()
	manifest := slices.Clone(state.manifest)
	if err := filesystem.writeRevpropPackInRoot(ctx, dbRoot, state.relPath, manifest, state.start, values, state.index, basePerm, maxPackBytes); err != nil {
		return err
	}
	if filesystem.Cache != nil {
		filesystem.revpropManifests.remove(filesystem.revpropManifestCacheKey(state.shardStr))
	}
	return nil
}

func resolveRevpropBasePerm(dbRoot *os.Root) os.FileMode {
	if curInfo, err := dbRoot.Stat("current"); err == nil {
		return curInfo.Mode().Perm()
	}
	return revpropFileMode
}

func replaceRevpropInRoot(dbRoot *os.Root, relPath string, data []byte, defaultPerm os.FileMode, preserveDstPerm bool) (bool, error) {
	targetPerm := defaultPerm
	if dstInfo, statErr := dbRoot.Lstat(relPath); statErr == nil {
		if dstInfo.Mode()&os.ModeSymlink != 0 || !dstInfo.Mode().IsRegular() {
			return false, svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("%s: revprop target %q is not a regular file", svn.ErrFSCorrupt, relPath))
		}
		if preserveDstPerm {
			targetPerm = dstInfo.Mode().Perm()
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return false, fmt.Errorf("stat revprop target %s: %w", relPath, statErr)
	}
	tmp, tmpRel, err := openTempInDBRoot(dbRoot, filepath.Dir(relPath), txnTempFileMode)
	if err != nil {
		return false, err
	}
	tmpInfo, err := stageRevpropTemp(tmp, data, targetPerm)
	if err != nil {
		cleanupStagedTempInRoot(dbRoot, tmpRel, tmpInfo)
		return false, err
	}
	return publishPinnedRevpropInRoot(dbRoot, tmpRel, relPath, tmp, tmpInfo)
}

func stageRevpropTemp(tmp *os.File, data []byte, perm os.FileMode) (os.FileInfo, error) {
	tmpInfo, err := tmp.Stat()
	if err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil {
		err = tmp.Chmod(perm)
	}
	if err == nil {
		err = syncFile(tmp)
	}
	if err != nil {
		_ = tmp.Close()
		return tmpInfo, fmt.Errorf("write revprop temp file: %w", err)
	}
	return tmpInfo, nil
}

// publishPinnedRevpropInRoot returns published=true once renameInDBRootRetry
// commits the atomic destination replacement so callers never delete newly
// referenced split packs on post-rename verification/close errors.
func publishPinnedRevpropInRoot(dbRoot *os.Root, tmpRel, relPath string, tmp *os.File, tmpInfo os.FileInfo) (bool, error) {
	const corruptMsg = "staged revprop file changed during publication"
	pin, err := preparePinnedForRename(dbRoot, tmpRel, tmp, tmpInfo, corruptMsg)
	if err != nil {
		cleanupStagedTempInRoot(dbRoot, tmpRel, tmpInfo)
		return false, err
	}
	if err = verifyStagedEntryInRoot(dbRoot, tmpRel, tmpInfo, corruptMsg); err != nil {
		_ = pin.Close()
		cleanupStagedTempInRoot(dbRoot, tmpRel, tmpInfo)
		return false, err
	}
	if err = renameInDBRootRetry(dbRoot, tmpRel, relPath); err != nil {
		_ = pin.Close()
		cleanupStagedTempInRoot(dbRoot, tmpRel, tmpInfo)
		return false, err
	}
	if err = verifyStagedEntryInRoot(dbRoot, relPath, tmpInfo, corruptMsg); err != nil {
		_ = pin.Close()
		return true, err
	}
	if closeErr := pin.Close(); closeErr != nil {
		return true, fmt.Errorf("finalize revprop %s: %w", relPath, closeErr)
	}
	return true, nil
}

func writeRevpropFileAtomicInRoot(dbRoot *os.Root, relPath string, data []byte, defaultPerm os.FileMode) error {
	if _, err := replaceRevpropInRoot(dbRoot, relPath, data, defaultPerm, true); err != nil {
		return err
	}
	return syncDirInDBRoot(dbRoot, filepath.Dir(relPath))
}

func (filesystem *FS) revpropManifestCacheKey(shardStr string) string {
	return filesystem.cachePrefix + ":" + shardStr
}

func (filesystem *FS) revpropPathResolved(ctx context.Context, revision svn.Revnum, forceDisk bool) (string, []string, error) {
	relPath, manifest, err := filesystem.revpropRelPathResolved(ctx, revision, forceDisk)
	if err != nil {
		return "", nil, err
	}
	return filepath.Join(filesystem.path, "db", relPath), manifest, nil
}

func (filesystem *FS) revpropRelPathResolved(ctx context.Context, revision svn.Revnum, forceDisk bool) (string, []string, error) {
	if filesystem.format.Layout == LayoutLinear {
		return filepath.Join("revprops", strconv.FormatInt(int64(revision), 10)), nil, nil
	}
	shard := int64(revision) / filesystem.format.ShardSize
	shardStr := strconv.FormatInt(shard, 10)
	// Revision 0 is never packed in FSFS (revprops.c:325), so skip db/min-unpacked-rev.
	if revision == 0 || filesystem.format.Number < 6 {
		return filepath.Join("revprops", shardStr, strconv.FormatInt(int64(revision), 10)), nil, nil
	}
	// db/min-unpacked-rev is monotonically non-decreasing; only refresh from disk
	// when forceDisk is requested or revision is not yet known to be packed.
	minimum := filesystem.minUnpackedRev.Load()
	if forceDisk || int64(revision) >= minimum {
		var err error
		minimum, err = readMinUnpackedRev(filesystem.path, filesystem.format)
		if err != nil {
			return "", nil, err
		}
		if minimum > 0 {
			filesystem.advanceMinUnpackedRev(minimum)
		}
	}
	if int64(revision) >= minimum {
		return filepath.Join("revprops", shardStr, strconv.FormatInt(int64(revision), 10)), nil, nil
	}
	packRelDir := filepath.Join("revprops", shardStr+".pack")
	firstPacked := max(shard*filesystem.format.ShardSize, 1)
	expectedEntries := (shard+1)*filesystem.format.ShardSize - firstPacked
	if expectedEntries <= 0 || expectedEntries > int64(math.MaxInt) {
		return "", nil, svn.ErrFSCorruptRevpropManifest
	}
	files, err := filesystem.loadRevpropManifest(ctx, shardStr, packRelDir, int(expectedEntries), forceDisk)
	if err != nil {
		return "", nil, err
	}
	index := int64(revision) - firstPacked
	if index < 0 || index >= int64(len(files)) {
		return "", nil, svn.NewError(svn.ErrFSCorruptRevpropManifest, fmt.Sprintf("%s: revision %d is missing", svn.ErrFSCorruptRevpropManifest, revision))
	}
	return filepath.Join(packRelDir, files[index]), files, nil
}

func (filesystem *FS) loadRevpropManifest(ctx context.Context, shardStr, packRelDir string, expectedCount int, forceDisk bool) ([]string, error) {
	relManifest := filepath.Join(packRelDir, "manifest")
	if forceDisk || filesystem.Cache == nil || filesystem.revpropManifests.budget <= 0 {
		files, _, _, err := filesystem.readRevpropManifestInDB(ctx, relManifest, expectedCount)
		return files, err
	}
	info, statErr := filesystem.statDBRevpropFile(relManifest)
	if statErr != nil {
		if errors.Is(statErr, errNotRegularMetadataFile) {
			return nil, svn.NewError(svn.ErrFSCorruptRevpropManifest, fmt.Sprintf("%s: invalid revprop manifest file", svn.ErrFSCorruptRevpropManifest))
		}
		return nil, svn.Wrap(svn.ErrFSCorruptRevpropManifest, fmt.Sprintf("%s: %s", svn.ErrFSCorruptRevpropManifest, statErr), statErr)
	}
	cacheKey := filesystem.revpropManifestCacheKey(shardStr)
	if cached, ok := filesystem.revpropManifests.get(cacheKey); ok {
		if cached.matches(info) && (expectedCount <= 0 || len(cached.files) == expectedCount) {
			return cached.files, nil
		}
		filesystem.revpropManifests.remove(cacheKey)
	}
	loaded, err := filesystem.revpropManifests.getOrLoad(ctx, cacheKey, func(loadCtx context.Context) (cachedRevpropManifest, int, error) {
		files, fdInfo, byteCost, readErr := filesystem.readRevpropManifestInDB(loadCtx, relManifest, expectedCount)
		if readErr != nil {
			return cachedRevpropManifest{}, 0, readErr
		}
		entry := cachedRevpropManifest{info: fdInfo, files: files}
		cost := manifestBaseCost + len(cacheKey) + byteCost + revpropManifestEntryCost*cap(files)
		return entry, cost, nil
	})
	if err != nil {
		return nil, err
	}
	return loaded.files, nil
}

func validRevpropManifestEntryBytes(field []byte) bool {
	dot := bytes.IndexByte(field, '.')
	if dot <= 0 || dot >= len(field)-1 || bytes.IndexByte(field[dot+1:], '.') >= 0 {
		return false
	}
	firstRev, firstOK := parseNonNegInt64(field[:dot])
	_, tagOK := parseNonNegInt64(field[dot+1:])
	// Revision 0 is never packed in FSFS (revprops.c:325), so pack start >= 1.
	return firstOK && firstRev >= 1 && tagOK
}

// parseRevpropManifestBytes parses db/revprops/<shard>.pack/manifest per Apache
// Subversion 1.15.0 libsvn_fs_fs/revprops.c:read_pack_manifest: each entry must
// occupy its own newline-terminated "<first_rev>.<tag>" line (first_rev >= 1),
// and when expectedCount > 0 the manifest must contain exactly expectedCount
// entries (ShardSize-1 for shard 0, ShardSize for shards > 0).
func parseRevpropManifestBytes(manifest []byte, expectedCount int) ([]string, int, error) {
	if len(manifest) == 0 || bytes.IndexByte(manifest, 0) >= 0 {
		return nil, 0, svn.ErrFSCorruptRevpropManifest
	}
	initCap := min(bytes.Count(manifest, []byte{'\n'}), maxRevpropPackInitialCap)
	if expectedCount > 0 && expectedCount < initCap {
		initCap = expectedCount
	}
	files := make([]string, 0, initCap)
	var (
		prevEntry string
		byteCost  int
	)
	for rest := manifest; len(rest) > 0; {
		rawLine, after, hasNL := bytes.Cut(rest, []byte{'\n'})
		if !hasNL {
			return nil, 0, svn.ErrFSCorruptRevpropManifest
		}
		rest = after
		field := bytes.TrimSuffix(rawLine, []byte{'\r'})
		if expectedCount > 0 && len(files) >= expectedCount {
			return nil, 0, svn.ErrFSCorruptRevpropManifest
		}
		if !validRevpropManifestEntryBytes(field) {
			return nil, 0, svn.ErrFSCorruptRevpropManifest
		}
		entry := prevEntry
		if prevEntry == "" || string(field) != prevEntry {
			entry = string(field)
			prevEntry = entry
			byteCost += len(entry)
		}
		files = append(files, entry)
	}
	if expectedCount > 0 && len(files) != expectedCount {
		return nil, 0, svn.ErrFSCorruptRevpropManifest
	}
	return files, byteCost, nil
}

func (filesystem *FS) readRevpropManifestInDB(ctx context.Context, relManifest string, expectedCount int) ([]string, os.FileInfo, int, error) {
	manifest, info, err := filesystem.readDBRevpropBoundedWithInfo(ctx.Done(), ctx.Err, relManifest, maxPackManifestBytes)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, 0, err
		}
		if errors.Is(err, errNotRegularMetadataFile) {
			return nil, nil, 0, svn.NewError(svn.ErrFSCorruptRevpropManifest, fmt.Sprintf("%s: invalid revprop manifest file", svn.ErrFSCorruptRevpropManifest))
		}
		return nil, nil, 0, svn.Wrap(svn.ErrFSCorruptRevpropManifest, fmt.Sprintf("%s: %s", svn.ErrFSCorruptRevpropManifest, err), err)
	}
	files, byteCost, err := parseRevpropManifestBytes(manifest, expectedCount)
	if err != nil {
		return nil, nil, 0, err
	}
	return files, info, byteCost, nil
}

func readRevpropManifestFromDisk(manifestPath string) ([]string, os.FileInfo, int, error) {
	f, info, err := openMetadataDescriptor(manifestPath)
	if err != nil {
		if errors.Is(err, errNotRegularMetadataFile) {
			return nil, nil, 0, svn.NewError(svn.ErrFSCorruptRevpropManifest, fmt.Sprintf("%s: invalid revprop manifest file", svn.ErrFSCorruptRevpropManifest))
		}
		return nil, nil, 0, svn.Wrap(svn.ErrFSCorruptRevpropManifest, fmt.Sprintf("%s: %s", svn.ErrFSCorruptRevpropManifest, err), err)
	}
	manifest, info, err := readBoundedRegularHandle(f, info, maxPackManifestBytes)
	if err != nil {
		return nil, nil, 0, svn.Wrap(svn.ErrFSCorruptRevpropManifest, fmt.Sprintf("%s: %s", svn.ErrFSCorruptRevpropManifest, err), err)
	}
	files, byteCost, err := parseRevpropManifestBytes(manifest, 0)
	if err != nil {
		return nil, nil, 0, err
	}
	return files, info, byteCost, nil
}

type propPack struct {
	start  int64
	values [][]byte
}

func (filesystem *FS) decodeRevpropPack(packed []byte, revision svn.Revnum) (int64, [][]byte, error) {
	// Unlike immutable revisions these may change externally. Key by the
	// exact on-disk content digest, not just a revision or manifest filename.
	cache := &filesystem.revprops
	var digest [sha256.Size]byte
	if cache.budget > 0 {
		digest = sha256.Sum256(packed)
		if p, ok := cache.get(digest); ok && int64(revision) >= p.start && int64(revision)-p.start < int64(len(p.values)) {
			return p.start, p.values, nil
		}
	}
	data, err := decodePackedString(packed)
	if err != nil {
		return 0, nil, err
	}
	start, values, err := parseRevpropPack(data, revision)
	if err == nil && cache.budget > 0 {
		cache.put(digest, propPack{start, values}, revpropPackBaseCost+sha256.Size+cap(data)+revpropSliceHeaderCost*len(values))
	}
	return start, values, err
}

// revprops.c:write_packed_revprop balances two packs, isolating an oversized edit.
func packEnds(values [][]byte, changed int, limit int64) []int {
	const overhead = 21 // SVN_INT64_BUFFER_SIZE
	total := int64(len(values)+2) * overhead
	for _, v := range values {
		total += int64(len(v))
	}
	if total < limit || len(values) == 1 {
		return []int{len(values)}
	}
	left, right := int64(2*overhead), int64(2*overhead)
	i, j := 0, len(values)-1
	for i <= j {
		if left+int64(len(values[i])) < right+int64(len(values[j])) {
			left += int64(len(values[i])) + overhead
			i++
		} else {
			right += int64(len(values[j])) + overhead
			j--
		}
	}
	if left > limit || right > limit {
		return []int{changed, changed + 1, len(values)}
	}
	return []int{i, len(values)}
}

func formatRevpropManifestBytes(manifest []string) []byte {
	total := 0
	for _, entry := range manifest {
		total += len(entry) + 1
	}
	out := make([]byte, 0, total)
	for _, entry := range manifest {
		out = append(out, entry...)
		out = append(out, '\n')
	}
	return out
}

func cleanupSplitRevpropPacksInRoot(dbRoot *os.Root, relPaths []string) {
	for _, p := range relPaths {
		_ = removeInDBRootIfExists(dbRoot, p)
	}
}

func stageSplitRevpropChunksInRoot(
	ctx context.Context,
	dbRoot *os.Root,
	relDir string,
	manifest []string,
	offset int,
	start int64,
	tag uint64,
	values [][]byte,
	ends []int,
	compress bool,
	defaultPerm os.FileMode,
	maxPackBytes int64,
) (_ []string, err error) {
	created := make([]string, 0, len(ends))
	defer func() {
		if err != nil {
			cleanupSplitRevpropPacksInRoot(dbRoot, created)
		}
	}()
	from := 0
	for _, end := range ends {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		if from == end {
			continue
		}
		first := start + int64(from)
		file := strconv.FormatInt(first, 10) + "." + strconv.FormatUint(tag+1, 10)
		if slices.Contains(manifest, file) {
			return nil, svn.ErrFSCorruptRevpropManifest
		}
		encoded, encodeErr := encodeRevpropPackWithLimit(first, values[from:end], compress, maxPackedRevpropExpansionFactor, maxPackBytes)
		if encodeErr != nil {
			return nil, encodeErr
		}
		splitRel := filepath.Join(relDir, file)
		// Apply the source pack / db/current permission unconditionally rather than
		// preserving any mode left on an unreferenced orphan split chunk.
		var placed bool
		placed, err = replaceRevpropInRoot(dbRoot, splitRel, encoded, defaultPerm, false)
		if placed {
			created = append(created, splitRel)
		}
		if err != nil {
			return nil, err
		}
		if err = syncDirInDBRoot(dbRoot, relDir); err != nil {
			return nil, err
		}
		for i := from; i < end; i++ {
			manifest[offset+i] = file
		}
		from = end
	}
	return created, nil
}

func (filesystem *FS) writeRevpropPackInRoot(
	ctx context.Context,
	dbRoot *os.Root,
	relName string,
	manifest []string,
	start int64,
	values [][]byte,
	changed int,
	defaultPerm os.FileMode,
	maxPackBytes int64,
) error {
	compress := filesystem.config.CompressPackedRevProps
	ends := packEnds(values, changed, filesystem.config.RevPropPackSize)
	if len(ends) == 1 {
		encoded, err := encodeRevpropPackWithLimit(start, values, compress, maxPackedRevpropExpansionFactor, maxPackBytes)
		if err != nil {
			return err
		}
		return writeRevpropFileAtomicInRoot(dbRoot, relName, encoded, defaultPerm)
	}
	relDir, old := filepath.Dir(relName), filepath.Base(relName)
	_, suffix, _ := strings.Cut(old, ".")
	tag, err := strconv.ParseUint(suffix, 10, 63)
	if err != nil || tag == math.MaxInt64 {
		return svn.ErrFSCorruptRevpropManifest
	}
	offset, err := filesystem.revpropManifestOffset(manifest, old, start, len(values))
	if err != nil {
		return err
	}
	// Copy the replaced pack file's permissions (or db/current fallback) onto
	// newly created split pack chunks, matching svn_fs_fs__move_into_place, and
	// reject non-regular source entries (including in-root symlinks).
	packPerm := defaultPerm
	if oldInfo, statErr := dbRoot.Lstat(relName); statErr == nil {
		if !oldInfo.Mode().IsRegular() {
			return svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("%s: packed revprop %q is not a regular file", svn.ErrFSCorrupt, relName))
		}
		packPerm = oldInfo.Mode().Perm()
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("stat packed revprop %s: %w", relName, statErr)
	}
	created, err := stageSplitRevpropChunksInRoot(ctx, dbRoot, relDir, manifest, offset, start, tag, values, ends, compress, packPerm, maxPackBytes)
	if err != nil {
		return err
	}
	manifestRel := filepath.Join(relDir, "manifest")
	if err := publishSplitRevpropManifest(dbRoot, manifestRel, formatRevpropManifestBytes(manifest), defaultPerm, created, func(mRoot *os.Root, mRel string, data []byte, perm os.FileMode) (bool, error) {
		return replaceRevpropInRoot(mRoot, mRel, data, perm, true)
	}); err != nil {
		return err
	}
	// Once manifest has been atomically renamed, new split packs are live and
	// must never be deleted even if syncing the parent directory fails.
	if err := syncDirInDBRoot(dbRoot, relDir); err != nil {
		return err
	}
	return removeInDBRootIfExists(dbRoot, relName)
}

func publishSplitRevpropManifest(
	dbRoot *os.Root,
	manifestRel string,
	manifestBytes []byte,
	defaultPerm os.FileMode,
	created []string,
	publish func(*os.Root, string, []byte, os.FileMode) (bool, error),
) error {
	published, err := publish(dbRoot, manifestRel, manifestBytes, defaultPerm)
	if err != nil {
		if !published {
			cleanupSplitRevpropPacksInRoot(dbRoot, created)
		}
		return err
	}
	return nil
}

// A split may replace only the contiguous run of manifest entries for the old pack.
func (filesystem *FS) revpropManifestOffset(manifest []string, old string, start int64, count int) (int, error) {
	shard := filesystem.format.ShardSize
	if shard <= 0 || start < 0 || count < 0 || count > len(manifest) {
		return 0, svn.ErrFSCorruptRevpropManifest
	}
	offset64 := start - max(1, start/shard*shard)
	if offset64 < 0 || offset64 > int64(len(manifest)-count) {
		return 0, svn.ErrFSCorruptRevpropManifest
	}
	offset := int(offset64)
	for i, file := range manifest {
		if (file == old) != (i >= offset && i < offset+count) {
			return 0, svn.ErrFSCorruptRevpropManifest
		}
	}
	return offset, nil
}

// encodeRevpropPack encodes a revprop pack container, optionally applying zlib
// compression per libsvn_fs_fs/revprops.c and libsvn_subr/compress_zlib.c:
// payloads shorter than minCompressedRevpropBytes, whose compressed representation
// is not strictly smaller than the uncompressed container, or whose expansion
// ratio would exceed maxExpansion (decodePackedString's limit) are stored
// uncompressed so roundtrip reads never fail and len(payload) == origLen
// remains unambiguous.
const maxPooledRevpropBufCap = 256 << 10

//nolint:gochecknoglobals // process-wide sync.Pool reusing temporary packed-revprop buffers
var revpropBufPool = sync.Pool{
	New: func() any { return new(bytes.Buffer) },
}

func acquireRevpropBuf(capHint int) *bytes.Buffer {
	buf, ok := revpropBufPool.Get().(*bytes.Buffer)
	if !ok || buf == nil {
		buf = new(bytes.Buffer)
	}
	buf.Reset()
	if capHint > 0 && capHint <= maxPooledRevpropBufCap {
		buf.Grow(capHint)
	}
	return buf
}

func releaseRevpropBuf(buf *bytes.Buffer) {
	if buf == nil || buf.Cap() > maxPooledRevpropBufCap {
		return
	}
	buf.Reset()
	revpropBufPool.Put(buf)
}

func decimalDigitsInt64(n int64) int64 {
	if n < 0 {
		var stack [24]byte
		return int64(len(strconv.AppendInt(stack[:0], n, 10)))
	}
	var digits int64 = 1
	for n >= 10 {
		n /= 10
		digits++
	}
	return digits
}

func exactRevpropPackBytes(start int64, values [][]byte) int64 {
	// "<start>\n<count>\n" + "<len(v)>\n"... + "\n" + payload bytes.
	total := decimalDigitsInt64(start) + 1 + decimalDigits(len(values)) + 2
	for _, v := range values {
		entry := decimalDigits(len(v)) + 1 + int64(len(v))
		if total > math.MaxInt64-entry {
			return math.MaxInt64
		}
		total += entry
	}
	return total
}

func encodeRevpropPack(start int64, values [][]byte, compress bool, maxExpansion uint64) ([]byte, error) {
	return encodeRevpropPackWithLimit(start, values, compress, maxExpansion, maxPackedRevpropBytes)
}

func encodeRevpropPackWithLimit(start int64, values [][]byte, compress bool, maxExpansion uint64, maxPackBytes int64) ([]byte, error) {
	exactBytes := exactRevpropPackBytes(start, values)
	if exactBytes > maxPackBytes {
		return nil, svn.NewError(svn.ErrIncorrectParams, svn.ErrIncorrectParams.Error()+": packed revision properties exceed maximum size")
	}
	rawHint := int(min(exactBytes, int64(maxPooledRevpropBufCap)))
	result := acquireRevpropBuf(rawHint)
	defer releaseRevpropBuf(result)
	result.Write(strconv.AppendInt(result.AvailableBuffer(), start, 10))
	result.WriteByte('\n')
	result.Write(strconv.AppendInt(result.AvailableBuffer(), int64(len(values)), 10))
	result.WriteByte('\n')
	for _, v := range values {
		result.Write(strconv.AppendInt(result.AvailableBuffer(), int64(len(v)), 10))
		result.WriteByte('\n')
	}
	result.WriteByte('\n')
	for _, v := range values {
		result.Write(v)
	}
	data := result.Bytes()
	var prefixBuf [packedUintMaxBytes]byte
	prefix := encodePackedUintInto(&prefixBuf, uint64(len(data)))
	if compress && len(data) >= minCompressedRevpropBytes && maxExpansion > 0 {
		compressedBuf := acquireRevpropBuf(len(data)/2 + 64)
		defer releaseRevpropBuf(compressedBuf)
		if err := deflatePackedRevpropsInto(compressedBuf, data); err != nil {
			return nil, err
		}
		compressed := compressedBuf.Bytes()
		encodedLen := uint64(len(prefix)) + uint64(len(compressed))
		if len(compressed) < len(data) && (uint64(len(data))-1)/maxExpansion < encodedLen {
			out := make([]byte, len(prefix)+len(compressed))
			copy(out, prefix)
			copy(out[len(prefix):], compressed)
			return out, nil
		}
	}
	out := make([]byte, len(prefix)+len(data))
	copy(out, prefix)
	copy(out[len(prefix):], data)
	return out, nil
}

func deflatePackedRevpropsInto(dst *bytes.Buffer, data []byte) error {
	zw, ok := revpropZlibWriterPool.Get().(*zlib.Writer)
	if !ok || zw == nil {
		var err error
		zw, err = zlib.NewWriterLevel(dst, defaultZlibLevel)
		if err != nil {
			return fmt.Errorf("create packed revprop compressor: %w", err)
		}
	} else {
		zw.Reset(dst)
	}
	_, writeErr := zw.Write(data)
	closeErr := zw.Close()
	zw.Reset(io.Discard)
	revpropZlibWriterPool.Put(zw)
	if writeErr != nil {
		return fmt.Errorf("compress packed revprops: %w", writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("finish packed revprop compression: %w", closeErr)
	}
	return nil
}

func encodePackedUintInto(encoded *[packedUintMaxBytes]byte, value uint64) []byte {
	index := len(encoded)
	index--
	encoded[index] = byte(value & packedUintMask)
	for value >>= packedUintBits; value != 0; value >>= packedUintBits {
		index--
		encoded[index] = byte(value&packedUintMask) | packedUintContBit
	}
	return encoded[index:]
}

// RevisionProps reads a revision's properties from its loose file or current pack.
func (filesystem *FS) RevisionProps(ctx context.Context, revision svn.Revnum) (svn.Props, error) {
	if filesystem == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	youngest, err := filesystem.YoungestRevision(ctx)
	if err != nil {
		return nil, err
	}
	if revision < 0 || revision > youngest {
		return nil, svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("%s: revision %d", svn.ErrFSNoSuchRevision, revision))
	}
	data, err := filesystem.revisionPropData(ctx, revision)
	if err != nil {
		return nil, err
	}
	var src bytes.Reader
	src.Reset(data)
	properties, err := hashfile.Read(&src)
	if err != nil {
		return nil, svn.Wrap(svn.ErrFSCorrupt, fmt.Sprintf("%s: revision %d properties: %s", svn.ErrFSCorrupt, revision, err), err)
	}
	return properties, nil
}

func (filesystem *FS) revisionPropData(ctx context.Context, revision svn.Revnum) ([]byte, error) {
	// Always consult revpropPathResolved before reading a loose file: Apache
	// publishes min-unpacked-rev before deleting loose shards, so interrupted
	// cleanup can leave obsolete loose files behind. Retries force a fresh
	// disk manifest read if a concurrent pack split unlinked the previous pack.
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		relPath, manifest, err := filesystem.revpropRelPathResolved(ctx, revision, attempt > 0)
		if err != nil {
			return nil, err
		}
		retries, limit := looseRevpropReadRetries, maxLooseRevpropBytes
		if manifest != nil {
			retries, limit = packedRevpropReadRetries, maxPackedRevpropFileBytes
		}
		data, _, err := filesystem.readDBRevpropBoundedWithInfo(ctx.Done(), ctx.Err, relPath, limit)
		if errors.Is(err, os.ErrNotExist) && attempt < retries {
			continue
		}
		if err != nil {
			if manifest == nil {
				return nil, classifyLooseRevpropError(revision, err)
			}
			return nil, classifyPackedRevpropError(err)
		}
		if manifest == nil {
			return data, nil
		}
		start, values, err := filesystem.decodeRevpropPack(data, revision)
		if err != nil {
			return nil, err
		}
		return values[int64(revision)-start], nil
	}
}

func packedRevpropError(detail string) error {
	return svn.NewError(svn.ErrFSPackedRevpropReadFailure, svn.ErrFSPackedRevpropReadFailure.Error()+": "+detail)
}

func decodePackedString(data []byte) ([]byte, error) {
	reader := bytes.NewReader(data)
	length, err := readPackedUint(reader)
	if err != nil || length > maxPackedRevpropBytes || length > uint64(len(data))*maxPackedRevpropExpansionFactor {
		return nil, packedRevpropError("invalid packed revprop length")
	}
	origLen := int(length)
	payload := data[len(data)-reader.Len():]
	if len(payload) == origLen {
		return payload, nil
	}
	return inflatePackedRevprops(payload, origLen)
}

func inflatePackedRevprops(payload []byte, origLen int) ([]byte, error) {
	payloadReader := bytes.NewReader(payload)
	var compressed io.ReadCloser
	if pooled, ok := revpropZlibReaderPool.Get().(io.ReadCloser); ok && pooled != nil {
		if resetter, isResetter := pooled.(zlib.Resetter); isResetter && resetter.Reset(payloadReader, nil) == nil {
			compressed = pooled
		}
		// Never put back a reader whose Reset failed: it may still reference payloadReader.
	}
	if compressed == nil {
		var err error
		compressed, err = zlib.NewReader(payloadReader)
		if err != nil {
			return nil, svn.Wrap(svn.ErrFSPackedRevpropReadFailure, fmt.Sprintf("%s: invalid compressed packed revprops: %s", svn.ErrFSPackedRevpropReadFailure, err), err)
		}
	}
	result := make([]byte, origLen)
	_, readErr := io.ReadFull(compressed, result)
	var extra [1]byte
	extraN, extraErr := compressed.Read(extra[:])
	closeErr := compressed.Close()
	trailing := payloadReader.Len() != 0
	if resetter, ok := compressed.(zlib.Resetter); ok && resetter.Reset(bytes.NewReader(emptyZlibStream), nil) == nil {
		revpropZlibReaderPool.Put(compressed)
	}
	if readErr != nil || closeErr != nil || trailing || extraN > 0 || (extraErr != nil && !errors.Is(extraErr, io.EOF)) {
		return nil, packedRevpropError("packed revprop size mismatch")
	}
	return result, nil
}

var (
	errInvalidPackedInteger  = errors.New("invalid packed integer")
	errPackedIntegerOverflow = errors.New("packed integer overflow")
)

func readPackedUint(reader *bytes.Reader) (uint64, error) {
	var value uint64
	for range packedUintMaxBytes {
		current, err := reader.ReadByte()
		if err != nil || value > ^uint64(0)>>packedUintBits {
			return 0, errInvalidPackedInteger
		}
		value = value<<packedUintBits | uint64(current&packedUintMask)
		if current&packedUintContBit == 0 {
			return value, nil
		}
	}
	return 0, errPackedIntegerOverflow
}

func parseRevpropPack(data []byte, revision svn.Revnum) (int64, [][]byte, error) {
	raw := bytes.NewReader(data)
	reader := acquireRepBufReader(raw)
	defer releaseRepBufReader(reader)
	start, err := readContainerNumber(reader)
	if err != nil {
		return 0, nil, err
	}
	count, err := readContainerNumber(reader)
	if err != nil || start < 1 || count <= 0 || revision < svn.Revnum(start) || int64(revision)-start >= count {
		return 0, nil, packedRevpropError("invalid packed revprop revision range")
	}
	// Each header entry requires at least two bytes ("0\n"), so count cannot
	// exceed len(data)/2; bound initial capacity so a forged huge count header
	// fails on the first truncated line instead of allocating hundreds of MiB.
	if count > int64(len(data))/2 {
		return 0, nil, packedRevpropError("invalid packed revprop count")
	}
	sizes := make([]int, 0, int(min(count, maxRevpropPackInitialCap)))
	var total int
	for range count {
		rawSize, readErr := readContainerNumber(reader)
		if readErr != nil || rawSize < 0 || rawSize > math.MaxInt32 {
			return 0, nil, packedRevpropError("invalid packed revprop size")
		}
		n := int(rawSize)
		if n > len(data)-total {
			return 0, nil, packedRevpropError("invalid packed revprop size")
		}
		sizes = append(sizes, n)
		total += n
	}
	separator, err := reader.ReadByte()
	if err != nil || separator != '\n' {
		return 0, nil, packedRevpropError("missing packed revprop header separator")
	}
	offset := len(data) - raw.Len() - reader.Buffered()
	if len(data)-offset != total {
		return 0, nil, svn.ErrFSPackedRevpropReadFailure
	}
	values := make([][]byte, count)
	for i, n := range sizes {
		values[i] = data[offset : offset+n]
		offset += n
	}
	return start, values, nil
}

func readContainerNumber(reader *bufio.Reader) (int64, error) {
	line, err := reader.ReadSlice('\n')
	if err != nil {
		return 0, packedRevpropError("truncated packed revprop header")
	}
	digits := line[:len(line)-1]
	if len(digits) == 0 {
		return 0, packedRevpropError("invalid packed revprop number")
	}
	var value int64
	for _, b := range digits {
		if b < '0' || b > '9' {
			return 0, packedRevpropError("invalid packed revprop number")
		}
		d := int64(b - '0')
		if value > (math.MaxInt64-d)/10 {
			return 0, packedRevpropError("invalid packed revprop number")
		}
		value = value*10 + d
	}
	return value, nil
}
