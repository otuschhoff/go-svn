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

	batchReps     bool // OpenTxn may serve just one DAV request, unlike BeginTxn.
	deltaHandlers map[*txnWindowHandler]struct{}
	changesFile   *os.File // Cached unbuffered txn handles on POSIX (closed on Commit/Abort).
	l2pFile       *os.File
	p2lFile       *os.File
	itemIdxFile   *os.File

	legacyIDs     map[string]string
	legacyChanges os.FileInfo // Pre-1.5 transaction names can be reused.

	syncCurrentDir func(string) error // test override for the sync after renaming current
	io             commitIO           // optional test fault-injection hook for Sync/Rename
	maxTxnProps    int64              // optional test override for maxLooseRevpropBytes on .txn/props
	maxNodeProps   int64              // optional test override for maxNodePropsBytes on node.<id>.props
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

func (filesystem *FS) openDBRoot() (*os.Root, error) {
	dbRoot, err := os.OpenRoot(filepath.Join(filesystem.path, "db"))
	if err != nil {
		return nil, fmt.Errorf("open repository db root: %w", err)
	}
	return dbRoot, nil
}

func openDBRootFileOnce(filesystem *FS, rel string, flag int, retries int) (*os.File, os.FileInfo, bool, error) {
	dbRoot, err := filesystem.openDBRoot()
	if err != nil {
		return nil, nil, false, err
	}
	defer func() { _ = dbRoot.Close() }()
	lstatInfo, stErr := dbRoot.Lstat(rel)
	if stErr != nil {
		if shouldRetryConfinedOpen(stErr, retries) {
			return nil, nil, true, nil
		}
		return nil, nil, false, fmt.Errorf("open %q in repository db: %w", rel, stErr)
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return nil, nil, false, errNotRegularMetadataFile
	}
	accessMode := flag & (os.O_RDONLY | os.O_WRONLY | os.O_RDWR | os.O_APPEND)
	f, openErr := openNoFollowInRoot(dbRoot, rel, accessMode)
	if openErr != nil {
		if errors.Is(openErr, svn.ErrFSCorrupt) {
			return nil, nil, false, errNotRegularMetadataFile
		}
		if shouldRetryConfinedOpen(openErr, retries) {
			return nil, nil, true, nil
		}
		return nil, nil, false, fmt.Errorf("open %q in repository db: %w", rel, openErr)
	}
	info, statErr := statRegularMetadataHandle(f)
	if statErr != nil {
		return nil, nil, false, statErr
	}
	if !os.SameFile(lstatInfo, info) {
		_ = f.Close()
		return nil, nil, false, errNotRegularMetadataFile
	}
	return f, info, false, nil
}

func openDBRootFileNonBlock(filesystem *FS, rel string, flag int) (*os.File, os.FileInfo, error) {
	return openDBRootFileWithRetry(nil, nil, filesystem, rel, flag)
}

func openDBRootFileWithRetry(done <-chan struct{}, ctxErr func() error, filesystem *FS, rel string, flag int) (*os.File, os.FileInfo, error) {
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
				return nil, nil, cErr
			}
		}
		f, info, retry, err := openDBRootFileOnce(filesystem, rel, flag, retries)
		if !retry {
			return f, info, err
		}
		if sleepErr := sleepMetadataRetry(done, ctxErr, &timer, &delay); sleepErr != nil {
			return nil, nil, sleepErr
		}
	}
}

func (filesystem *FS) readDBSmallMetadata(done <-chan struct{}, ctxErr func() error, rel string) ([]byte, error) {
	f, info, err := openDBRootFileWithRetry(done, ctxErr, filesystem, rel, os.O_RDONLY)
	if err != nil {
		if errors.Is(err, errNotRegularMetadataFile) {
			return nil, svn.NewError(svn.ErrFSCorrupt, rel+" is not a regular file")
		}
		return nil, err
	}
	if info.Size() > maxSmallMetadataBytes {
		_ = f.Close()
		return nil, svn.NewError(svn.ErrFSCorrupt, rel+" exceeds maximum size")
	}
	data, readErr := io.ReadAll(io.LimitReader(f, maxSmallMetadataBytes+1))
	closeErr := f.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read %s: %w", rel, readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close %s: %w", rel, closeErr)
	}
	if int64(len(data)) > maxSmallMetadataBytes {
		return nil, svn.NewError(svn.ErrFSCorrupt, rel+" exceeds maximum size")
	}
	return data, nil
}

