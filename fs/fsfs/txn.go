package fsfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/svnio"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

const (
	legacyTxnFormatCutoff = 3
	maxLegacyTxnSuffix    = 99999
	txnSequenceBase       = 36
	txnDirMode            = 0o777
	txnFileMode           = 0o666
	txnHashFileMode       = 0o444
	txnTempFileMode       = 0o600
)

// Transaction represents an open, mutable FSFS commit transaction.
type Transaction struct {
	filesystem        *FS
	name              string
	base              svn.Revnum
	mu                sync.Mutex
	root              *TxnRoot
	changes           map[string]fsapi.PathChange
	nextNode          int64
	protoSize         int64
	entries           []p2lEntry
	textReps          map[string]repCandidate
	nextCopy          int64
	persistedNextNode int64
	persistedNextCopy int64
	changeSize        int64

	batchReps   bool // OpenTxn may serve just one DAV request, unlike BeginTxn.
	deltaBases  map[*os.File]struct{}
	changesFile *os.File // Cached unbuffered txn handles on POSIX (closed on Commit/Abort).
	l2pFile     *os.File
	p2lFile     *os.File
	itemIdxFile *os.File

	legacyIDs     map[string]string
	legacyChanges os.FileInfo // Pre-1.5 transaction names can be reused.

	syncCurrentDir func(string) error // test override for the sync after renaming current
	io             commitIO           // optional test fault-injection hook for Sync/Rename
	maxTxnProps    int64              // optional test override for maxLooseRevpropBytes on .txn/props
}

type commitIO interface {
	SyncFile(*os.File) error
	Rename(oldpath, newpath string) error
}

func isNilInterface(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() { //nolint:exhaustive // only pointer/interface/func/slice/map/chan values can be nil inside a non-nil interface
	case reflect.Pointer, reflect.Interface, reflect.Func, reflect.Slice, reflect.Map, reflect.Chan:
		return rv.IsNil()
	default:
		return false
	}
}

func nonNilContext(ctx context.Context) context.Context {
	if isNilInterface(ctx) {
		return context.Background()
	}
	return ctx
}

func withoutCancel(ctx context.Context) context.Context {
	return context.WithoutCancel(nonNilContext(ctx))
}

// BeginTxn creates a new FSFS transaction rooted at base revision.
func (filesystem *FS) BeginTxn(ctx context.Context, base svn.Revnum) (fsapi.Txn, error) {
	if filesystem == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if filesystem.config.EnableRepSharing {
		if _, err := resolveRepCacheDriver(filesystem.repCacheDriver); err != nil {
			return nil, err
		}
	}
	youngest, err := filesystem.YoungestRevision(ctx)
	if err != nil {
		return nil, err
	}
	if base < 0 || base > youngest {
		return nil, svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("No such revision %d", base))
	}
	if filesystem.format.Number < legacyTxnFormatCutoff {
		t := &Transaction{filesystem: filesystem, base: base}
		if createErr := t.create(ctx); createErr != nil {
			return nil, createErr
		}
		return t, nil
	}
	return filesystem.beginSequencedTxn(ctx, base)
}

func (filesystem *FS) beginSequencedTxn(ctx context.Context, base svn.Revnum) (*Transaction, error) {
	var transaction *Transaction
	err := filesystem.withDBLock(ctx, "txn-current-lock", func() error {
		currentPath := filepath.Join(filesystem.path, "db", "txn-current")
		data, readErr := svnio.ReadFileLimit(currentPath, maxSmallMetadataBytes)
		if readErr != nil {
			return fmt.Errorf("read txn-current: %w", readErr)
		}
		trimmed := bytes.Trim(data, " \n\r\t")
		if !isLowerBase36Bytes(trimmed) {
			return svn.NewError(svn.ErrFSCorrupt, "invalid transaction sequence")
		}
		seqVal, ok := parseUintBytes(trimmed, txnSequenceBase)
		if !ok || seqVal >= uint64(math.MaxInt64) {
			return svn.NewError(svn.ErrFSCorrupt, "invalid transaction sequence")
		}
		sequence := int64(seqVal)
		var next int64
		var allocErr error
		transaction, next, allocErr = filesystem.allocateSequencedTxn(ctx, base, sequence)
		if allocErr != nil {
			return allocErr
		}
		var nextBuf [24]byte
		nextSeq := append(strconv.AppendInt(nextBuf[:0], next, txnSequenceBase), '\n')
		// Sync both the staging file and db/ directory (matching Apache
		// transaction.c:svn_io_write_atomic2 flush_to_disk=TRUE) so power loss
		// can never reuse a previously returned transaction name; allocateSequencedTxn
		// still self-heals past any pre-existing orphaned .txn directories.
		if writeErr := writeFileAtomic(currentPath, nextSeq, txnFileMode); writeErr != nil {
			_ = transaction.remove()
			return writeErr
		}
		return nil
	})
	return transaction, err
}

