package fsfs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

const (
	maxTxnSmallFileBytes   int64 = 64 << 10
	maxTxnNodeFileBytes    int64 = 16 << 20
	maxTxnChangesBytes     int64 = 256 << 20
	maxTxnIndexBytes       int64 = 256 << 20
	maxTxnTreeDepth              = 4096
	protoFirstDynamicItem        = 3
	protoL2PEntrySize            = 16
	protoP2LEntrySize            = 48
	protoLegacyP2LSize           = 44
	protoLegacySizeDelta         = protoP2LEntrySize - protoLegacyP2LSize
	protoP2LChecksumBack         = 24
	protoP2LItemBack             = 8
	protoP2LSizeOffset           = 8
	protoP2LKindOffset           = 16
	protoP2LChecksumOffset       = 24
	protoP2LItemOffset           = 40
	protoL2PItemOffset           = 8
	// minProtorevRepFraming is the smallest valid FSFS representation container
	// overhead in protorev ("PLAIN\n" or "DELTA\n" header + "ENDREP\n" trailer).
	minProtorevRepFraming = int64(len("PLAIN\n") + len(repTrailer))
)

// validTxnName matches ^[0-9]+-[0-9a-z]+$ without regex overhead.
func validTxnName(s string) bool {
	revPart, seqPart, ok := strings.Cut(s, "-")
	return ok && isASCIIDigits(revPart) && isLowerBase36(seqPart)
}

// validTxnPart matches ^(_[0-9a-z]+|[0-9a-z]+(-[0-9]+)?)$ without regex overhead.
func validTxnPart(s string) bool {
	if after, ok := strings.CutPrefix(s, "_"); ok {
		return isLowerBase36(after)
	}
	head, tail, hasDash := strings.Cut(s, "-")
	if !hasDash {
		return isLowerBase36(head)
	}
	return isLowerBase36(head) && isASCIIDigits(tail)
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isLowerBase36(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') {
			return false
		}
	}
	return true
}

func (t *Transaction) readTxnFile(done <-chan struct{}, ctxErr func() error, op, rel string, limit int64) ([]byte, error) {
	f, err := t.openDBRelativeWithCtx(done, ctxErr, rel)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		if errors.Is(err, errNotRegularMetadataFile) {
			return nil, corruptIndex("transaction metadata file is not a regular file")
		}
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return nil, fmt.Errorf("%s: %w", op, statErr)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, corruptIndex("transaction metadata file is not a regular file")
	}
	if limit > 0 && info.Size() > limit {
		_ = f.Close()
		return nil, corruptIndex("transaction metadata file exceeds maximum size")
	}
	var reader io.Reader = f
	if limit > 0 && limit < math.MaxInt64 {
		reader = io.LimitReader(f, limit+1)
	}
	data, readErr := io.ReadAll(reader)
	closeErr := f.Close()
	if readErr != nil {
		return nil, fmt.Errorf("%s: %w", op, readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("%s: %w", op, closeErr)
	}
	if limit > 0 && int64(len(data)) > limit {
		return nil, corruptIndex("transaction metadata file exceeds maximum size")
	}
	return data, nil
}

// OpenTxn resumes a transaction from its FSFS files, not from a process cache,
// validating mutable node-revision representation invariants, logical/physical
// protorev container bounds, and Apache dag.c:make_entry empty directories
// (libsvn_fs_fs/transaction.c:4065-4104,1295-1315; tree.c:538-557).
func (f *FS) OpenTxn(ctx context.Context, name string) (fs.Txn, error) {
	if f == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validTxnName(name) {
		return nil, svn.ErrFSMalformedTxnID
	}
	t := &Transaction{filesystem: f, name: name, changes: make(map[string]fs.PathChange)}
	info, err := t.statDBRelative(t.txnRelative())
	if errors.Is(err, os.ErrNotExist) || err == nil && !info.IsDir() {
		return nil, svn.NewError(svn.ErrFSNoSuchTransaction, fmt.Sprintf("No such transaction '%s'", name))
	}
	if err != nil {
		if errors.Is(err, svn.ErrFSCorrupt) {
			return nil, err
		}
		return nil, fmt.Errorf("inspect transaction directory: %w", err)
	}
	if err = t.statLegacyTxnChangesIfNeeded(name); err != nil {
		return nil, err
	}
	err = t.withLock(ctx, func() error { return t.load(ctx) })
	if err != nil {
		return nil, err
	}
	return t, nil
}

