package fsfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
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
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

const (
	p2lFileRepresentation     = 1
	p2lDirRepresentation      = 2
	p2lFileProperties         = 3
	p2lDirProperties          = 4
	p2lNodeRevision           = 5
	p2lChanges                = 6
	revShardDirPerm           = 0o755
	revpropShardDirPerm       = 0o750
	minMergeinfoFormat        = 3
	maxLogicalFooterLen       = math.MaxUint8
	logicalFooterBufBytes     = 128
	defaultRootNodeID         = "0.0.r0/2"
	indexFooterEstimatedBytes = 256
	maxShiftableP2LItem       = math.MaxInt64 >> p2lItemShift
)

type revisionItem struct {
	number int64
	kind   uint64
	data   []byte
}

type commitNode struct {
	id         ID
	text       *Representation
	properties *Representation
	// Nodes with svn:mergeinfo in this subtree, and whether this node is one of them.
	mergeinfoCount int64
	mergeinfoHere  bool
}

type commitBuilder struct {
	transaction *Transaction
	revision    svn.Revnum
	nextItem    int64
	nodes       map[*txnNode]*commitNode
	items       []revisionItem
	offset      int64
	physical    bool
	startNode   uint64
	startCopy   uint64
	props       map[string]repCandidate
	reps        []*Representation
}