func (filesystem *FS) beginSequencedTxn(ctx context.Context, base svn.Revnum) (*Transaction, error) {
	var transaction *Transaction
	err := filesystem.withDBLock(ctx, "txn-current-lock", func() error {
		data, readErr := filesystem.readDBSmallMetadata(ctx.Done(), ctx.Err, "txn-current")
		if readErr != nil {
			if errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) || errors.Is(readErr, svn.ErrFSCorrupt) {
				return readErr
			}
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
		if writeErr := filesystem.writeDBFileAtomic("txn-current", nextSeq, txnFileMode); writeErr != nil {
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

func (transaction *Transaction) nodePropsByteLimit() int64 {
	if transaction.maxNodeProps > 0 {
		return transaction.maxNodeProps
	}
	return maxNodePropsBytes
}

func (transaction *Transaction) readPropertiesUnlocked(ctx context.Context) (svn.Props, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	limit := transaction.propsByteLimit()
	file, info, err := openDBRootFileWithRetry(ctx.Done(), ctx.Err, transaction.filesystem, transaction.txnFileRelative("props"), os.O_RDONLY)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		if errors.Is(err, errNotRegularMetadataFile) {
			return nil, svn.NewError(svn.ErrFSCorrupt, "txn props is not a regular file")
		}
		return nil, fmt.Errorf("open txn props: %w", err)
	}
	defer func() { _ = file.Close() }()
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
		return transaction.writeTxnHashInDB(transaction.txnFileRelative("props"), properties)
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
	return serializedPropsBytesAfterEdit(properties, "", nil)
}

func serializedPropsBytesAfterEdit(properties svn.Props, name string, value []byte) int64 {
	total := int64(len("END\n"))
	for k, v := range properties {
		if name != "" && k == name {
			continue
		}
		// "K <digits>\n<k>\nV <digits>\n<v>\n"
		entry := hashPairFixedOverhead + decimalDigits(len(k)) + int64(len(k)) + decimalDigits(len(v)) + int64(len(v))
		if total > math.MaxInt64-entry {
			return math.MaxInt64
		}
		total += entry
	}
	if name != "" && value != nil {
		entry := hashPairFixedOverhead + decimalDigits(len(name)) + int64(len(name)) + decimalDigits(len(value)) + int64(len(value))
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
	dbRoot, err := transaction.filesystem.openDBRoot()
	if err != nil {
		return err
	}
	defer func() { _ = dbRoot.Close() }()
	return transaction.createDirectoryInRoot(ctx, dbRoot)
}

func (transaction *Transaction) createDirectoryInRoot(ctx context.Context, dbRoot *os.Root) error {
	if transaction.filesystem.format.Number >= legacyTxnFormatCutoff {
		if err := dbRoot.Mkdir(transaction.txnRelative(), txnDirMode); err != nil {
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
		err := dbRoot.Mkdir(transaction.txnRelative(), txnDirMode)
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
	dbRoot, err := transaction.filesystem.openDBRoot()
	if err != nil {
		return err
	}
	defer func() { _ = dbRoot.Close() }()
	node := newTxnNode(revisionRoot, "/", revisionRoot.root)
	transaction.root = &TxnRoot{transaction: transaction, node: node}
	transaction.changes = make(map[string]fsapi.PathChange)
	if dirErr := transaction.createDirectoryInRoot(ctx, dbRoot); dirErr != nil {
		return dirErr
	}
	properties := svn.Props{svnprops.Date: []byte(svn.FormatDate(time.Now().UTC()))}
	propBuf := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(propBuf)
	if propErr := hashfile.Write(propBuf, properties); propErr != nil {
		_ = transaction.removeInRoot(dbRoot)
		return propErr
	}
	if propErr := writeNewFileInDBRoot(dbRoot, transaction.txnFileRelative("props"), propBuf.Bytes()); propErr != nil {
		_ = transaction.removeInRoot(dbRoot)
		return fmt.Errorf("write initial txn props: %w", propErr)
	}
	if initErr := transaction.writeInitialFiles(dbRoot, node); initErr != nil {
		_ = transaction.removeInRoot(dbRoot)
		return initErr
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return errors.Join(ctxErr, transaction.removeInRoot(dbRoot))
	}
	return nil
}

func writeNewFileInDBRoot(dbRoot *os.Root, rel string, data []byte) error {
	f, err := dbRoot.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL|openRevFileFlags, txnFileMode)
	if err != nil {
		return err //nolint:wrapcheck // callers wrap with file role context
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		_ = dbRoot.Remove(rel)
		return writeErr //nolint:wrapcheck // callers wrap with file role context
	}
	return closeErr //nolint:wrapcheck // callers wrap with file role context
}

func (transaction *Transaction) writeInitialFiles(dbRoot *os.Root, node *txnNode) error {
	initialFiles := [...]struct {
		name string
		data []byte
	}{
		{"node.0.0", transaction.nodeRecord(node, node.baseNode.Text, node.baseNode.Properties)},
		{"changes", nil},
		{"next-ids", []byte("0 0\n\x00")},
	}
	for _, f := range initialFiles {
		if err := writeNewFileInDBRoot(dbRoot, transaction.txnFileRelative(f.name), f.data); err != nil {
			return fmt.Errorf("write txn %s: %w", f.name, err)
		}
	}
	if transaction.filesystem.format.Number < legacyTxnFormatCutoff {
		info, err := dbRoot.Stat(transaction.txnFileRelative("changes"))
		if err != nil {
			return fmt.Errorf("stat legacy txn changes: %w", err)
		}
		transaction.legacyChanges = info
	}
	protoRel := transaction.protoRelative()
	if err := writeNewFileInDBRoot(dbRoot, protoRel, nil); err != nil {
		return fmt.Errorf("create protorev: %w", err)
	}
	if err := writeNewFileInDBRoot(dbRoot, protoRel+"-lock", nil); err != nil {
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
	dbRoot, err := transaction.filesystem.openDBRoot()
	if err != nil {
		return err
	}
	defer func() { _ = dbRoot.Close() }()
	return transaction.removeInRoot(dbRoot)
}

func (transaction *Transaction) removeInRoot(dbRoot *os.Root) error {
	if transaction.filesystem.format.Number >= legacyTxnFormatCutoff {
		if err := transaction.removeDataInRoot(dbRoot); err != nil {
			return err
		}
	}
	return transaction.finishRemovalInRoot(dbRoot)
}

func (transaction *Transaction) finishRemoval() error {
	dbRoot, err := transaction.filesystem.openDBRoot()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = dbRoot.Close() }()
	return transaction.finishRemovalInRoot(dbRoot)
}

func (transaction *Transaction) finishRemovalInRoot(dbRoot *os.Root) error {
	if transaction.filesystem.format.Number < legacyTxnFormatCutoff {
		if err := dbRoot.RemoveAll(transaction.txnRelative()); err != nil {
			return fmt.Errorf("remove legacy txn directory: %w", err)
		}
		return nil
	}
	return removeInDBRootIfExists(dbRoot, transaction.protoRelative()+"-lock")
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
	dbRoot, err := transaction.filesystem.openDBRoot()
	if errors.Is(err, os.ErrNotExist) {
		transaction.closeTxnFiles()
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = dbRoot.Close() }()
	return transaction.removeDataInRoot(dbRoot)
}

func (transaction *Transaction) removeDataInRoot(dbRoot *os.Root) error {
	transaction.closeTxnFiles()
	// A failed or aborted edit may abandon a window handler without calling Close;
	// removeDataInRoot runs under transaction.mu, matching txnWindowHandler.Window/Close.
	for h := range transaction.deltaHandlers {
		delete(transaction.deltaHandlers, h)
		_ = h.removeFiles(nil)
	}
	transaction.deltaHandlers = nil
	if transaction.filesystem.format.Number < legacyTxnFormatCutoff {
		// Invalidate under lock; Windows needs rev-lock closed before removing the directory.
		if err := dbRoot.Remove(transaction.txnFileRelative("changes")); err != nil {
			return fmt.Errorf("remove legacy txn changes: %w", err)
		}
		return nil
	}
	var result error
	for _, rel := range []string{transaction.txnRelative(), transaction.protoRelative()} {
		if err := dbRoot.RemoveAll(rel); err != nil && !errors.Is(err, os.ErrNotExist) && result == nil {
			result = fmt.Errorf("remove txn artifact %s: %w", rel, err)
		}
	}
	return result
}

func removeInDBRootIfExists(dbRoot *os.Root, rel string) error {
	origInfo, stErr := dbRoot.Lstat(rel)
	if errors.Is(stErr, os.ErrNotExist) {
		return nil
	}
	if stErr != nil {
		return fmt.Errorf("stat %s: %w", rel, stErr)
	}
	err := dbRoot.Remove(rel)
	if err != nil && runtime.GOOS == "windows" && !errors.Is(err, os.ErrNotExist) &&
		origInfo.Mode()&os.ModeSymlink == 0 && origInfo.Mode().IsRegular() && origInfo.Mode().Perm()&0o200 == 0 {
		if _, attrErr := setWindowsReadOnlyInRoot(dbRoot, rel, origInfo, false); attrErr == nil {
			err = dbRoot.Remove(rel)
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("remove %s: %w", rel, err)
	}
	return nil
}

func removeIfExists(name string) error {
	dir := filepath.Dir(name)
	dirRoot, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open directory root %s: %w", dir, err)
	}
	defer func() { _ = dirRoot.Close() }()
	return removeInDBRootIfExists(dirRoot, filepath.Base(name))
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

func replaceFileAtomicWith(name string, data []byte, mode os.FileMode, hooks commitIO) error {
	dir := filepath.Dir(name)
	dirRoot, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open directory root %s: %w", dir, err)
	}
	defer func() { _ = dirRoot.Close() }()
	return replaceInRootAtomicWith(dirRoot, dir, filepath.Base(name), data, mode, hooks)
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

func openTempInDBRoot(dbRoot *os.Root, relDir string, mode os.FileMode) (*os.File, string, error) {
	prefix := ".tmp-"
	if relDir != "." && relDir != "" {
		prefix = filepath.Join(relDir, ".tmp-")
	}
	var suffix [16]byte
	for range maxTxnTempRetries {
		tmpRel := prefix + string(strconv.AppendUint(suffix[:0], txnHashTmpSeq.Add(1), txnSequenceBase))
		f, err := dbRoot.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err == nil {
			return f, tmpRel, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, tmpRel, fmt.Errorf("create temp file %s: %w", tmpRel, err)
		}
	}
	tmpRel := prefix + randomUUID()
	f, err := dbRoot.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return nil, tmpRel, fmt.Errorf("create temp file %s: %w", tmpRel, err)
	}
	return f, tmpRel, nil
}

func inspectWindowsRenameDstInRoot(dbRoot *os.Root, dstRel string) (os.FileInfo, error) {
	if runtime.GOOS != "windows" {
		return nil, nil
	}
	dstInfo, stErr := dbRoot.Lstat(dstRel)
	if errors.Is(stErr, os.ErrNotExist) {
		return nil, nil
	}
	if stErr != nil {
		return nil, fmt.Errorf("stat %s: %w", dstRel, stErr)
	}
	if dstInfo.Mode()&os.ModeSymlink != 0 || !dstInfo.Mode().IsRegular() {
		return nil, svn.NewError(svn.ErrFSCorrupt, dstRel+" is not a regular file")
	}
	return dstInfo, nil
}

func renameInDBRootRetry(dbRoot *os.Root, srcRel, dstRel string) error {
	dstInfo, prepErr := inspectWindowsRenameDstInRoot(dbRoot, dstRel)
	if prepErr != nil {
		return prepErr
	}
	clearedRO := false
	delay := time.Millisecond
	for retries := 0; ; retries++ {
		err := dbRoot.Rename(srcRel, dstRel)
		if err != nil && dstInfo != nil && dstInfo.Mode().Perm()&0o200 == 0 && !clearedRO {
			changed, attrErr := setWindowsReadOnlyInRoot(dbRoot, dstRel, dstInfo, false)
			if attrErr != nil {
				return attrErr
			}
			if changed {
				clearedRO = true
				err = dbRoot.Rename(srcRel, dstRel)
			}
		}
		if err == nil {
			return nil
		}
		if !shouldRetryConfinedOpen(err, retries) {
			if clearedRO {
				_, _ = setWindowsReadOnlyInRoot(dbRoot, dstRel, dstInfo, true)
			}
			return fmt.Errorf("replace %s: %w", dstRel, err)
		}
		time.Sleep(delay)
		delay = min(2*delay, winMetadataMaxDelay)
	}
}

func syncDirInDBRoot(dbRoot *os.Root, relDir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	dirFile, err := dbRoot.OpenFile(relDir, os.O_RDONLY|openRevFileFlags, 0)
	if err != nil {
		return fmt.Errorf("open directory %s for sync: %w", relDir, err)
	}
	info, statErr := dirFile.Stat()
	if statErr != nil {
		_ = dirFile.Close()
		return fmt.Errorf("stat directory %s for sync: %w", relDir, statErr)
	}
	if !info.IsDir() {
		_ = dirFile.Close()
		return svn.NewError(svn.ErrFSCorrupt, relDir+" is not a directory")
	}
	syncErr := syncFile(dirFile)
	closeErr := dirFile.Close()
	return errors.Join(syncErr, closeErr)
}

func stageDBTemp(tmp *os.File, tmpRel string, data []byte, dstInfo os.FileInfo, syncFn func(*os.File) error) (os.FileInfo, error) {
	tmpInfo, err := tmp.Stat()
	if err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil && dstInfo != nil {
		err = tmp.Chmod(dstInfo.Mode().Perm())
	}
	if err == nil {
		err = syncFn(tmp)
	}
	if err != nil {
		_ = tmp.Close()
		return tmpInfo, fmt.Errorf("write temp file %s: %w", tmpRel, err)
	}
	return tmpInfo, nil
}

func openPinHandleInRoot(root *os.Root, rel string, expectedInfo os.FileInfo, corruptMsg string) (*os.File, error) {
	pin, err := openNoFollowInRoot(root, rel, os.O_RDONLY)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, svn.ErrFSCorrupt) {
			return nil, svn.NewError(svn.ErrFSCorrupt, corruptMsg)
		}
		return nil, fmt.Errorf("pin %s: %w", rel, err)
	}
	pinInfo, statErr := pin.Stat()
	if statErr != nil || !pinInfo.Mode().IsRegular() || !os.SameFile(expectedInfo, pinInfo) {
		_ = pin.Close()
		return nil, svn.NewError(svn.ErrFSCorrupt, corruptMsg)
	}
	return pin, nil
}

func preparePinnedForRename(root *os.Root, rel string, stagedFile *os.File, origInfo os.FileInfo, corruptMsg string) (*os.File, error) {
	if runtime.GOOS != "windows" {
		return stagedFile, nil
	}
	pin, err := openPinHandleInRoot(root, rel, origInfo, corruptMsg)
	if err != nil {
		_ = stagedFile.Close()
		return nil, err
	}
	if closeErr := stagedFile.Close(); closeErr != nil {
		_ = pin.Close()
		return nil, fmt.Errorf("close %s: %w", rel, closeErr)
	}
	return pin, nil
}

func verifyStagedEntryInRoot(root *os.Root, rel string, origInfo os.FileInfo, corruptMsg string) error {
	curInfo, err := root.Lstat(rel)
	if err != nil {
		return fmt.Errorf("stat %s: %w", rel, err)
	}
	if curInfo.Mode()&os.ModeSymlink != 0 || !curInfo.Mode().IsRegular() || !os.SameFile(origInfo, curInfo) {
		return svn.NewError(svn.ErrFSCorrupt, corruptMsg)
	}
	return nil
}

func cleanupVerifiedTempInRoot(root *os.Root, tmpRel string, origInfo os.FileInfo) error {
	curInfo, err := root.Lstat(tmpRel)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat temp %s: %w", tmpRel, err)
	}
	if curInfo.Mode()&os.ModeSymlink != 0 {
		if rmErr := root.Remove(tmpRel); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return fmt.Errorf("remove temp symlink %s: %w", tmpRel, rmErr)
		}
		return nil
	}
	if origInfo == nil || !curInfo.Mode().IsRegular() || !os.SameFile(origInfo, curInfo) {
		return nil
	}
	rmErr := root.Remove(tmpRel)
	if rmErr != nil && runtime.GOOS == "windows" && !errors.Is(rmErr, os.ErrNotExist) && curInfo.Mode().Perm()&0o200 == 0 {
		if _, attrErr := setWindowsReadOnlyInRoot(root, tmpRel, origInfo, false); attrErr == nil {
			rmErr = root.Remove(tmpRel)
		}
	}
	if errors.Is(rmErr, os.ErrNotExist) {
		return nil
	}
	if rmErr != nil {
		return fmt.Errorf("remove temp %s: %w", tmpRel, rmErr)
	}
	return nil
}

func cleanupStagedTempInRoot(root *os.Root, tmpRel string, origInfo os.FileInfo) {
	_ = cleanupVerifiedTempInRoot(root, tmpRel, origInfo)
}

const maxStagedBackupBytes = 256 << 20

// destBackup holds a pre-publication backup of dstInfo in memory / open kernel
// descriptor (without creating a .bak-* directory entry on disk before Rename),
// eliminating post-publication disk-cleanup failure modes after destination
// replacement has already succeeded.
type destBackup struct {
	hasPrev   bool
	perm      os.FileMode
	prevPin   *os.File // open O_RDONLY handle on POSIX keeping original inode/contents alive
	prevBytes []byte   // handle-verified snapshot on Windows (closed before Rename so MoveFileExW never blocks)
}

func (b *destBackup) close() {
	if b.prevPin != nil {
		_ = b.prevPin.Close()
		b.prevPin = nil
	}
	b.prevBytes = nil
}

func prepareDestinationBackupInRoot(root *os.Root, rel string, dstInfo os.FileInfo, corruptMsg string) (destBackup, error) {
	if dstInfo == nil {
		return destBackup{}, nil
	}
	src, err := openPinHandleInRoot(root, rel, dstInfo, corruptMsg)
	if err != nil {
		return destBackup{}, err
	}
	if runtime.GOOS != "windows" {
		return destBackup{hasPrev: true, perm: dstInfo.Mode().Perm(), prevPin: src}, nil
	}
	data, readErr := io.ReadAll(io.LimitReader(src, maxStagedBackupBytes+1))
	closeErr := src.Close()
	if readErr != nil {
		return destBackup{}, fmt.Errorf("read %s for backup: %w", rel, readErr)
	}
	if closeErr != nil {
		return destBackup{}, fmt.Errorf("close %s backup source: %w", rel, closeErr)
	}
	if int64(len(data)) > maxStagedBackupBytes {
		return destBackup{}, svn.NewError(svn.ErrFSCorrupt, rel+" exceeds maximum backup size")
	}
	return destBackup{hasPrev: true, perm: dstInfo.Mode().Perm(), prevBytes: data}, nil
}

func restorePinnedBackupInRoot(root *os.Root, rel string, bak *destBackup, prevInfo os.FileInfo, corruptMsg string) error {
	defer bak.close()
	if !bak.hasPrev || prevInfo == nil {
		return removeSubstitutedWhenNoPrevInRoot(root, rel)
	}
	if bak.prevPin != nil {
		if curInfo, err := root.Lstat(rel); err == nil && curInfo.Mode()&os.ModeSymlink == 0 && curInfo.Mode().IsRegular() && os.SameFile(prevInfo, curInfo) {
			return nil
		}
	}
	return stageAndRestoreBackupInRoot(root, rel, bak, corruptMsg)
}

func removeSubstitutedWhenNoPrevInRoot(root *os.Root, rel string) error {
	curInfo, err := root.Lstat(rel)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s during rollback: %w", rel, err)
	}
	if curInfo.Mode()&os.ModeSymlink != 0 {
		if rmErr := root.Remove(rel); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return fmt.Errorf("remove substituted %s: %w", rel, rmErr)
		}
		return nil
	}
	return removeInDBRootIfExists(root, rel)
}