func (t *Transaction) statLegacyTxnChangesIfNeeded(name string) error {
	if t.filesystem.format.Number >= legacyTxnFormatCutoff {
		return nil
	}
	info, err := t.statDBRelative(t.txnFileRelative("changes"))
	if errors.Is(err, os.ErrNotExist) {
		return svn.NewError(svn.ErrFSNoSuchTransaction, fmt.Sprintf("No such transaction '%s'", name))
	}
	if errors.Is(err, svn.ErrFSCorrupt) {
		return err
	}
	if err != nil {
		return fmt.Errorf("identify legacy transaction changes: %w", err)
	}
	t.legacyChanges = info
	return nil
}

// statDBRelative and openDBRelative confine transaction and protorev
// inspection/opens under os.OpenRoot(<repo>/db) with openRevFileFlags
// (O_NONBLOCK on Unix so FIFOs cannot stall callers) and bounded Windows
// sharing-violation retries, closing the root handle immediately so Windows
// directory removals are never blocked while still allowing <repo> and
// <repo>/db themselves to be symlinks.
func stepNoFollowSubRoot(cur *os.Root, seg, rel string) (*os.Root, error) {
	st, lErr := cur.Lstat(seg)
	if lErr != nil {
		return nil, fmt.Errorf("stat %q in repository db: %w", rel, lErr)
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return nil, svn.NewError(svn.ErrFSCorrupt, "transaction path "+rel+" has non-directory ancestor")
	}
	next, oErr := cur.OpenRoot(seg)
	if oErr != nil {
		if errors.Is(oErr, os.ErrNotExist) || errors.Is(oErr, os.ErrPermission) {
			return nil, fmt.Errorf("stat %q in repository db: %w", rel, oErr)
		}
		return nil, svn.Wrap(svn.ErrFSCorrupt, "transaction path "+rel+" has non-directory ancestor", oErr)
	}
	nextInfo, sErr := next.Stat(".")
	if sErr != nil || !nextInfo.IsDir() || !os.SameFile(st, nextInfo) {
		_ = next.Close()
		return nil, svn.NewError(svn.ErrFSCorrupt, "transaction path "+rel+" has non-directory ancestor")
	}
	return next, nil
}

func lstatNoFollowDBRelative(dbRoot *os.Root, rel string) (os.FileInfo, error) {
	cleanRel := filepath.Clean(rel)
	cur := dbRoot
	ownCur := false
	defer func() {
		if ownCur {
			_ = cur.Close()
		}
	}()
	for seg := range strings.SplitSeq(filepath.ToSlash(filepath.Dir(cleanRel)), "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return nil, svn.NewError(svn.ErrFSCorrupt, "transaction path "+rel+" has non-directory ancestor")
		}
		next, err := stepNoFollowSubRoot(cur, seg, rel)
		if err != nil {
			return nil, err
		}
		if ownCur {
			_ = cur.Close()
		}
		cur = next
		ownCur = true
	}
	info, statErr := cur.Lstat(filepath.Base(cleanRel))
	if statErr != nil {
		return nil, fmt.Errorf("stat %q in repository db: %w", rel, statErr)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, svn.NewError(svn.ErrFSCorrupt, "transaction path "+rel+" is a symlink")
	}
	return info, nil
}

func (t *Transaction) statDBRelative(rel string) (os.FileInfo, error) {
	dbRoot, err := os.OpenRoot(filepath.Join(t.filesystem.path, "db"))
	if err != nil {
		return nil, fmt.Errorf("open repository db root: %w", err)
	}
	info, statErr := lstatNoFollowDBRelative(dbRoot, rel)
	_ = dbRoot.Close()
	return info, statErr
}

func (t *Transaction) openDBRelativeWithCtx(done <-chan struct{}, ctxErr func() error, rel string) (*os.File, error) {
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
		f, retry, err := t.openDBRelativeOnce(rel, retries)
		if !retry {
			return f, err
		}
		if sleepErr := sleepMetadataRetry(done, ctxErr, &timer, &delay); sleepErr != nil {
			return nil, sleepErr
		}
	}
}