// Commit publishes the transaction as a new revision. A valid revision means
// publication succeeded even if a later sync or cleanup returned an error.
func (transaction *Transaction) Commit(ctx context.Context, lockTokens map[string]string, keepLocks bool) (_ svn.Revnum, resultErr error) {
	if transaction == nil || transaction.filesystem == nil {
		return svn.InvalidRevnum, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	committed := svn.InvalidRevnum
	defer func() {
		var closeErr error
		if committed.IsValid() {
			closeErr = transaction.filesystem.releaseIdleRepCache()
		} else {
			closeErr = transaction.filesystem.closeRepCacheHandle()
		}
		if resultErr == nil {
			resultErr = closeErr
		} else if closeErr != nil {
			resultErr = errors.Join(resultErr, closeErr)
		}
	}()
	if err := ctx.Err(); err != nil {
		return svn.InvalidRevnum, err
	}
	if fs := transaction.filesystem; fs.config.EnableRepSharing {
		if _, err := resolveRepCacheDriver(fs.repCacheDriver); err != nil {
			return svn.InvalidRevnum, err
		}
	}
	err := transaction.withLock(ctx, func() error {
		if err := transaction.checkFresh(); err != nil {
			return err
		}
		var err error
		committed, err = transaction.commitLocked(ctx, lockTokens, keepLocks)
		return err
	})
	if committed.IsValid() {
		if cleanup := transaction.finishRemoval(); err == nil {
			err = cleanup
		}
	}
	return committed, err
}

func (transaction *Transaction) commitLocked(ctx context.Context, lockTokens map[string]string, keepLocks bool) (svn.Revnum, error) {
	transaction.closeTxnFiles()
	committed := svn.InvalidRevnum
	var reps []*Representation
	err := transaction.filesystem.withDBLock(ctx, "write-lock", func() error {
		youngest, startNode, startCopy, err := transaction.filesystem.readCurrent(ctx)
		if err != nil {
			return err
		}
		if !youngest.IsValid() || youngest == math.MaxInt64 {
			return svn.NewError(svn.ErrFSCorrupt, "revision number overflow")
		}
		if youngest != transaction.base {
			if err = transaction.mergeYoungest(ctx, youngest); err != nil {
				return err
			}
		}
		locked, err := transaction.commitLocks(ctx, lockTokens)
		if err != nil {
			return err
		}
		if int64(len(transaction.entries)) > math.MaxInt64-protoFirstDynamicItem {
			return svn.NewError(svn.ErrFSCorrupt, "logical item number overflow")
		}
		builder := &commitBuilder{
			transaction: transaction, revision: youngest + 1, nextItem: protoFirstDynamicItem + int64(len(transaction.entries)),
			nodes: make(map[*txnNode]*commitNode), offset: transaction.protoSize,
			physical: transaction.filesystem.format.Addressing == AddressingPhysical,
		}
		currentPath := filepath.Join(transaction.filesystem.path, "db", "current")
		if err = builder.publish(ctx, startNode, startCopy); err != nil {
			return err
		}
		// libsvn_fs_fs/transaction.c:3916-3926. The rename publishes the revision,
		// even if syncing the directory or cleaning up fails.
		committed, reps = builder.revision, builder.reps
		return transaction.finishCommit(currentPath, locked, keepLocks)
	})
	if err == nil && transaction.filesystem.config.EnableRepSharing {
		err = transaction.cacheReps(withoutCancel(ctx), reps)
	}
	return committed, err
}

func (transaction *Transaction) commitLocks(ctx context.Context, lockTokens map[string]string) (map[string]*svn.Lock, error) {
	locked := make(map[string]*svn.Lock)
	for _, nodePath := range slices.Sorted(maps.Keys(transaction.changes)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		change := transaction.changes[nodePath]
		// Pre-format-4 transactions omit node kinds in on-disk changes records,
		// so reopened deletions carry NodeUnknown; check descendants whenever
		// NodeKind is not explicitly NodeFile.
		if change.Kind == fsapi.ChangeReplace || change.Kind == fsapi.ChangeDelete && change.NodeKind != svn.NodeFile {
			// Removing a directory also touches locked descendants.
			locks, err := transaction.filesystem.GetLocks(ctx, nodePath, svn.DepthInfinity)
			if err != nil {
				return nil, err
			}
			maps.Copy(locked, locks)
			continue
		}
		lock, err := transaction.filesystem.GetLock(ctx, nodePath)
		if err != nil {
			return nil, err
		}
		if lock != nil {
			locked[nodePath] = lock
		}
	}
	return locked, validateCommitLocks(ctx, locked, lockTokens)
}

func validateCommitLocks(ctx context.Context, locked map[string]*svn.Lock, lockTokens map[string]string) error {
	for _, nodePath := range slices.Sorted(maps.Keys(locked)) {
		lock := locked[nodePath]
		if err := fsaccess.CheckOwner(ctx, lock); err != nil {
			return err
		}
		if lockTokens[nodePath] != lock.Token {
			return svn.NewError(svn.ErrFSBadLockToken, fmt.Sprintf("Cannot verify lock on path '%s'; no matching lock-token available", nodePath))
		}
	}
	return nil
}

func (builder *commitBuilder) publish(ctx context.Context, startNode, startCopy uint64) error {
	transaction := builder.transaction
	current := strconv.FormatInt(int64(builder.revision), 10) + "\n"
	if transaction.filesystem.format.Number < legacyTxnFormatCutoff {
		// transaction.c:3509: count even IDs of nodes deleted in the transaction.
		builder.startNode, builder.startCopy = startNode, startCopy
		if transaction.nextNode < 0 || transaction.nextCopy < 0 {
			return svn.ErrFSCorrupt
		}
		node, copyID := startNode+uint64(transaction.nextNode), startCopy+uint64(transaction.nextCopy)
		if node < startNode || copyID < startCopy {
			return svn.ErrFSCorrupt
		}
		current = fmt.Sprintf("%d %s %s\n", builder.revision, strconv.FormatUint(node, 36), strconv.FormatUint(copyID, 36))
	}
	if transaction.filesystem.config.EnableRepSharing {
		builder.props = make(map[string]repCandidate)
	}
	if err := builder.buildNode(ctx, transaction.root.node); err != nil {
		return err
	}
	changes, err := builder.buildChanges(ctx)
	if err != nil {
		return err
	}
	builder.addItem(logicalChangesItem, p2lChanges, changes)
	revisionData, err := builder.revisionSuffix()
	if err != nil {
		return err
	}
	if err := transaction.writeRevision(ctx, builder.revision, revisionData); err != nil {
		return err
	}
	return transaction.filesystem.replaceDBFileAtomicWith("current", []byte(current), txnFileMode, transaction.io)
}

func (transaction *Transaction) writeRevision(ctx context.Context, next svn.Revnum, revisionData []byte) error {
	revRel := transaction.filesystem.unpackedShardRelative("revs", next)
	revpropRel := transaction.filesystem.unpackedShardRelative("revprops", next)
	dbRoot, err := transaction.filesystem.openDBRoot()
	if err != nil {
		return err
	}
	if mkErr := dbRoot.MkdirAll(filepath.Dir(revRel), revShardDirPerm); mkErr != nil {
		_ = dbRoot.Close()
		return fmt.Errorf("create revision shard: %w", mkErr)
	}
	if mkErr := dbRoot.MkdirAll(filepath.Dir(revpropRel), revpropShardDirPerm); mkErr != nil {
		_ = dbRoot.Close()
		return fmt.Errorf("create revision property shard: %w", mkErr)
	}
	_ = dbRoot.Close()

	properties, err := transaction.readPropertiesUnlocked(ctx)
	if err != nil {
		return err
	}
	// transaction.c:3614-3630: flags are not revision properties.
	delete(properties, "svn:check-ood")
	delete(properties, "svn:check-locks")
	if string(properties["svn:client-date"]) != "1" {
		properties[svnprops.Date] = []byte(svn.FormatDate(time.Now().UTC()))
	}
	delete(properties, "svn:client-date")
	propBuf := acquireTxnScratchBuf()
	if err = hashfile.Write(propBuf, properties); err != nil {
		releaseTxnScratchBuf(propBuf)
		return fmt.Errorf("encode revision properties: %w", err)
	}
	err = transaction.filesystem.writeDBFileAtomic(revpropRel, propBuf.Bytes(), txnHashFileMode)
	releaseTxnScratchBuf(propBuf)
	if err != nil {
		return err
	}
	if err := transaction.finalize(ctx, revRel, revisionData, next-1); err != nil {
		transaction.cleanupUnpublishedInDB(revpropRel)
		return err
	}
	if err := transaction.verifyStagedRevision(ctx, revRel, next); err != nil {
		transaction.cleanupUnpublishedInDB(revRel, revpropRel)
		return err
	}
	return nil
}

func (transaction *Transaction) cleanupUnpublishedInDB(rels ...string) {
	dbRoot, err := transaction.filesystem.openDBRoot()
	if err != nil {
		return
	}
	for _, rel := range rels {
		_ = removeInDBRootIfExists(dbRoot, rel)
	}
	_ = dbRoot.Close()
}

// verifyStagedRevision enforces [debug] verify-before-commit on logical-addressed
// repositories before db/current is replaced (libsvn_fs_fs/transaction.c:3908).
func (transaction *Transaction) verifyStagedRevision(ctx context.Context, revRel string, next svn.Revnum) error {
	if !transaction.filesystem.config.VerifyBeforeCommit || transaction.filesystem.format.Addressing != AddressingLogical {
		return nil
	}
	f, info, err := openDBRootFileWithRetry(ctx.Done(), ctx.Err, transaction.filesystem, revRel, os.O_RDONLY)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if errors.Is(err, errNotRegularMetadataFile) {
			return svn.NewError(svn.ErrFSCorrupt, "staged revision is not a regular file")
		}
		return fmt.Errorf("open staged revision r%d for verification: %w", next, err)
	}
	defer func() { _ = f.Close() }()
	if err = verifyIndexes(ctx, f, info.Size(), next, 1); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return fmt.Errorf("verify-before-commit r%d: %w", next, err)
	}
	return nil
}

func (transaction *Transaction) syncCommittedCurrentDir(currentPath string) error {
	if transaction.syncCurrentDir != nil {
		return transaction.syncCurrentDir(filepath.Dir(currentPath))
	}
	dbRoot, err := transaction.filesystem.openDBRoot()
	if err != nil {
		return err
	}
	syncErr := syncDirInDBRoot(dbRoot, ".")
	_ = dbRoot.Close()
	return syncErr
}