func stageRecoveryTemp(recFile *os.File, bak *destBackup) (os.FileInfo, error) {
	recInfo, err := recFile.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat recovery temp: %w", err)
	}
	if bak.prevPin != nil {
		if _, err = bak.prevPin.Seek(0, io.SeekStart); err == nil {
			_, err = io.Copy(recFile, bak.prevPin)
		}
	} else {
		_, err = recFile.Write(bak.prevBytes)
	}
	if err == nil {
		err = recFile.Chmod(bak.perm)
	}
	if err == nil {
		err = syncFile(recFile)
	}
	return recInfo, err
}

func stageAndRestoreBackupInRoot(root *os.Root, rel string, bak *destBackup, corruptMsg string) error {
	recFile, recRel, err := openTempInDBRoot(root, filepath.Dir(rel), txnTempFileMode)
	if err != nil {
		return err
	}
	recInfo, stageErr := stageRecoveryTemp(recFile, bak)
	if stageErr != nil {
		_ = recFile.Close()
		_ = cleanupVerifiedTempInRoot(root, recRel, recInfo)
		return fmt.Errorf("stage recovery backup %s: %w", recRel, stageErr)
	}
	recPin, pinErr := preparePinnedForRename(root, recRel, recFile, recInfo, corruptMsg)
	if pinErr != nil {
		_ = cleanupVerifiedTempInRoot(root, recRel, recInfo)
		return pinErr
	}
	defer func() {
		if recPin != nil {
			_ = recPin.Close()
		}
	}()
	if err = verifyStagedEntryInRoot(root, recRel, recInfo, corruptMsg); err != nil {
		return err
	}
	renameErr := renameInDBRootRetry(root, recRel, rel)
	if renameErr != nil {
		if curInfo, stErr := root.Lstat(rel); stErr == nil && curInfo.Mode()&os.ModeSymlink != 0 {
			_ = root.Remove(rel)
			renameErr = renameInDBRootRetry(root, recRel, rel)
		}
	}
	if renameErr != nil {
		// Leave recRel on disk as the only verified recoverable copy of the destination.
		return fmt.Errorf("restore backup %s to %s: %w", recRel, rel, renameErr)
	}
	if err = verifyStagedEntryInRoot(root, rel, recInfo, corruptMsg); err != nil {
		return err
	}
	closeErr := recPin.Close()
	recPin = nil
	if closeErr != nil {
		return fmt.Errorf("close restored backup %s: %w", rel, closeErr)
	}
	return nil
}