func (t *Transaction) openDBRelativeOnce(rel string, retries int) (*os.File, bool, error) {
	dbRoot, err := os.OpenRoot(filepath.Join(t.filesystem.path, "db"))
	if err != nil {
		return nil, false, fmt.Errorf("open repository db root: %w", err)
	}
	f, openErr := openNoFollowInRoot(dbRoot, rel, os.O_RDONLY)
	if openErr == nil {
		_ = dbRoot.Close()
		return f, false, nil
	}
	if errors.Is(openErr, svn.ErrFSCorrupt) {
		_ = dbRoot.Close()
		return nil, false, errNotRegularMetadataFile
	}
	if !errors.Is(openErr, os.ErrNotExist) {
		if st, stErr := dbRoot.Lstat(rel); stErr == nil && st.Mode()&os.ModeSymlink == 0 && !st.Mode().IsRegular() {
			_ = dbRoot.Close()
			return nil, false, errNotRegularMetadataFile
		}
	}
	_ = dbRoot.Close()
	if shouldRetryConfinedOpen(openErr, retries) {
		return nil, true, nil
	}
	return nil, false, fmt.Errorf("open %q in repository db: %w", rel, openErr)
}

// The changes log is append-only (transaction.c:1693-1733). Every successful
// tree edit appends a record, even when folding will cancel the change.
func (t *Transaction) statChanges() (os.FileInfo, error) {
	info, err := t.statDBRelative(t.txnFileRelative("changes"))
	if errors.Is(err, os.ErrNotExist) || err == nil && t.legacyChanges != nil && !os.SameFile(t.legacyChanges, info) {
		return nil, svn.ErrFSNoSuchTransaction
	}
	if err != nil {
		if errors.Is(err, svn.ErrFSCorrupt) {
			return nil, err
		}
		return nil, fmt.Errorf("stat transaction changes: %w", err)
	}
	return info, nil
}

func (t *Transaction) checkFresh() error {
	info, err := t.statChanges()
	if err != nil {
		return err
	}
	if info.Size() != t.changeSize {
		return svn.NewError(svn.ErrFSTxnOutOfDate, svn.ErrFSTxnOutOfDate.DefaultMessage()+": reopen transaction "+t.name)
	}
	return nil
}

func parseBase36SeqMaxExclusive(field []byte) (int64, bool) {
	if len(field) == 0 {
		return 0, false
	}
	const maxSeq = uint64(math.MaxInt64 - 1)
	var n uint64
	for _, b := range field {
		var digit uint64
		switch {
		case b >= '0' && b <= '9':
			digit = uint64(b - '0')
		case b >= 'a' && b <= 'z':
			digit = uint64(b-'a') + 10
		default:
			return 0, false
		}
		if n > (maxSeq-digit)/txnSequenceBase {
			return 0, false
		}
		n = n*txnSequenceBase + digit
	}
	return int64(n), true
}

// parseNextIDsBytes parses "<node_id> <copy_id>\n" (with an optional trailing
// NUL byte written by Subversion's svn_fs_fs__write_next_ids) in 0 heap
// allocations, matching Apache Subversion 1.15.0 libsvn_fs_fs/transaction.c:read_next_ids.
func parseNextIDsBytes(data []byte) (int64, int64, error) {
	trimmed := bytes.TrimSuffix(data, []byte{0})
	line, ok := bytes.CutSuffix(trimmed, []byte{'\n'})
	if !ok || bytes.IndexByte(line, 0) >= 0 || bytes.IndexByte(line, '\n') >= 0 {
		return 0, 0, svn.ErrFSCorrupt
	}
	nodeBytes, copyBytes, ok := bytes.Cut(line, []byte{' '})
	if !ok {
		return 0, 0, svn.ErrFSCorrupt
	}
	nextNode, nodeOK := parseBase36SeqMaxExclusive(nodeBytes)
	nextCopy, copyOK := parseBase36SeqMaxExclusive(copyBytes)
	if !nodeOK || !copyOK {
		return 0, 0, svn.ErrFSCorrupt
	}
	return nextNode, nextCopy, nil
}