func (transaction *Transaction) finishCommit(currentPath string, locked map[string]*svn.Lock, keepLocks bool) error {
	if err := transaction.syncCommittedCurrentDir(currentPath); err != nil {
		return err
	}
	if !keepLocks && len(locked) > 0 {
		// Post-commit lock release is best-effort (libsvn_fs_fs/transaction.c):
		// current has already been published, so failing here would misreport
		// a committed revision as failed. Coalesce ancestor index updates across
		// all unlocked paths and preserve any child digests on parent lock files.
		transaction.filesystem.releaseCommittedLocks(locked)
	}
	return transaction.removeData()
}

func (filesystem *FS) releaseCommittedLocks(locked map[string]*svn.Lock) {
	dbRoot, err := filesystem.openOptionalDBRoot()
	if err != nil || dbRoot == nil {
		return
	}
	defer func() { _ = dbRoot.Close() }()
	perm := lockReferencePermInRoot(dbRoot)
	dirty := make(map[string][]string)
	for _, nodePath := range slices.Sorted(maps.Keys(locked)) {
		digest := lockDigest(nodePath)
		relPath := lockRelPath(digest)
		label := filesystem.lockPathFromRel(relPath)
		_, children, readErr := readLockFileInRoot(nil, nil, dbRoot, relPath, label)
		if readErr != nil {
			continue
		}
		var cleanErr error
		if len(children) > 0 {
			cleanErr = writeLockFileInRoot(dbRoot, relPath, label, svn.Props{"children": formatLockChildrenSlice(children)}, perm)
		} else {
			cleanErr = removeLockFileInRoot(dbRoot, relPath)
		}
		if cleanErr == nil {
			scheduleLockAncestors(dirty, nodePath, digest)
		}
	}
	_ = filesystem.applyLockIndexUpdatesInRoot(nil, nil, dbRoot, dirty, false, perm)
}

func (filesystem *FS) statPreviousRevPerm(ref string) (os.FileMode, error) {
	dbDir := filepath.Join(filesystem.path, "db")
	relRef, err := filepath.Rel(dbDir, ref)
	if err != nil {
		return 0, fmt.Errorf("resolve previous revision path: %w", err)
	}
	dbRoot, err := filesystem.openDBRoot()
	if err != nil {
		return 0, err
	}
	defer func() { _ = dbRoot.Close() }()
	var prefix string
	for seg := range strings.SplitSeq(filepath.ToSlash(filepath.Dir(relRef)), "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return 0, svn.NewError(svn.ErrFSCorrupt, "previous revision is not a regular file")
		}
		if prefix == "" {
			prefix = seg
		} else {
			prefix += "/" + seg
		}
		dirInfo, dirErr := dbRoot.Lstat(filepath.FromSlash(prefix))
		if dirErr != nil {
			return 0, fmt.Errorf("stat previous revision directory: %w", dirErr)
		}
		if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
			return 0, svn.NewError(svn.ErrFSCorrupt, "previous revision is not a regular file")
		}
	}
	info, statErr := dbRoot.Lstat(relRef)
	if statErr != nil {
		return 0, fmt.Errorf("stat previous revision: %w", statErr)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return 0, svn.NewError(svn.ErrFSCorrupt, "previous revision is not a regular file")
	}
	return info.Mode().Perm(), nil
}

// transaction.c: write_final_rev. Append only metadata and publish the
// synced protorev before advancing current.
func (transaction *Transaction) finalize(ctx context.Context, destRel string, suffix []byte, previous svn.Revnum) error {
	// libsvn_fs_fs/transaction.c:3890-3895, util.c:631: inherit the previous revision (possibly packed).
	ref, _, _, err := transaction.filesystem.revisionPath(ctx, previous)
	if err != nil {
		return err
	}
	prevPerm, err := transaction.filesystem.statPreviousRevPerm(ref)
	if err != nil {
		return err
	}
	protoRel := transaction.protoRelative()
	f, info, err := transaction.openProtorevWritable(ctx, os.O_WRONLY|os.O_APPEND)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, svn.ErrFSCorrupt) {
			return err
		}
		return fmt.Errorf("open prototype revision: %w", err)
	}
	if err = transaction.prepareProto(f, info.Size()); err != nil {
		return closeProto(f, err)
	}
	if err = transaction.writeAndSyncProtoSuffix(f, suffix, prevPerm); err != nil {
		rollbackProtorevDescriptor(f, info, transaction.protoSize)
		return closeProto(f, err)
	}
	if runtime.GOOS != "windows" {
		return transaction.finalizePinnedPOSIX(f, info, protoRel, destRel)
	}
	return transaction.finalizePinnedWindows(f, info, protoRel, destRel)
}

func (transaction *Transaction) writeAndSyncProtoSuffix(f *os.File, suffix []byte, targetPerm os.FileMode) error {
	syncFn := syncFile
	if transaction.io != nil {
		syncFn = transaction.io.SyncFile
	}
	if _, err := f.Write(suffix); err != nil {
		return fmt.Errorf("append revision metadata: %w", err)
	}
	if err := f.Chmod(targetPerm); err != nil {
		return fmt.Errorf("set revision permissions: %w", err)
	}
	return syncFn(f)
}

func rollbackProtorevDescriptor(f *os.File, origInfo os.FileInfo, protoSize int64) {
	_ = f.Chmod(origInfo.Mode().Perm())
	_ = f.Truncate(protoSize)
}