func renameStagedInRoot(root *os.Root, rootPath, tmpRel, rel string, hooks commitIO) error {
	if hooks != nil {
		if err := hooks.Rename(filepath.Join(rootPath, tmpRel), filepath.Join(rootPath, rel)); err != nil {
			return fmt.Errorf("replace %s: %w", rel, err)
		}
		return nil
	}
	return renameInDBRootRetry(root, tmpRel, rel)
}

func publishPinnedInRoot(
	root *os.Root,
	rootPath, tmpRel, rel string,
	stagedFile *os.File,
	tmpInfo, dstInfo os.FileInfo,
	hooks commitIO,
	corruptMsg string,
) error {
	pin, err := preparePinnedForRename(root, tmpRel, stagedFile, tmpInfo, corruptMsg)
	if err != nil {
		cleanupStagedTempInRoot(root, tmpRel, tmpInfo)
		return err
	}
	if err = verifyStagedEntryInRoot(root, tmpRel, tmpInfo, corruptMsg); err != nil {
		_ = pin.Close()
		cleanupStagedTempInRoot(root, tmpRel, tmpInfo)
		return err
	}
	bak, err := prepareDestinationBackupInRoot(root, rel, dstInfo, corruptMsg)
	if err != nil {
		_ = pin.Close()
		cleanupStagedTempInRoot(root, tmpRel, tmpInfo)
		return err
	}
	if err = renameStagedInRoot(root, rootPath, tmpRel, rel, hooks); err != nil {
		_ = pin.Close()
		restoreErr := restorePinnedBackupInRoot(root, rel, &bak, dstInfo, corruptMsg)
		cleanErr := cleanupVerifiedTempInRoot(root, tmpRel, tmpInfo)
		return errors.Join(err, restoreErr, cleanErr)
	}
	if err = verifyStagedEntryInRoot(root, rel, tmpInfo, corruptMsg); err != nil {
		_ = pin.Close()
		restoreErr := restorePinnedBackupInRoot(root, rel, &bak, dstInfo, corruptMsg)
		cleanErr := cleanupVerifiedTempInRoot(root, tmpRel, tmpInfo)
		return errors.Join(err, restoreErr, cleanErr)
	}
	if closeErr := pin.Close(); closeErr != nil {
		restoreErr := restorePinnedBackupInRoot(root, rel, &bak, dstInfo, corruptMsg)
		return errors.Join(fmt.Errorf("close staged %s: %w", rel, closeErr), restoreErr)
	}
	bak.close()
	return nil
}