func (t *Transaction) load(ctx context.Context) error {
	root, err := t.readMutable(ctx.Done(), ctx.Err, ID{Node: "0", Copy: "0", Revision: svn.InvalidRevnum})
	if err != nil {
		return err
	}
	if root.Kind != svn.NodeDir || root.Predecessor == nil {
		return svn.ErrFSCorrupt
	}
	t.base = root.Predecessor.Revision
	base, err := t.filesystem.revisionRoot(ctx, t.base)
	if err != nil {
		return err
	}
	// transaction.c:1354-1422 reserves node and copy IDs independently.
	data, err := t.readTxnFile(ctx.Done(), ctx.Err, "read next transaction IDs", t.txnFileRelative("next-ids"), maxTxnSmallFileBytes)
	if err != nil {
		return err
	}
	if t.nextNode, t.nextCopy, err = parseNextIDsBytes(data); err != nil {
		return err
	}
	t.persistedNextNode = t.nextNode
	t.persistedNextCopy = t.nextCopy
	if err = t.loadIndexesWithCtx(ctx.Done(), ctx.Err); err != nil {
		return err
	}
	t.root = &TxnRoot{transaction: t}
	data, err = t.readTxnFile(ctx.Done(), ctx.Err, "read transaction changes", t.txnFileRelative("changes"), maxTxnChangesBytes)
	if err != nil {
		return err
	}
	t.changeSize = int64(len(data))
	if _, err = readChanges(ctx, data, t.root); err != nil {
		return err
	}
	seen := make(map[ID]bool)
	var protoFile *os.File
	if t.protoSize > 0 {
		protoFile, err = t.openProtorevReadOnlyWithCtx(ctx.Done(), ctx.Err)
		if err != nil {
			return err
		}
		defer func() { _ = protoFile.Close() }()
	}
	state := &txnRestoreState{seen: seen, protoFile: protoFile}
	t.root.node, err = t.restoreNode(ctx, base, "/", "/", root, state, 0)
	return err
}

func (t *Transaction) openProtorevReadOnlyWithCtx(done <-chan struct{}, ctxErr func() error) (*os.File, error) {
	f, err := t.openDBRelativeWithCtx(done, ctxErr, t.protoRelative())
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		if errors.Is(err, errNotRegularMetadataFile) {
			return nil, svn.ErrFSCorrupt
		}
		return nil, fmt.Errorf("open transaction protorevision: %w", err)
	}
	return f, nil
}

type txnRestoreState struct {
	seen      map[ID]bool
	protoFile *os.File
}

func parseNodeID(value, txn string) (ID, error) {
	if txn != "" && strings.HasSuffix(value, ".t"+txn) {
		node, copyID, ok := strings.Cut(strings.TrimSuffix(value, ".t"+txn), ".")
		if !ok || !validTxnPart(node) || !validTxnPart(copyID) {
			return ID{}, svn.ErrFSCorrupt
		}
		return ID{Node: node, Copy: copyID, Revision: svn.InvalidRevnum}, nil
	}
	return ParseID(value)
}

func (t *Transaction) readMutable(done <-chan struct{}, ctxErr func() error, id ID) (NodeRevision, error) {
	data, err := t.readTxnFile(done, ctxErr, "read mutable node revision", t.txnFileRelative("node."+id.Node+"."+id.Copy), maxTxnNodeFileBytes)
	if err != nil {
		return NodeRevision{}, err
	}
	n, err := readNodeRevision(data, t.name)
	if err == nil && n.ID != id {
		return NodeRevision{}, svn.ErrFSCorrupt
	}
	return n, err
}