func isLowerBase36Bytes(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') {
			return false
		}
	}
	return true
}

// allocateSequencedTxn creates <base>-<seq>.txn, self-healing past any orphaned
// transaction directories left behind if an unclean power loss occurred before
// an unsynced db/txn-current update reached disk.
func (filesystem *FS) allocateSequencedTxn(ctx context.Context, base svn.Revnum, sequence int64) (*Transaction, int64, error) {
	for range maxLegacyTxnSuffix {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		if sequence > math.MaxInt64-1 {
			return nil, 0, svn.NewError(svn.ErrFSCorrupt, "invalid transaction sequence")
		}
		name := strconv.FormatInt(int64(base), 10) + "-" + strconv.FormatInt(sequence, txnSequenceBase)
		t := &Transaction{filesystem: filesystem, name: name, base: base, batchReps: true}
		err := t.create(ctx)
		if err == nil {
			return t, sequence + 1, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, 0, err
		}
		sequence++
	}
	return nil, 0, svn.ErrIOUniqueNamesExhausted
}

// Name returns the unique FSFS transaction identifier.
func (transaction *Transaction) Name() string {
	if transaction == nil {
		return ""
	}
	return transaction.name
}

// BaseRevision returns the revision this transaction is based on.
func (transaction *Transaction) BaseRevision() svn.Revnum {
	if transaction == nil {
		return svn.InvalidRevnum
	}
	transaction.mu.Lock()
	defer transaction.mu.Unlock()
	return transaction.base
}

// Root returns the mutable root handle for this transaction.
func (transaction *Transaction) Root(ctx context.Context) (fsapi.TxnRoot, error) {
	if transaction == nil || transaction.filesystem == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	transaction.mu.Lock()
	defer transaction.mu.Unlock()
	if err := transaction.checkFresh(); err != nil {
		return nil, err
	}
	return transaction.root, nil
}

// Properties reads the current transaction properties from disk.
func (transaction *Transaction) Properties(ctx context.Context) (svn.Props, error) {
	if transaction == nil || transaction.filesystem == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	transaction.mu.Lock()
	defer transaction.mu.Unlock()
	return transaction.readPropertiesUnlocked(ctx)
}

func (transaction *Transaction) propsByteLimit() int64 {
	if transaction.maxTxnProps > 0 {
		return transaction.maxTxnProps
	}
	return maxLooseRevpropBytes
}