func (transaction *Transaction) finalizePinnedPOSIX(f *os.File, info os.FileInfo, protoRel, destRel string) error {
	dbRoot, rootErr := transaction.filesystem.openDBRoot()
	if rootErr != nil {
		rollbackProtorevDescriptor(f, info, transaction.protoSize)
		return closeProto(f, rootErr)
	}
	defer func() { _ = dbRoot.Close() }()
	if err := transaction.publishProtorevInRoot(dbRoot, protoRel, destRel, info); err != nil {
		rollbackProtorevDescriptor(f, info, transaction.protoSize)
		return closeProto(f, err)
	}
	if err := closeProto(f, nil); err != nil {
		_ = removeInDBRootIfExists(dbRoot, destRel)
		return err
	}
	return syncDirInDBRoot(dbRoot, filepath.Dir(destRel))
}

func (transaction *Transaction) finalizePinnedWindows(f *os.File, info os.FileInfo, protoRel, destRel string) error {
	const corruptMsg = "prototype revision changed during finalization"
	dbRoot, rootErr := transaction.filesystem.openDBRoot()
	if rootErr != nil {
		rollbackProtorevDescriptor(f, info, transaction.protoSize)
		return closeProto(f, rootErr)
	}
	defer func() { _ = dbRoot.Close() }()
	pin, err := preparePinnedForRename(dbRoot, protoRel, f, info, corruptMsg)
	if err != nil {
		transaction.rollbackProtorevDescriptorInRoot(dbRoot, protoRel, info)
		return err
	}
	defer func() { _ = pin.Close() }()
	if err = transaction.publishProtorevInRoot(dbRoot, protoRel, destRel, info); err != nil {
		transaction.rollbackProtorevDescriptorInRoot(dbRoot, protoRel, info)
		return err
	}
	return syncDirInDBRoot(dbRoot, filepath.Dir(destRel))
}

func (transaction *Transaction) publishProtorevInRoot(dbRoot *os.Root, protoRel, destRel string, origInfo os.FileInfo) error {
	const corruptMsg = "prototype revision changed during finalization"
	if err := verifyStagedEntryInRoot(dbRoot, protoRel, origInfo, corruptMsg); err != nil {
		return err
	}
	if err := transaction.renameFinalProtorevInRoot(dbRoot, protoRel, destRel); err != nil {
		return err
	}
	if err := verifyStagedEntryInRoot(dbRoot, destRel, origInfo, corruptMsg); err != nil {
		_ = removeInDBRootIfExists(dbRoot, destRel)
		return err
	}
	return nil
}

func (transaction *Transaction) renameFinalProtorevInRoot(dbRoot *os.Root, protoRel, destRel string) error {
	if transaction.io != nil {
		dbDir := filepath.Join(transaction.filesystem.path, "db")
		return transaction.io.Rename(filepath.Join(dbDir, protoRel), filepath.Join(dbDir, destRel))
	}
	return renameInDBRootRetry(dbRoot, protoRel, destRel)
}

func (transaction *Transaction) rollbackProtorevDescriptorInRoot(dbRoot *os.Root, protoRel string, origInfo os.FileInfo) {
	if origInfo != nil && origInfo.Mode().Perm()&0o200 != 0 {
		_, _ = setWindowsReadOnlyInRoot(dbRoot, protoRel, origInfo, false)
	}
	rf, oErr := openNoFollowInRoot(dbRoot, protoRel, os.O_WRONLY)
	if oErr != nil {
		return
	}
	if rfInfo, rStatErr := rf.Stat(); rStatErr == nil && rfInfo.Mode().IsRegular() && os.SameFile(origInfo, rfInfo) {
		_ = rf.Truncate(transaction.protoSize)
		_ = rf.Chmod(origInfo.Mode().Perm())
	}
	_ = rf.Close()
}

func closeProto(f *os.File, err error) error {
	closeErr := f.Close()
	if closeErr == nil {
		return err
	}
	closeErr = fmt.Errorf("close prototype revision: %w", closeErr)
	if err != nil {
		return errors.Join(err, closeErr)
	}
	return closeErr
}

func (builder *commitBuilder) nextNumber() int64 {
	if builder.physical {
		return builder.offset
	}
	n := builder.nextItem
	builder.nextItem++
	return n
}

func (builder *commitBuilder) addItem(number int64, kind uint64, data []byte) {
	builder.items = append(builder.items, revisionItem{number: number, kind: kind, data: data})
	builder.offset += int64(len(data))
}

func (builder *commitBuilder) buildNode(ctx context.Context, node *txnNode) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !node.newNode && (node.baseNode.Count < 0 || node.baseNode.Count == math.MaxInt64) {
		return svn.NewError(svn.ErrFSCorrupt, "invalid predecessor count")
	}
	info := &commitNode{text: node.baseNode.Text, properties: node.baseNode.Properties}
	builder.nodes[node] = info
	var err error
	if node.kind == svn.NodeDir && node.childrenWritten {
		info.text, err = builder.buildDirectory(ctx, node)
		if err != nil {
			return err
		}
	} else if node.text != nil {
		rep := *node.text
		if !rep.Revision.IsValid() {
			rep.Revision = builder.revision
		}
		info.text = &rep
	}
	if node.propsModified {
		info.properties, err = builder.buildProperties(ctx, node)
		if err != nil {
			return err
		}
	}
	if builder.transaction.filesystem.format.Number >= minMergeinfoFormat {
		if err = builder.countMergeinfo(ctx, node, info); err != nil {
			return err
		}
	}
	return builder.addNode(node, info)
}

func addCheckedMergeinfoCount(total, addend int64) (int64, error) {
	if addend < 0 || total > math.MaxInt64-addend {
		return 0, svn.NewError(svn.ErrFSCorrupt, "invalid or overflowing mergeinfo count")
	}
	return total + addend, nil
}