// Rebuild only the mutable subtree. Immutable descendants retain the source
// root and path so edits below a copy read the right predecessor.
// Tracking seen mutable node IDs and depth prevents stack overflow on corrupt
// cyclic .children graphs (mutable FSFS node-revs are strictly tree-shaped).
func (t *Transaction) restoreNode(ctx context.Context, base *Root, source, dest string, r NodeRevision, state *txnRestoreState, depth int) (*txnNode, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if depth > maxTxnTreeDepth || state.seen[r.ID] || r.CreatedPath != dest {
		return nil, svn.ErrFSCorrupt
	}
	state.seen[r.ID] = true
	if r.CopyFromRev.IsValid() {
		if r.Predecessor == nil {
			return nil, svn.ErrFSCorrupt
		}
		v, err := t.filesystem.revisionRoot(ctx, r.CopyFromRev)
		if err != nil {
			return nil, err
		}
		base, source = v, r.CopyFromPath
	}
	var pred NodeRevision
	var err error
	if r.Predecessor != nil {
		pred, err = t.filesystem.readNode(ctx, *r.Predecessor)
		if err != nil {
			return nil, err
		}
		if pred.Kind != r.Kind || pred.ID.Node != r.ID.Node {
			return nil, svn.ErrFSCorrupt
		}
	}
	n := newTxnNode(base, source, pred)
	n.kind, n.createdPath, n.dirty = r.Kind, dest, true
	if err = t.restoreNodeMetadataWithCtx(ctx.Done(), ctx.Err, n, &r); err != nil {
		return nil, err
	}
	if n.kind == svn.NodeFile {
		err = t.restoreFileText(n, r.Text, state.protoFile)
	} else {
		err = t.restoreDirText(ctx, n, r.Text, state, depth+1)
	}
	if err != nil {
		return nil, err
	}
	return n, nil
}

func sameCommittedRep(a, b *Representation) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Revision == b.Revision && a.Item == b.Item && a.Length == b.Length &&
		a.ExpandedSize == b.ExpandedSize && strings.EqualFold(a.MD5, b.MD5) && strings.EqualFold(a.SHA1, b.SHA1)
}

func (t *Transaction) restoreDirText(ctx context.Context, n *txnNode, rep *Representation, state *txnRestoreState, depth int) error {
	switch {
	case rep == nil:
		// Apache Subversion 1.15.0 libsvn_fs_fs/dag.c:make_entry leaves
		// data_rep == NULL on newly created empty directories until the first
		// set_entry call; an unmodified empty predecessor also has Text == nil.
		if !n.newNode && n.baseNode.Text != nil {
			return svn.ErrFSCorrupt
		}
		n.children = make(map[string]*txnNode)
		n.childrenReady = true
		return nil
	case !rep.Revision.IsValid():
		return t.restoreChildren(ctx, n, state, depth)
	default:
		if n.newNode || !sameCommittedRep(rep, n.baseNode.Text) {
			return svn.ErrFSCorrupt
		}
		return nil
	}
}

func (t *Transaction) restoreNodeMetadata(n *txnNode, r *NodeRevision) error {
	return t.restoreNodeMetadataWithCtx(nil, nil, n, r)
}

func (t *Transaction) restoreNodeMetadataWithCtx(done <-chan struct{}, ctxErr func() error, n *txnNode, r *NodeRevision) error {
	// tree.c:1208-1255: the clone may have its own copy ID even without copyfrom.
	n.mutableCopy = r.ID.Copy
	n.baseNode.CopyRootRev, n.baseNode.CopyRootPath = r.CopyRootRev, r.CopyRootPath
	n.copyFromRev, n.copyFromPath = r.CopyFromRev, r.CopyFromPath
	if strings.HasPrefix(r.ID.Copy, "_") {
		if !isLowerBase36(r.ID.Copy[1:]) {
			return svn.ErrFSCorrupt
		}
		id, err := strconv.ParseInt(r.ID.Copy[1:], txnSequenceBase, 64)
		if err != nil || id < 0 || id >= math.MaxInt64-1 {
			return svn.ErrFSCorrupt
		}
		// Older Go transactions shared the node and copy sequence.
		t.nextCopy = max(t.nextCopy, id+1)
	}
	if r.Predecessor == nil {
		if !strings.HasPrefix(r.ID.Node, "_") || !isLowerBase36(r.ID.Node[1:]) {
			return svn.NewError(svn.ErrFSCorrupt, svn.ErrFSCorrupt.DefaultMessage()+": invalid new node ID "+r.ID.Node)
		}
		id, err := strconv.ParseInt(r.ID.Node[1:], txnSequenceBase, 64)
		if err != nil || id < 0 || id >= t.nextNode {
			return svn.NewError(svn.ErrFSCorrupt, svn.ErrFSCorrupt.DefaultMessage()+": invalid new node ID "+r.ID.Node)
		}
		n.newNode = true
		n.temporaryID = r.ID.Node
		n.propsReady = true
		n.properties = make(svn.Props)
	}
	if r.Properties != nil && !r.Properties.Revision.IsValid() {
		rawProps, err := t.readTxnFile(done, ctxErr, "read transaction node properties", t.nodeRelative(n)+".props", t.nodePropsByteLimit())
		if err != nil {
			return err
		}
		var propSrc bytes.Reader
		propSrc.Reset(rawProps)
		n.properties, err = hashfile.Read(&propSrc)
		if err != nil {
			return err
		}
		n.propsReady, n.propsModified = true, true
		return nil
	}
	if !sameCommittedRep(r.Properties, n.baseNode.Properties) {
		return svn.ErrFSCorrupt
	}
	return nil
}