func (transaction *Transaction) readPropertiesUnlocked(ctx context.Context) (svn.Props, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	limit := transaction.propsByteLimit()
	file, err := os.Open(transaction.path("props"))
	if err != nil {
		return nil, fmt.Errorf("open txn props: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, statErr := file.Stat()
	if statErr != nil {
		return nil, fmt.Errorf("stat txn props: %w", statErr)
	}
	if !info.Mode().IsRegular() {
		return nil, svn.NewError(svn.ErrFSCorrupt, "txn props is not a regular file")
	}
	if info.Size() > limit {
		return nil, svn.NewError(svn.ErrFSCorrupt, "txn props exceeds maximum size")
	}
	reader := acquireRepBufReader(io.LimitReader(file, limit+1))
	defer releaseRepBufReader(reader)
	props, err := hashfile.Read(reader)
	if err != nil {
		return nil, fmt.Errorf("read txn props: %w", err)
	}
	return props, nil
}

// ChangeProperty sets or deletes (when value is nil) a transaction property.
func (transaction *Transaction) ChangeProperty(ctx context.Context, name string, value []byte) error {
	if transaction == nil || transaction.filesystem == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	// libsvn_fs/fs-loader.c:941-946,976-1001. Only FS flags may preserve a client date.
	switch name {
	case "svn:check-ood", "svn:check-locks", "svn:client-date":
		return svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("Attempt to modify internal transaction property '%s'", name))
	}
	if name == "" || strings.ContainsAny(name, "\x00\r\n") {
		return svn.NewError(svn.ErrIncorrectParams, "invalid transaction property name")
	}
	return transaction.withLock(ctx, func() error {
		properties, err := transaction.readPropertiesUnlocked(ctx)
		if err != nil {
			return err
		}
		existing, found := properties[name]
		if (!found && value == nil) || (found && value != nil && bytes.Equal(existing, value)) {
			return nil
		}
		if value == nil {
			delete(properties, name)
		} else {
			properties[name] = value
		}
		if maxPostCommitPropsBytes(properties) > transaction.propsByteLimit() {
			return svn.NewError(svn.ErrIncorrectParams, "transaction properties exceed maximum size")
		}
		return writeTxnHash(transaction.path("props"), properties)
	})
}

const (
	hashPairFixedOverhead = int64(len("K \n\nV \n\n")) // 8 structural bytes per key/value pair
	svnDateFormatLen      = len("2006-01-02T15:04:05.000000Z")
	svnDatePairBytes      = hashPairFixedOverhead + 1 + int64(len(svnprops.Date)) + 2 + int64(svnDateFormatLen)
)

// maxPostCommitPropsBytes bounds both the immediate .txn/props file and the
// published revision-properties file after writeRevision stamps svn:date.
func maxPostCommitPropsBytes(properties svn.Props) int64 {
	raw := serializedPropsBytes(properties)
	if raw == math.MaxInt64 {
		return math.MaxInt64
	}
	if string(properties["svn:client-date"]) == "1" {
		return raw
	}
	dateVal, hasDate := properties[svnprops.Date]
	var curDateBytes int64
	if hasDate {
		curDateBytes = hashPairFixedOverhead + 1 + int64(len(svnprops.Date)) + decimalDigits(len(dateVal)) + int64(len(dateVal))
	}
	if curDateBytes >= svnDatePairBytes {
		return raw
	}
	extra := svnDatePairBytes - curDateBytes
	if raw > math.MaxInt64-extra {
		return math.MaxInt64
	}
	return raw + extra
}

func serializedPropsBytes(properties svn.Props) int64 {
	total := int64(len("END\n"))
	for k, v := range properties {
		// "K <digits>\n<k>\nV <digits>\n<v>\n"
		entry := hashPairFixedOverhead + decimalDigits(len(k)) + int64(len(k)) + decimalDigits(len(v)) + int64(len(v))
		if total > math.MaxInt64-entry {
			return math.MaxInt64
		}
		total += entry
	}
	return total
}

func decimalDigits(n int) int64 {
	var digits int64 = 1
	for n >= 10 {
		n /= 10
		digits++
	}
	return digits
}

// Abort discards the transaction and removes its on-disk state.
func (transaction *Transaction) Abort(ctx context.Context) error {
	if transaction == nil || transaction.filesystem == nil {
		return nil
	}
	defer func() { _ = transaction.filesystem.releaseIdleRepCache() }()
	if err := transaction.withLock(withoutCancel(ctx), transaction.removeData); err != nil {
		return err
	}
	return transaction.finishRemoval()
}

func (transaction *Transaction) createDirectory(ctx context.Context) error {
	if transaction.filesystem.format.Number >= legacyTxnFormatCutoff {
		if err := os.Mkdir(transaction.directory(), txnDirMode); err != nil {
			return fmt.Errorf("create txn directory: %w", err)
		}
		return nil
	}
	// transaction.c:1093: mkdir reserves a decimal suffix, not a base-36 sequence.
	basePrefix := strconv.FormatInt(int64(transaction.base), 10) + "-"
	for i := 1; i <= maxLegacyTxnSuffix; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		transaction.name = basePrefix + strconv.Itoa(i)
		err := os.Mkdir(transaction.directory(), txnDirMode)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("create legacy txn directory: %w", err)
		}
		return nil
	}
	return svn.ErrIOUniqueNamesExhausted
}