// countMergeinfo applies the changes of node and its children to the count of the predecessor.
func (builder *commitBuilder) countMergeinfo(ctx context.Context, node *txnNode, info *commitNode) error {
	if node.baseNode.MergeinfoCount < 0 {
		return svn.NewError(svn.ErrFSCorrupt, "invalid negative mergeinfo count")
	}
	count := node.baseNode.MergeinfoCount
	info.mergeinfoHere = node.baseNode.MergeinfoHere
	if info.mergeinfoHere {
		count--
	}
	if node.propsModified {
		_, info.mergeinfoHere = node.properties[svnprops.Mergeinfo]
	}
	if node.kind == svn.NodeDir && node.childrenWritten {
		added, removed, err := builder.childMergeinfoDelta(ctx, node)
		if err != nil {
			return err
		}
		// Earlier Go versions did not maintain the counts, so removed may exceed count.
		baseAfterRemove := max(count-removed, 0)
		if baseAfterRemove > math.MaxInt64-added {
			return svn.NewError(svn.ErrFSCorrupt, "overflowing mergeinfo count")
		}
		count = baseAfterRemove + added
	}
	info.mergeinfoCount = max(count, 0)
	if info.mergeinfoHere {
		if info.mergeinfoCount == math.MaxInt64 {
			return svn.NewError(svn.ErrFSCorrupt, "overflowing mergeinfo count")
		}
		info.mergeinfoCount++
	}
	return nil
}

func (builder *commitBuilder) childMergeinfoDelta(ctx context.Context, node *txnNode) (int64, int64, error) {
	var previous map[string]directoryEntry
	if !node.newNode {
		var err error
		if previous, err = node.base.directoryEntries(ctx, node.baseNode); err != nil {
			return 0, 0, err
		}
	}
	added, err := builder.addedChildMergeinfo(ctx, node.children, previous)
	if err != nil {
		return 0, 0, err
	}
	removed, err := removedChildMergeinfo(ctx, node, previous)
	if err != nil {
		return 0, 0, err
	}
	return added, removed, nil
}

func (builder *commitBuilder) addedChildMergeinfo(ctx context.Context, children map[string]*txnNode, previous map[string]directoryEntry) (int64, error) {
	var total int64
	for name, child := range children {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if old, found := previous[name]; found && !child.dirty && child.baseNode.ID == old.id {
			continue
		}
		var err error
		if info := builder.nodes[child]; info != nil {
			total, err = addCheckedMergeinfoCount(total, info.mergeinfoCount)
		} else {
			if loadErr := child.loadBaseNode(ctx); loadErr != nil {
				return 0, loadErr
			}
			total, err = addCheckedMergeinfoCount(total, child.baseNode.MergeinfoCount)
		}
		if err != nil {
			return 0, err
		}
	}
	return total, nil
}

func removedChildMergeinfo(ctx context.Context, node *txnNode, previous map[string]directoryEntry) (int64, error) {
	var total int64
	for name, old := range previous {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if child := node.children[name]; child != nil && child.baseNode.ID == old.id {
			if child.dirty {
				var err error
				total, err = addCheckedMergeinfoCount(total, child.baseNode.MergeinfoCount)
				if err != nil {
					return 0, err
				}
			}
			continue
		}
		replaced, err := node.base.filesystem.readNode(ctx, old.id)
		if err != nil {
			return 0, err
		}
		total, err = addCheckedMergeinfoCount(total, replaced.MergeinfoCount)
		if err != nil {
			return 0, err
		}
	}
	return total, nil
}

func (builder *commitBuilder) addNode(node *txnNode, info *commitNode) error {
	if builder.props != nil {
		for _, r := range []*Representation{info.text, info.properties} {
			if r != nil && r.SHA1 != "" && r.Revision == builder.revision {
				builder.reps = append(builder.reps, r)
			}
		}
	}
	item := logicalRootNodeItem
	if builder.physical || node != builder.transaction.root.node {
		item = builder.nextNumber()
	}
	nodeID, copyID := node.baseNode.ID.Node, node.copyID()
	var err error
	if strings.HasPrefix(copyID, "_") {
		copyID, err = builder.permanentIDPart(copyID, builder.startCopy)
		if err != nil {
			return err
		}
	}
	if node.newNode {
		nodeID, err = builder.permanentIDPart(node.temporaryID, builder.startNode)
		if err != nil {
			return err
		}
	}
	info.id = ID{Node: nodeID, Copy: copyID, Revision: builder.revision, Item: item}

	builder.addItem(item, p2lNodeRevision, builder.nodeRecord(node, info))
	return nil
}

func (builder *commitBuilder) buildDirectory(ctx context.Context, node *txnNode) (*Representation, error) {
	for _, name := range sortedTxnChildren(node.children) {
		child := node.children[name]
		if !child.dirty {
			continue
		}
		if err := builder.buildNode(ctx, child); err != nil {
			return nil, err
		}
	}
	directory := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(directory)
	values := make(svn.Props, len(node.children))
	slab := make([]byte, 0, len(node.children)*dirEntrySlabBytesPerChild)
	for name, child := range node.children {
		start := len(slab)
		slab = append(slab, child.kind.String()...)
		slab = append(slab, ' ')
		slab = appendCommittedID(slab, builder.nodeID(child))
		values[name] = slab[start:len(slab):len(slab)]
	}
	if err := hashfile.Write(directory, values); err != nil {
		return nil, err
	}
	return builder.container(ctx, node, p2lDirRepresentation, directory.Bytes())
}

func (builder *commitBuilder) buildProperties(ctx context.Context, node *txnNode) (*Representation, error) {
	if len(node.properties) == 0 {
		return nil, nil
	}
	properties := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(properties)
	if err := hashfile.Write(properties, node.properties); err != nil {
		return nil, err
	}
	kind := uint64(p2lFileProperties)
	if node.kind == svn.NodeDir {
		kind = p2lDirProperties
	}
	return builder.container(ctx, node, kind, properties.Bytes())
}

func (builder *commitBuilder) nodeID(node *txnNode) ID {
	if info := builder.nodes[node]; info != nil {
		return info.id
	}
	return node.baseNode.ID
}