func (t *Transaction) restoreFileText(n *txnNode, rep *Representation, protoFile *os.File) error {
	if rep == nil {
		if !n.newNode && n.baseNode.Text != nil {
			return svn.ErrFSCorrupt
		}
		return nil
	}
	if previous := n.baseNode.Text; previous == nil || *rep != *previous || t.changes[n.createdPath].TextModified {
		n.text = rep
	}
	if rep.Revision.IsValid() {
		return nil
	}
	if rep.placeholder {
		return svn.ErrFSCorrupt
	}
	n.offset = rep.Item
	repEnd := t.protoSize
	logical := t.filesystem.format.Addressing == AddressingLogical
	if logical {
		if rep.Item < protoFirstDynamicItem || rep.Item-protoFirstDynamicItem >= int64(len(t.entries)) {
			return svn.ErrFSCorrupt
		}
		entry := t.entries[rep.Item-protoFirstDynamicItem]
		n.offset = entry.offset
		repEnd = entry.offset + entry.size
	}
	if err := validateProtorevRep(protoFile, n.offset, repEnd, t.protoSize, rep, logical); err != nil {
		return err
	}
	if rep.SHA1 != "" && t.filesystem.config.EnableRepSharing {
		if t.textReps == nil {
			t.textReps = make(map[string]repCandidate)
		}
		t.textReps[rep.SHA1] = repCandidate{rep: rep, offset: n.offset, end: repEnd}
	}
	return nil
}

// validateProtorevRep verifies the actual on-disk representation header
// (including multi-field based DELTA or whitespace-padded PLAIN headers),
// payload Length, and trailing ENDREP\n within [offset, repEnd). Because
// headerAt + LimitedReader{N: rep.Length} + ENDREP\n reads exactly
// headerLen + rep.Length + len(repTrailer) <= repEnd-offset bytes from the
// immutable indexed prefix of protorev, subsequent fileContents reads are
// strictly bounded within [offset, repEnd) and cannot cross entry boundaries.
func validateProtorevRep(protoFile *os.File, offset, repEnd, protoSize int64, rep *Representation, logical bool) error {
	if protoFile == nil || offset < 0 || rep.Length < 0 || repEnd > protoSize ||
		offset >= repEnd || repEnd-offset < minProtorevRepFraming || rep.Length > repEnd-offset-minProtorevRepFraming {
		return svn.ErrFSCorrupt
	}
	headerWindow := min(repEnd-offset, maxRepHeaderLineBytes)
	section := io.NewSectionReader(protoFile, offset, headerWindow)
	buffered := acquireRepBufReader(section)
	defer func() { releaseRepBufReader(buffered) }()
	line, err := buffered.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		releaseRepBufReader(buffered)
		buffered = nil
		if _, seekErr := section.Seek(0, io.SeekStart); seekErr == nil {
			wide := bufio.NewReaderSize(section, maxRepHeaderLineBytes)
			line, err = wide.ReadSlice('\n')
		}
	}
	if err != nil {
		return svn.ErrFSCorrupt
	}
	if _, err = parseRepresentationHeader(bytes.TrimSuffix(line, []byte("\n"))); err != nil {
		return err
	}
	headerLen := int64(len(line))
	trailerLen := int64(len(repTrailer))
	rem := repEnd - offset - headerLen
	if rem < trailerLen || rep.Length > rem-trailerLen {
		return svn.ErrFSCorrupt
	}
	if logical && rep.Length != rem-trailerLen {
		return svn.ErrFSCorrupt
	}
	var trailer [len(repTrailer)]byte
	trailerOff := offset + headerLen + rep.Length
	if _, err = protoFile.ReadAt(trailer[:], trailerOff); err != nil || string(trailer[:]) != repTrailer {
		return svn.ErrFSCorrupt
	}
	return nil
}