func replaceInRootAtomicWith(root *os.Root, rootPath, rel string, data []byte, mode os.FileMode, hooks commitIO) error {
	syncFn := syncFile
	if hooks != nil {
		syncFn = hooks.SyncFile
	}
	dstInfo, statErr := root.Lstat(rel)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("stat %s: %w", rel, statErr)
	}
	if dstInfo != nil {
		if !dstInfo.Mode().IsRegular() {
			return svn.NewError(svn.ErrFSCorrupt, rel+" is not a regular file")
		}
		mode = txnTempFileMode
	}
	tmp, tmpRel, err := openTempInDBRoot(root, filepath.Dir(rel), mode)
	if err != nil {
		return err
	}
	tmpInfo, err := stageDBTemp(tmp, tmpRel, data, dstInfo, syncFn)
	if err != nil {
		cleanupStagedTempInRoot(root, tmpRel, tmpInfo)
		return err
	}
	return publishPinnedInRoot(root, rootPath, tmpRel, rel, tmp, tmpInfo, dstInfo, hooks, "staged metadata file changed during publication")
}

func (filesystem *FS) replaceDBFileAtomicWith(rel string, data []byte, mode os.FileMode, hooks commitIO) error {
	dbRoot, err := filesystem.openDBRoot()
	if err != nil {
		return err
	}
	defer func() { _ = dbRoot.Close() }()
	return replaceInRootAtomicWith(dbRoot, filepath.Join(filesystem.path, "db"), rel, data, mode, hooks)
}

func (filesystem *FS) writeDBFileAtomic(rel string, data []byte, mode os.FileMode) error {
	if err := filesystem.replaceDBFileAtomicWith(rel, data, mode, nil); err != nil {
		return err
	}
	dbRoot, err := filesystem.openDBRoot()
	if err != nil {
		return err
	}
	syncErr := syncDirInDBRoot(dbRoot, filepath.Dir(rel))
	_ = dbRoot.Close()
	return syncErr
}