func (builder *commitBuilder) nodeRecord(node *txnNode, info *commitNode) []byte {
	record := acquireTxnScratchBuf()
	record.WriteString("id: ")
	appendIDInto(record, info.id)
	record.WriteString("\ntype: ")
	record.WriteString(node.kind.String())
	record.WriteByte('\n')
	if !node.newNode {
		record.WriteString("pred: ")
		appendIDInto(record, node.baseNode.ID)
		record.WriteString("\ncount: ")
		record.Write(strconv.AppendInt(record.AvailableBuffer(), node.baseNode.Count+1, 10))
		record.WriteByte('\n')
	} else {
		record.WriteString("count: 0\n")
	}
	if info.text != nil {
		record.WriteString("text: ")
		appendRepresentationInto(record, info.text)
		record.WriteByte('\n')
	}
	if info.properties != nil {
		props := *info.properties
		if builder.transaction.filesystem.format.Number >= minLZ4Format {
			props.SHA1 = ""
		}
		record.WriteString("props: ")
		appendRepresentationInto(record, &props)
		record.WriteByte('\n')
	}
	record.WriteString("cpath: ")
	record.WriteString(node.createdPath)
	record.WriteByte('\n')
	node.writeCopyHeaders(record, info.id.Revision)
	writeMergeinfoHeaders(record, info.mergeinfoCount, info.mergeinfoHere)
	record.WriteByte('\n')
	return detachTxnScratchBytes(record)
}

const zeroMD5Hex = "00000000000000000000000000000000"

func formatRepresentation(representation *Representation) string {
	buf := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(buf)
	appendRepresentationInto(buf, representation)
	return buf.String()
}

func (builder *commitBuilder) buildChanges(ctx context.Context) ([]byte, error) {
	paths := make([]string, 0, len(builder.transaction.changes))
	for nodePath := range builder.transaction.changes {
		paths = append(paths, nodePath)
	}
	slices.Sort(paths)
	data := acquireTxnScratchBuf()
	for _, nodePath := range paths {
		if err := ctx.Err(); err != nil {
			releaseTxnScratchBuf(data)
			return nil, err
		}
		change := builder.transaction.changes[nodePath]
		if err := builder.appendChangedPathID(ctx, data, nodePath); err != nil {
			releaseTxnScratchBuf(data)
			return nil, err
		}
		builder.transaction.writeChangeRest(data, change)
	}
	data.WriteByte('\n')
	if builder.physical {
		data.Write(strconv.AppendInt(data.AvailableBuffer(), builder.nodes[builder.transaction.root.node].id.Item, 10))
		data.WriteByte(' ')
		data.Write(strconv.AppendInt(data.AvailableBuffer(), builder.offset, 10))
		data.WriteByte('\n')
	}
	return detachTxnScratchBytes(data), nil
}

func (builder *commitBuilder) appendChangedPathID(ctx context.Context, data *bytes.Buffer, nodePath string) error {
	if legacyID := builder.transaction.legacyIDs[nodePath]; legacyID != "" {
		data.WriteString(legacyID)
		return nil
	}
	node, err := builder.transaction.root.findNodeNoStat(ctx, nodePath)
	if err != nil {
		return err
	}
	if node == nil {
		data.WriteString(defaultRootNodeID)
		return nil
	}
	appendIDInto(data, builder.nodeID(node))
	return nil
}

const maxDenseL2PItems = 1 << 20

func (builder *commitBuilder) revisionSuffix() ([]byte, error) {
	var start int64
	if builder.transaction != nil {
		start = builder.transaction.protoSize
	}
	if start < 0 {
		return nil, svn.NewError(svn.ErrFSCorrupt, "invalid negative protorevision size")
	}
	itemBytes, err := builder.totalItemBytes(start)
	if err != nil {
		return nil, err
	}
	var data bytes.Buffer
	if builder.physical {
		data.Grow(int(itemBytes))
		for _, item := range builder.items {
			data.Write(item.data)
		}
		return data.Bytes(), nil
	}
	data.Grow(int(itemBytes) + indexFooterEstimatedBytes)
	config := defaultConfig(defaultFSFSFormat)
	if builder.transaction != nil && builder.transaction.filesystem != nil {
		config = builder.transaction.filesystem.config
	}
	entries, l2pDigest, err := builder.appendLogicalItemsAndL2P(&data, start, config.L2PPageSize)
	if err != nil {
		return nil, err
	}
	l2pOffset := start + itemBytes
	if start > math.MaxInt64-int64(data.Len()) {
		return nil, svn.NewError(svn.ErrFSCorrupt, "revision offset overflow")
	}
	p2lOffset := start + int64(data.Len())
	p2lDigest, err := appendEncodedP2L(&data, builder.revision, l2pOffset, entries, config.P2LPageSize)
	if err != nil {
		return nil, err
	}
	if start > math.MaxInt64-int64(data.Len()) {
		return nil, svn.NewError(svn.ErrFSCorrupt, "revision offset overflow")
	}
	return appendLogicalFooter(&data, l2pOffset, l2pDigest, p2lOffset, p2lDigest)
}

func (builder *commitBuilder) totalItemBytes(start int64) (int64, error) {
	var itemBytes int64
	for _, item := range builder.items {
		if itemBytes > math.MaxInt64-int64(len(item.data)) {
			return 0, svn.NewError(svn.ErrFSCorrupt, "revision suffix size overflow")
		}
		itemBytes += int64(len(item.data))
	}
	if start > math.MaxInt64-itemBytes || itemBytes > int64(math.MaxInt)-indexFooterEstimatedBytes {
		return 0, svn.NewError(svn.ErrFSCorrupt, "revision offset overflow")
	}
	return itemBytes, nil
}

func (builder *commitBuilder) maxRevisionItem(entries []p2lEntry) int64 {
	maxItem := int64(0)
	for i := range entries {
		entries[i].revision = builder.revision
		if entries[i].item > maxItem {
			maxItem = entries[i].item
		}
	}
	for _, item := range builder.items {
		if item.number > maxItem {
			maxItem = item.number
		}
	}
	return maxItem
}