func (t *Transaction) restoreChildren(ctx context.Context, n *txnNode, state *txnRestoreState, depth int) error {
	entries, err := t.readChildren(ctx.Done(), ctx.Err, n)
	if err != nil {
		return err
	}
	n.children = make(map[string]*txnNode, len(entries))
	n.childrenReady, n.childrenWritten = true, true
	for name, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "" || name == "." || name == ".." || strings.IndexByte(name, '/') >= 0 || strings.IndexByte(name, 0) >= 0 {
			return svn.ErrFSCorrupt
		}
		child, err := t.restoreChild(ctx, n, name, entry, state, depth)
		if err != nil {
			return err
		}
		if child.kind != entry.kind {
			return svn.ErrFSCorrupt
		}
		n.children[name] = child
	}
	return nil
}

func (t *Transaction) restoreChild(ctx context.Context, parent *txnNode, name string, entry directoryEntry, state *txnRestoreState, depth int) (*txnNode, error) {
	if entry.id.Revision.IsValid() {
		return parent.immutableChild(name, entry), nil
	}
	rev, err := t.readMutable(ctx.Done(), ctx.Err, entry.id)
	if err != nil {
		return nil, err
	}
	return t.restoreNode(ctx, parent.base, path.Join(parent.basePath, name), path.Join(parent.createdPath, name), rev, state, depth)
}

func (t *Transaction) readChildren(done <-chan struct{}, ctxErr func() error, n *txnNode) (_ map[string]directoryEntry, err error) {
	// Stream directly from the open descriptor rather than imposing a whole-file
	// byte cap: updateChild appends incremental K/D records without compaction,
	// so a long add/delete history can exceed maxTxnNodeFileBytes while its live
	// map stays tiny, and hashfile bounds individual key/value record sizes.
	f, err := t.openDBRelativeWithCtx(done, ctxErr, t.nodeRelative(n)+".children")
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		if errors.Is(err, errNotRegularMetadataFile) {
			return nil, svn.ErrFSCorrupt
		}
		return nil, fmt.Errorf("open transaction directory entries: %w", err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("close transaction directory entries: %w", closeErr)
		}
	}()
	info, statErr := f.Stat()
	if statErr != nil {
		return nil, fmt.Errorf("stat transaction directory entries: %w", statErr)
	}
	if !info.Mode().IsRegular() {
		return nil, svn.ErrFSCorrupt
	}
	// cached_data.c:2603-2634. The initial hash ends at END; incremental K/D records end at EOF.
	reader := acquireRepBufReader(f)
	defer releaseRepBufReader(reader)
	values, err := hashfile.Read(reader)
	if err != nil {
		return nil, err
	}
	if _, peekErr := reader.Peek(1); peekErr == nil {
		values, err = hashfile.ReadIncremental(io.MultiReader(reader, strings.NewReader("END\n")), values)
		if err != nil {
			return nil, err
		}
	} else if !errors.Is(peekErr, io.EOF) {
		return nil, fmt.Errorf("read incremental transaction directory entries: %w", peekErr)
	}
	return directoryValues(values, t.name)
}

// index.c:746,1836; transaction.c:1787-1839. Proto indexes contain fixed
// width records, not the packed varints of a committed revision.
func (t *Transaction) loadIndexesWithCtx(done <-chan struct{}, ctxErr func() error) error {
	info, err := t.statDBRelative(t.protoRelative())
	if err != nil {
		if errors.Is(err, svn.ErrFSCorrupt) {
			return err
		}
		return fmt.Errorf("stat transaction protorevision: %w", err)
	}
	if !info.Mode().IsRegular() {
		return svn.ErrFSCorrupt
	}
	t.protoSize = info.Size()
	if t.filesystem.format.Addressing == AddressingPhysical {
		return nil
	}
	p, err := t.readTxnFile(done, ctxErr, "read physical-to-logical transaction index", t.txnFileRelative("index.p2l"), maxTxnIndexBytes)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(p) == 0 {
		t.protoSize = 0
		return nil
	}
	l, err := t.readTxnFile(done, ctxErr, "read logical-to-physical transaction index", t.txnFileRelative("index.l2p"), maxTxnIndexBytes)
	if err != nil {
		return err
	}
	rawItemIdx, err := t.readTxnFile(done, ctxErr, "read transaction item index", t.txnFileRelative(txnItemIdxFile), maxSmallMetadataBytes)
	if err != nil {
		return err
	}
	next, err := parseLeadingInt64(rawItemIdx)
	if err != nil {
		return svn.Wrap(svn.ErrFSCorrupt, "invalid transaction item index", err)
	}
	if len(l)%protoL2PEntrySize != 0 || next != protoFirstDynamicItem+int64(len(l)/protoL2PEntrySize) {
		return svn.ErrFSCorrupt
	}
	return t.decodeProtoIndexes(p, l)
}