func (transaction *Transaction) create(ctx context.Context) error {
	revisionRoot, err := transaction.filesystem.revisionRoot(ctx, transaction.base)
	if err != nil {
		return err
	}
	node := newTxnNode(revisionRoot, "/", revisionRoot.root)
	transaction.root = &TxnRoot{transaction: transaction, node: node}
	transaction.changes = make(map[string]fsapi.PathChange)
	if dirErr := transaction.createDirectory(ctx); dirErr != nil {
		return dirErr
	}
	properties := svn.Props{svnprops.Date: []byte(svn.FormatDate(time.Now().UTC()))}
	propBuf := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(propBuf)
	if propErr := hashfile.Write(propBuf, properties); propErr != nil {
		_ = transaction.remove()
		return propErr
	}
	if propErr := os.WriteFile(transaction.path("props"), propBuf.Bytes(), txnFileMode); propErr != nil {
		_ = transaction.remove()
		return fmt.Errorf("write initial txn props: %w", propErr)
	}
	if initErr := transaction.writeInitialFiles(node); initErr != nil {
		_ = transaction.remove()
		return initErr
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return errors.Join(ctxErr, transaction.remove())
	}
	return nil
}

func (transaction *Transaction) writeInitialFiles(node *txnNode) error {
	initialFiles := [...]struct {
		name string
		data []byte
	}{
		{"node.0.0", transaction.nodeRecord(node, node.baseNode.Text, node.baseNode.Properties)},
		{"changes", nil},
		{"next-ids", []byte("0 0\n\x00")},
	}
	for _, f := range initialFiles {
		if err := os.WriteFile(transaction.path(f.name), f.data, txnFileMode); err != nil {
			return fmt.Errorf("write txn %s: %w", f.name, err)
		}
	}
	if transaction.filesystem.format.Number < legacyTxnFormatCutoff {
		info, err := os.Stat(transaction.path("changes"))
		if err != nil {
			return fmt.Errorf("stat legacy txn changes: %w", err)
		}
		transaction.legacyChanges = info
	}
	protorev := transaction.protorevPath()
	if err := os.WriteFile(protorev, nil, txnFileMode); err != nil {
		return fmt.Errorf("create protorev: %w", err)
	}
	if err := os.WriteFile(protorev+"-lock", nil, txnFileMode); err != nil {
		return fmt.Errorf("create protorev lock: %w", err)
	}
	return nil
}

func (transaction *Transaction) withLock(ctx context.Context, action func() error) error {
	transaction.mu.Lock()
	defer transaction.mu.Unlock()
	// transaction.c:303-353: fail rather than wait for another writer.
	return transaction.filesystem.withRepoLock(ctx, transaction.protoRelative()+"-lock", true, func() error {
		if transaction.legacyChanges != nil {
			if _, err := transaction.statChanges(); err != nil {
				return err
			}
		}
		return action()
	})
}

func (transaction *Transaction) remove() error {
	if transaction.filesystem.format.Number >= legacyTxnFormatCutoff {
		if err := transaction.removeData(); err != nil {
			return err
		}
	}
	return transaction.finishRemoval()
}

func (transaction *Transaction) finishRemoval() error {
	if transaction.filesystem.format.Number < legacyTxnFormatCutoff {
		if err := os.RemoveAll(transaction.directory()); err != nil {
			return fmt.Errorf("remove legacy txn directory: %w", err)
		}
		return nil
	}
	return removeIfExists(transaction.protorevPath() + "-lock")
}

func (transaction *Transaction) closeTxnFiles() {
	for _, fp := range []**os.File{&transaction.changesFile, &transaction.l2pFile, &transaction.p2lFile, &transaction.itemIdxFile} {
		if *fp != nil {
			_ = (*fp).Close()
			*fp = nil
		}
	}
}

func (transaction *Transaction) removeData() error {
	transaction.closeTxnFiles()
	// A failed edit may abandon a window handler without calling Close.
	for base := range transaction.deltaBases {
		_ = base.Close()
	}
	transaction.deltaBases = nil
	if transaction.filesystem.format.Number < legacyTxnFormatCutoff {
		// Invalidate under lock; Windows needs rev-lock closed before removing the directory.
		if err := os.Remove(transaction.path("changes")); err != nil {
			return fmt.Errorf("remove legacy txn changes: %w", err)
		}
		return nil
	}
	var result error
	for _, name := range []string{transaction.directory(), transaction.protorevPath()} {
		if err := os.RemoveAll(name); err != nil && !errors.Is(err, os.ErrNotExist) && result == nil {
			result = fmt.Errorf("remove txn artifact %s: %w", name, err)
		}
	}
	return result
}