func (builder *commitBuilder) appendLogicalItemsAndL2P(data *bytes.Buffer, start, l2pPageSize int64) ([]p2lEntry, [md5.Size]byte, error) {
	var baseEntryCount int
	if builder.transaction != nil {
		baseEntryCount = len(builder.transaction.entries)
	}
	// Reserve +1 slot for encodeP2L's trailing page-padding entry.
	entries := make([]p2lEntry, 0, baseEntryCount+len(builder.items)+1)
	if builder.transaction != nil {
		entries = append(entries, builder.transaction.entries...)
	}
	maxItem := builder.maxRevisionItem(entries)
	if maxItem >= 0 && maxItem <= maxDenseL2PItems {
		return builder.appendDenseL2PItems(data, start, entries, maxItem, l2pPageSize)
	}
	locations := make(map[int64]int64, len(entries)+len(builder.items))
	for i := range entries {
		locations[entries[i].item] = entries[i].offset
	}
	for _, item := range builder.items {
		offset := start + int64(data.Len())
		data.Write(item.data)
		locations[item.number] = offset
		entries = append(entries, p2lEntry{offset: offset, size: int64(len(item.data)), kind: item.kind, checksum: fnv1a32x4(item.data), revision: builder.revision, item: item.number})
	}
	digest, err := appendEncodedL2P(data, builder.revision, locations, l2pPageSize)
	return entries, digest, err
}

func (builder *commitBuilder) appendDenseL2PItems(data *bytes.Buffer, start int64, entries []p2lEntry, maxItem, l2pPageSize int64) ([]p2lEntry, [md5.Size]byte, error) {
	dense := make([]int64, maxItem+1)
	for i := range entries {
		if entries[i].item < 0 || entries[i].offset < 0 || entries[i].offset == math.MaxInt64 {
			return nil, [md5.Size]byte{}, svn.NewError(svn.ErrFSCorrupt, "invalid L2P entry")
		}
		dense[entries[i].item] = entries[i].offset + 1
	}
	for _, item := range builder.items {
		if item.number < 0 {
			return nil, [md5.Size]byte{}, svn.NewError(svn.ErrFSCorrupt, "invalid L2P item number")
		}
		offset := start + int64(data.Len())
		data.Write(item.data)
		dense[item.number] = offset + 1
		entries = append(entries, p2lEntry{offset: offset, size: int64(len(item.data)), kind: item.kind, checksum: fnv1a32x4(item.data), revision: builder.revision, item: item.number})
	}
	digest, err := appendEncodedL2PDense(data, builder.revision, dense, l2pPageSize)
	return entries, digest, err
}

func appendLogicalFooter(data *bytes.Buffer, l2pOffset int64, l2pDigest [md5.Size]byte, p2lOffset int64, p2lDigest [md5.Size]byte) ([]byte, error) {
	var footerBuf [logicalFooterBufBytes]byte
	var hexBuf [md5.Size * 2]byte
	footer := strconv.AppendInt(footerBuf[:0], l2pOffset, 10)
	footer = append(footer, ' ')
	hex.Encode(hexBuf[:], l2pDigest[:])
	footer = append(footer, hexBuf[:]...)
	footer = append(footer, ' ')
	footer = strconv.AppendInt(footer, p2lOffset, 10)
	footer = append(footer, ' ')
	hex.Encode(hexBuf[:], p2lDigest[:])
	footer = append(footer, hexBuf[:]...)
	footerSize := len(footer)
	if footerSize > maxLogicalFooterLen {
		return nil, svn.NewError(svn.ErrFSCorrupt, svn.ErrFSCorrupt.Error()+": logical footer is too long")
	}
	data.Write(footer)
	data.WriteByte(byte(footerSize))
	return data.Bytes(), nil
}

func validL2PPageSize(pageSize int64) bool {
	return powerOfTwo(pageSize) && pageSize <= int64(math.MaxInt)/l2pEntrySizeBytes
}

func appendEncodedL2PDense(dst *bytes.Buffer, revision svn.Revnum, offsetsPlusOne []int64, pageSize int64) ([md5.Size]byte, error) {
	if !validL2PPageSize(pageSize) {
		return [md5.Size]byte{}, svn.NewError(svn.ErrFSCorrupt, "invalid L2P page size")
	}
	maximum := int64(max(len(offsetsPlusOne)-1, 0))
	if maximum > maxShiftableP2LItem {
		return [md5.Size]byte{}, svn.NewError(svn.ErrFSCorrupt, "L2P item number out of range")
	}
	pages := maximum/pageSize + 1
	page := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(page)
	beforeLen := dst.Len()
	dst.WriteString("L2P-INDEX\n")
	writeUnsigned(dst, int64(revision))
	writeUnsigned(dst, pageSize)
	writeUnsigned(dst, 1)
	writeUnsigned(dst, pages)
	writeUnsigned(dst, pages)
	for p := range pages {
		first := p * pageSize
		size := min(pageSize, maximum-first+1)
		start := page.Len()
		var previous int64
		for item := first; item < first+size; item++ {
			var current int64
			if int(item) < len(offsetsPlusOne) {
				current = offsetsPlusOne[item]
			}
			writeSigned(page, current-previous)
			previous = current
		}
		writeUnsigned(dst, int64(page.Len()-start))
		writeUnsigned(dst, size)
	}
	dst.Write(page.Bytes())
	return md5.Sum(dst.Bytes()[beforeLen:]), nil
}