func (t *Transaction) decodeProtoIndexes(p, l []byte) error {
	// Earlier Go writers used a 32-bit type and checksum plus 12 padding bytes.
	// Compute in int64 so entryCount * 48 cannot overflow on 32-bit platforms.
	entrySliceCap := len(l) / protoL2PEntrySize
	entryCount := int64(entrySliceCap)
	legacyBytes := entryCount*protoP2LEntrySize - int64(len(p))
	if legacyBytes < 0 || legacyBytes%protoLegacySizeDelta != 0 || legacyBytes/protoLegacySizeDelta > entryCount {
		return svn.ErrFSCorrupt
	}
	legacyEntries := int(legacyBytes / protoLegacySizeDelta)
	t.entries = make([]p2lEntry, 0, min(entrySliceCap, maxP2LInitialEntries))
	u := binary.LittleEndian.Uint64
	var end int64
	for len(p) > 0 {
		width := protoP2LEntrySize
		if len(t.entries) < legacyEntries {
			width = protoLegacyP2LSize
		}
		if len(p) < width || len(l) < protoL2PEntrySize {
			return svn.ErrFSCorrupt
		}
		item := int64(len(t.entries)) + protoFirstDynamicItem
		checksum := binary.LittleEndian.Uint32(p[width-protoP2LChecksumBack:])
		rawSize := u(p[protoP2LSizeOffset:])
		if rawSize == 0 || rawSize > math.MaxInt64 {
			return svn.ErrFSCorrupt
		}
		size := int64(rawSize)
		if size > t.protoSize-end {
			return svn.ErrFSIndexInconsistent
		}
		if u(p) != uint64(end) || binary.LittleEndian.Uint32(p[protoP2LKindOffset:]) != p2lFileRepresentation ||
			u(p[width-protoP2LItemBack:]) != uint64(item) || u(l) != uint64(end+1) || u(l[protoL2PItemOffset:]) != uint64(item) {
			return svn.ErrFSCorrupt
		}
		t.entries = append(t.entries, p2lEntry{offset: end, size: size, kind: p2lFileRepresentation, checksum: checksum, item: item})
		end += size
		p = p[width:]
		l = l[protoL2PEntrySize:]
	}
	if len(l) != 0 {
		return svn.ErrFSCorrupt
	}
	t.protoSize = end
	return nil
}

// transaction.c:371-414: trim an interrupted, unindexed append only on
// acquiring a writable protorev. Recheck the index under the writer lock.
func (t *Transaction) prepareProto(file *os.File, actual int64) error {
	return t.prepareProtoWithCtx(nil, nil, file, actual)
}

func (t *Transaction) prepareProtoWithCtx(done <-chan struct{}, ctxErr func() error, file *os.File, actual int64) error {
	if actual == t.protoSize {
		return nil
	}
	if actual < t.protoSize || t.filesystem.format.Addressing == AddressingPhysical {
		return svn.ErrFSIndexInconsistent
	}
	current := Transaction{filesystem: t.filesystem, name: t.name}
	if err := current.loadIndexesWithCtx(done, ctxErr); err != nil {
		return err
	}
	if current.protoSize != t.protoSize {
		return svn.ErrFSTxnOutOfDate
	}
	if err := file.Truncate(t.protoSize); err != nil {
		return fmt.Errorf("trim interrupted protorevision append: %w", err)
	}
	return nil
}