func removeIfExists(name string) error {
	err := os.Remove(name)
	if err != nil && runtime.GOOS == "windows" && !errors.Is(err, os.ErrNotExist) {
		_ = os.Chmod(name, txnTempFileMode)
		err = os.Remove(name)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("remove %s: %w", name, err)
	}
	return nil
}

func (transaction *Transaction) txnRelative() string {
	return filepath.Join("transactions", transaction.name+".txn")
}

func (transaction *Transaction) txnFileRelative(name string) string {
	return filepath.Join(transaction.txnRelative(), name)
}

func (transaction *Transaction) directory() string {
	return filepath.Join(transaction.filesystem.path, "db", transaction.txnRelative())
}

func (transaction *Transaction) path(name string) string {
	return filepath.Join(transaction.filesystem.path, "db", transaction.txnFileRelative(name))
}

func (transaction *Transaction) protorevPath() string {
	return filepath.Join(transaction.filesystem.path, "db", transaction.protoRelative())
}

func (transaction *Transaction) protoRelative() string {
	if transaction.filesystem.format.Number < legacyTxnFormatCutoff {
		return filepath.Join("transactions", transaction.name+".txn", "rev")
	}
	return filepath.Join("txn-protorevs", transaction.name+".rev")
}

func writeHashAtomic(name string, properties svn.Props) error {
	data := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(data)
	if err := hashfile.Write(data, properties); err != nil {
		return fmt.Errorf("encode hashfile %s: %w", name, err)
	}
	return writeFileAtomic(name, data.Bytes(), txnHashFileMode)
}

func writeFileAtomic(name string, data []byte, mode os.FileMode) error {
	if err := replaceFileAtomicWith(name, data, mode, nil); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(name))
}

func openAtomicTempFile(dir string, mode os.FileMode) (*os.File, string, error) {
	prefix := filepath.Join(dir, ".tmp-")
	var suffix [16]byte
	for range maxTxnTempRetries {
		tmpName := prefix + string(strconv.AppendUint(suffix[:0], txnHashTmpSeq.Add(1), txnSequenceBase))
		f, err := os.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode) //nolint:gosec // atomic temp file in repository dir
		if err == nil {
			return f, tmpName, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, tmpName, fmt.Errorf("create temp file %s: %w", tmpName, err)
		}
	}
	tmpName := prefix + randomUUID()
	f, err := os.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode) //nolint:gosec // atomic temp file in repository dir
	if err != nil {
		return nil, tmpName, fmt.Errorf("create temp file %s: %w", tmpName, err)
	}
	return f, tmpName, nil
}

func replaceFileAtomicWith(name string, data []byte, mode os.FileMode, hooks commitIO) error {
	syncFn := syncFile
	renameFn := svnio.Rename
	if hooks != nil {
		syncFn = hooks.SyncFile
		renameFn = hooks.Rename
	}
	dir := filepath.Dir(name)
	info, err := os.Stat(name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat %s: %w", name, err)
	}
	if info != nil {
		mode = txnTempFileMode
	}
	temporary, temporaryName, err := openAtomicTempFile(dir, mode)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(temporaryName)
		}
	}()
	_, err = temporary.Write(data)
	if err == nil && info != nil {
		err = temporary.Chmod(info.Mode().Perm())
	}
	if err == nil {
		err = syncFn(temporary)
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write temp file %s: %w", temporaryName, err)
	}
	if err := renameFn(temporaryName, name); err != nil {
		return fmt.Errorf("replace %s: %w", name, err)
	}
	cleanup = false
	return nil
}

func syncDirectory(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	parent, err := os.Open(dir) //nolint:gosec // repository directory fsync
	if err != nil {
		return fmt.Errorf("open directory %s: %w", dir, err)
	}
	defer func() { _ = parent.Close() }()
	return syncFile(parent)
}