func appendEncodedL2P(dst *bytes.Buffer, revision svn.Revnum, locations map[int64]int64, pageSize int64) ([md5.Size]byte, error) {
	if !validL2PPageSize(pageSize) {
		return [md5.Size]byte{}, svn.NewError(svn.ErrFSCorrupt, "invalid L2P page size")
	}
	maximum := int64(0)
	for item, offset := range locations {
		if item < 0 || item > maxShiftableP2LItem || offset < 0 || offset == math.MaxInt64 {
			return [md5.Size]byte{}, svn.NewError(svn.ErrFSCorrupt, "invalid L2P entry")
		}
		if item > maximum {
			maximum = item
		}
	}
	// index.c:845-860: offsets are delta-coded independently per page.
	pages := maximum/pageSize + 1
	page := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(page)
	beforeLen := dst.Len()
	dst.WriteString("L2P-INDEX\n")
	writeUnsigned(dst, int64(revision))
	writeUnsigned(dst, pageSize)
	writeUnsigned(dst, 1)
	writeUnsigned(dst, pages)
	writeUnsigned(dst, pages)
	for p := range pages {
		first := p * pageSize
		size := min(pageSize, maximum-first+1)
		start := page.Len()
		var previous int64
		for item := first; item < first+size; item++ {
			var current int64
			if offset, ok := locations[item]; ok {
				current = offset + 1
			}
			writeSigned(page, current-previous)
			previous = current
		}
		writeUnsigned(dst, int64(page.Len()-start))
		writeUnsigned(dst, size)
	}
	dst.Write(page.Bytes())
	return md5.Sum(dst.Bytes()[beforeLen:]), nil
}

func appendEncodedP2L(dst *bytes.Buffer, revision svn.Revnum, dataSize int64, entries []p2lEntry, pageSize int64) ([md5.Size]byte, error) {
	if !powerOfTwo(pageSize) || pageSize > int64(math.MaxInt) || dataSize < 0 {
		return [md5.Size]byte{}, svn.NewError(svn.ErrFSCorrupt, "invalid P2L parameters")
	}
	// Apache Subversion 1.15.0 libsvn_fs_fs/index.c:2007 ensures at least one
	// P2L page even when dataSize == 0 (where (0-1)/1 + 1 would underflow to 0).
	pages := (max(dataSize, 1)-1)/pageSize + 1
	if pages > math.MaxInt64/pageSize {
		return [md5.Size]byte{}, svn.NewError(svn.ErrFSCorrupt, "overflowing P2L index size")
	}
	indexedSize := pages * pageSize
	entries = append(entries, p2lEntry{offset: dataSize, size: indexedSize - dataSize, revision: revision})
	page := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(page)
	beforeLen := dst.Len()
	dst.WriteString("P2L-INDEX\n")
	writeUnsigned(dst, int64(revision))
	writeUnsigned(dst, dataSize)
	writeUnsigned(dst, pageSize)
	writeUnsigned(dst, pages)
	start, end := 0, pageSize
	lastCompound, lastRevision := int64(0), int64(revision)
	for _, entry := range entries {
		if entry.item < 0 || entry.item > maxShiftableP2LItem || entry.kind > p2lChanges {
			return [md5.Size]byte{}, svn.NewError(svn.ErrFSCorrupt, "P2L item number out of range")
		}
		if entry.offset < 0 || entry.size < 0 || entry.offset > indexedSize-entry.size {
			return [md5.Size]byte{}, svn.NewError(svn.ErrFSCorrupt, "P2L entry range out of bounds")
		}
		// index.c:2043-2063: an item belongs to the page where it ends.
		for entry.offset+entry.size > end {
			writeUnsigned(dst, int64(page.Len()-start))
			start = page.Len()
			end += pageSize
		}
		if page.Len() == start {
			writeUnsigned(page, entry.offset)
			lastCompound, lastRevision = 0, int64(revision)
		}
		writeUnsigned(page, entry.size)
		compound := (entry.item << p2lItemShift) | int64(entry.kind)
		writeSigned(page, compound-lastCompound)
		writeSigned(page, int64(entry.revision)-lastRevision)
		writeUnsigned(page, int64(entry.checksum))
		lastCompound, lastRevision = compound, int64(entry.revision)
	}
	writeUnsigned(dst, int64(page.Len()-start))
	dst.Write(page.Bytes())
	return md5.Sum(dst.Bytes()[beforeLen:]), nil
}

func writeUnsigned(writer *bytes.Buffer, value int64) {
	writer.Write(binary.AppendUvarint(writer.AvailableBuffer(), uint64(value))) //nolint:gosec // FSFS index counts, sizes, revisions and offsets are nonnegative.
}

func writeSigned(writer *bytes.Buffer, value int64) {
	writer.Write(binary.AppendVarint(writer.AvailableBuffer(), value))
}

func sortedTxnChildren(children map[string]*txnNode) []string {
	names := make([]string, 0, len(children))
	for name := range children {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// transaction.c:3091: global base-36 IDs before format 3, revision-local thereafter.
func (builder *commitBuilder) permanentIDPart(temporary string, start uint64) (string, error) {
	counter := strings.TrimPrefix(temporary, "_")
	if counter == "" {
		counter = "0"
	}
	if start != 0 {
		n, err := strconv.ParseUint(counter, txnSequenceBase, 64)
		if err != nil || n > math.MaxUint64-start {
			return "", svn.NewError(svn.ErrFSCorrupt, "invalid temporary ID "+temporary)
		}
		return strconv.FormatUint(start+n, txnSequenceBase), nil
	}
	// Apache libsvn_fs_fs/id.c:171-175 uses a base-36 counter but a decimal revision.
	return counter + "-" + strconv.FormatInt(int64(builder.revision), 10), nil
}

func (filesystem *FS) unpackedRevisionPath(revision svn.Revnum) string {
	return filepath.Join(filesystem.path, "db", filesystem.unpackedShardRelative("revs", revision))
}

func (filesystem *FS) unpackedRevpropPath(revision svn.Revnum) string {
	return filepath.Join(filesystem.path, "db", filesystem.unpackedShardRelative("revprops", revision))
}

func (filesystem *FS) unpackedShardRelative(subdir string, revision svn.Revnum) string {
	revStr := strconv.FormatInt(int64(revision), 10)
	if filesystem.format.Layout == LayoutLinear {
		return filepath.Join(subdir, revStr)
	}
	return filepath.Join(subdir, strconv.FormatInt(int64(revision)/filesystem.format.ShardSize, 10), revStr)
}
