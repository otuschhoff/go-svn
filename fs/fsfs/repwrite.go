package fsfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"math/bits"
	"os"
	"strconv"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	// Delta-chain selection thresholds matching libsvn_fs_fs/transaction.c.
	minDeltaBaseExpandedSize = 64
	maxDeltaChainShards      = 56
	deltaChainShardSizeBase  = 128
)

func revShard(rev svn.Revnum, format Format) svn.Revnum {
	if format.Layout == LayoutLinear || format.ShardSize <= 0 {
		return 0
	}
	return rev / svn.Revnum(format.ShardSize)
}

// libsvn_fs_fs/transaction.c:1971-2127 (shards_spanned, choose_delta_base).
func (t *Transaction) deltaBase(ctx context.Context, node *txnNode, props bool) (*Representation, error) {
	fs := t.filesystem
	if !node.newNode && (node.baseNode.Count < 0 || node.baseNode.Count == math.MaxInt64) {
		return nil, svn.NewError(svn.ErrFSCorrupt, "invalid predecessor count")
	}
	if node.newNode {
		return nil, nil
	}
	count := node.baseNode.Count + 1
	walk := count & -count
	if walk <= 0 || walk > fs.config.MaxDeltificationWalk {
		return nil, nil
	}
	base, jumps, err := t.walkPredecessors(ctx, node.baseNode, walk)
	if err != nil {
		return nil, err
	}
	if walk < fs.config.MaxLinearDeltification && jumps < bits.Len64(uint64(walk)) {
		base = node.baseNode
	}
	rep := base.Text
	if props {
		rep = base.Properties
	}
	// Resolve pre-1.7 PLAIN representations whose on-disk expanded_size == 0
	// encodes rep.Length (Issue #3654, low_level.c:read_rep_offsets_body) so
	// choose_delta_base deltifies edits against legacy PLAIN bases >= 64 bytes.
	if rep == nil || rep.logicalExpandedSize() < minDeltaBaseExpandedSize {
		return nil, nil
	}
	return fs.checkDeltaChain(ctx, rep)
}

func (t *Transaction) walkPredecessors(ctx context.Context, base NodeRevision, walk int64) (NodeRevision, int, error) {
	format := t.filesystem.format
	last := revShard(t.base, format)
	jumps := 0
	for i := range walk {
		if err := ctx.Err(); err != nil {
			return NodeRevision{}, 0, err
		}
		if i > 0 {
			if base.Predecessor == nil {
				return NodeRevision{}, 0, svn.NewError(svn.ErrFSCorrupt, "missing predecessor for "+base.ID.String())
			}
			predID := *base.Predecessor
			if !predID.Revision.IsValid() || predID.Revision >= base.ID.Revision {
				return NodeRevision{}, 0, svn.NewError(svn.ErrFSCorrupt, "cyclic or future node predecessor "+predID.String())
			}
			var err error
			base, err = t.filesystem.readNode(ctx, predID)
			if err != nil {
				return NodeRevision{}, 0, err
			}
		}
		if shard := revShard(base.ID.Revision, format); shard != last {
			jumps++
			last = shard
		}
	}
	return base, jumps, nil
}

// Shared representations can have a different chain than the noderev.
func (fs *FS) checkDeltaChain(ctx context.Context, rep *Representation) (*Representation, error) {
	var tracker repChainTracker
	shards := 1
	last := revShard(rep.Revision, fs.format)
	expandedSize := rep.logicalExpandedSize()
	for r, n := rep, int64(1); r != nil; n++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := tracker.visit(r); err != nil {
			return nil, err
		}
		// Preserve negative MaxLinearDeltification rejection (2*neg+2 <= 0) while
		// guarding 2*MaxLinearDeltification+2 against signed int64 overflow on
		// large positive configurations; maxRepresentationDepth caps the walk.
		if fs.config.MaxLinearDeltification < 0 || n >= maxRepresentationDepth ||
			(fs.config.MaxLinearDeltification < maxRepresentationDepth && n >= 2*fs.config.MaxLinearDeltification+2) {
			return nil, nil
		}
		if shard := revShard(r.Revision, fs.format); shard != last {
			last = shard
			shards++
			if shards >= maxDeltaChainShards || (expandedSize >= 0 && uint64(deltaChainShardSizeBase)<<uint(shards) >= uint64(expandedSize)) {
				return nil, nil
			}
		}
		nextBase, err := fs.representationBase(ctx, r)
		if err != nil {
			return nil, err
		}
		r = nextBase
	}
	return rep, nil
}

const (
	maxRepDigestByteSize = sha1.Size
	uniquifierBufBytes   = 64
)

func releasePooledMD5(h hash.Hash) {
	if h != nil {
		h.Reset()
		repMD5Pool.Put(h)
	}
}

func releasePooledSHA1(h hash.Hash) {
	if h != nil {
		h.Reset()
		repSHA1Pool.Put(h)
	}
}

func formatHashLowerHex(h hash.Hash, digestBytes int) string {
	var sumBuf [maxRepDigestByteSize]byte
	sum := h.Sum(sumBuf[:0])
	var hexBuf [maxRepDigestByteSize * 2]byte
	for i := range digestBytes {
		b := sum[i]
		hexBuf[i*2] = lowerHexDigits[b>>4]
		hexBuf[i*2+1] = lowerHexDigits[b&0x0f]
	}
	return string(hexBuf[:digestBytes*2])
}

func (t *Transaction) nextRepUniquifier() (string, error) {
	if t.nextNode < 0 || t.nextNode >= math.MaxInt64-1 {
		return "", svn.NewError(svn.ErrFSCorrupt, "transaction node sequence overflow")
	}
	seq := t.nextNode
	t.nextNode++
	var stack [uniquifierBufBytes]byte
	buf := append(stack[:0], t.name...)
	buf = append(buf, '/', '_')
	buf = strconv.AppendInt(buf, seq, txnSequenceBase)
	return string(buf), nil
}

type repSourceTap struct {
	ctx      context.Context
	src      io.Reader
	sha      hash.Hash
	expanded int64
}

func (r *repSourceTap) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.src.Read(p)
	if n < 0 || n > len(p) {
		return 0, errInvalidReaderCount
	}
	if n > 0 {
		if r.expanded > math.MaxInt64-int64(n) {
			return 0, svn.NewError(svn.ErrFSCorrupt, "representation expanded size overflow")
		}
		r.expanded += int64(n)
		if r.sha != nil {
			_, _ = r.sha.Write(p[:n])
		}
	}
	return n, err
}

func writeExactBytes(out io.Writer, data []byte) error {
	nw, err := out.Write(data)
	if nw < 0 || nw > len(data) {
		return errInvalidWriterCount
	}
	if err != nil {
		return err
	}
	if nw != len(data) {
		return io.ErrShortWrite
	}
	return nil
}

// libsvn_fs_fs/transaction.c: txdelta_to_svndiff, rep_write_get_baton,
// rep_write_contents_close and write_container_delta_rep.
func (t *Transaction) encodeRep(ctx context.Context, node *txnNode, kind uint64, src io.Reader, out io.Writer) (*Representation, error) {
	cfg := t.filesystem.config
	props := kind == p2lFileProperties || kind == p2lDirProperties
	plain := props && !cfg.EnablePropsDeltification || kind == p2lDirRepresentation && !cfg.EnableDirDeltification
	var base *Representation
	var err error
	if !plain {
		base, err = t.deltaBase(ctx, node, props)
		if err != nil {
			return nil, err
		}
	}
	var headerBuf [64]byte
	if err = writeExactBytes(out, formatRepHeader(headerBuf[:0], plain, base)); err != nil {
		return nil, err
	}
	// Apache Subversion 1.15.0 libsvn_fs_fs/transaction.c:digests_final omits
	// SHA-1 on directory representations and pre-format-4 repositories.
	needSHA1 := kind != p2lDirRepresentation && t.filesystem.format.Number >= 4
	var sha hash.Hash
	if needSHA1 {
		sha = acquireRepHash(&repSHA1Pool, sha1.New)
		defer releasePooledSHA1(sha)
	}
	var (
		digest       string
		payloadBytes int64
		expandedSize int64
	)
	if plain {
		digest, payloadBytes, expandedSize, err = writePlainRepPayload(ctx, src, out, sha)
	} else {
		digest, payloadBytes, expandedSize, err = t.writeDeltaRepPayload(ctx, base, src, out, sha)
	}
	if err != nil {
		return nil, err
	}
	if err = writeExactBytes(out, []byte(repTrailer)); err != nil {
		return nil, err
	}
	rep := &Representation{Revision: svn.InvalidRevnum, Length: payloadBytes, ExpandedSize: expandedSize, MD5: digest}
	if needSHA1 {
		uniq, uniqErr := t.nextRepUniquifier()
		if uniqErr != nil {
			return nil, uniqErr
		}
		rep.SHA1 = formatHashLowerHex(sha, sha1.Size)
		rep.Uniquifier = uniq
	}
	return rep, nil
}

func formatRepHeader(dst []byte, plain bool, base *Representation) []byte {
	if plain {
		return append(dst, "PLAIN\n"...)
	}
	if base == nil {
		return append(dst, "DELTA\n"...)
	}
	dst = append(dst, "DELTA "...)
	dst = strconv.AppendInt(dst, int64(base.Revision), 10)
	dst = append(dst, ' ')
	dst = strconv.AppendInt(dst, base.Item, 10)
	dst = append(dst, ' ')
	dst = strconv.AppendInt(dst, base.Length, 10)
	return append(dst, '\n')
}

func writePlainRepPayload(ctx context.Context, src io.Reader, out io.Writer, sha hash.Hash) (string, int64, int64, error) {
	md := acquireRepHash(&repMD5Pool, md5.New)
	defer releasePooledMD5(md)
	bufPtr, ok := fnvChecksumBufferPool.Get().(*[fnvChecksumChunkSize]byte)
	if !ok || bufPtr == nil {
		bufPtr = new([fnvChecksumChunkSize]byte)
	}
	defer fnvChecksumBufferPool.Put(bufPtr)
	buf := bufPtr[:]
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return "", 0, 0, err
		}
		n, readErr := src.Read(buf)
		if n < 0 || n > len(buf) {
			return "", 0, 0, errInvalidReaderCount
		}
		if n > 0 {
			if err := appendPlainRepChunk(buf[:n], out, md, sha, &written); err != nil {
				return "", 0, 0, err
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return "", 0, 0, readErr
		}
	}
	return formatHashLowerHex(md, md5.Size), written, written, nil
}

func appendPlainRepChunk(chunk []byte, out io.Writer, md, sha hash.Hash, written *int64) error {
	_, _ = md.Write(chunk)
	if sha != nil {
		_, _ = sha.Write(chunk)
	}
	nw, writeErr := out.Write(chunk)
	if nw < 0 || nw > len(chunk) {
		return errInvalidWriterCount
	}
	if *written > math.MaxInt64-int64(nw) {
		return svn.NewError(svn.ErrFSCorrupt, "representation size overflow")
	}
	*written += int64(nw)
	if writeErr != nil {
		return writeErr
	}
	if nw != len(chunk) {
		return io.ErrShortWrite
	}
	return nil
}

func (t *Transaction) writeDeltaRepPayload(ctx context.Context, base *Representation, src io.Reader, out io.Writer, sha hash.Hash) (string, int64, int64, error) {
	cfg := t.filesystem.config
	var version int
	switch cfg.Compression {
	case CompressionNone:
		version = 0
	case CompressionZlib:
		version = 1
	case CompressionLZ4:
		version = 2
	}
	tap := &repSourceTap{ctx: ctx, src: src, sha: sha}
	data := &countingWriter{writer: out}
	sum, err := t.sendDelta(ctx, base, tap, delta.NewSvndiffWriter(data, version, cfg.CompressionLevel))
	if err != nil {
		return "", 0, 0, err
	}
	return sum.Hex(), data.count, tap.expanded, nil
}

func (t *Transaction) openProtorevWritable(ctx context.Context, flag int) (*os.File, os.FileInfo, error) {
	f, info, err := openDBRootFileWithRetry(ctx.Done(), ctx.Err, t.filesystem, t.protoRelative(), flag)
	if err != nil {
		if errors.Is(err, errNotRegularMetadataFile) {
			return nil, nil, svn.NewError(svn.ErrFSCorrupt, "transaction protorevision is not a regular file")
		}
		return nil, nil, err
	}
	return f, info, nil
}

func (t *Transaction) appendText(ctx context.Context, node *txnNode, src io.Reader) (err error) {
	f, info, err := t.openProtorevWritable(ctx, os.O_RDWR)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, svn.ErrFSCorrupt) {
			return err
		}
		return fmt.Errorf("open protorev for append: %w", err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close protorev: %w", closeErr))
		}
	}()
	if err = t.prepareProtoWithCtx(ctx.Done(), ctx.Err, f, info.Size()); err != nil {
		return err
	}
	start := t.protoSize
	if _, err = f.Seek(start, io.SeekStart); err != nil {
		return fmt.Errorf("seek to protorev offset %d: %w", start, err)
	}
	// Only roll back an append after prepareProto has validated the indexes.
	if err = t.writeText(ctx, f, node, src); err != nil {
		if truncateErr := f.Truncate(start); truncateErr != nil {
			err = errors.Join(err, fmt.Errorf("restore protorev to %d bytes: %w", start, truncateErr))
		}
	}
	return err
}

func (t *Transaction) writeText(ctx context.Context, f *os.File, node *txnNode, src io.Reader) error {
	start := t.protoSize
	out := &countingWriter{writer: f}
	rep, err := t.encodeRep(ctx, node, p2lFileRepresentation, src, out)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if out.count < 0 || start > math.MaxInt64-out.count {
		return svn.NewError(svn.ErrFSCorrupt, "protorev offset overflow")
	}
	fresh := repCandidate{rep: rep, offset: start, end: start + out.count}
	var old repCandidate
	if t.filesystem.config.EnableRepSharing {
		old, err = t.sharedRep(ctx, fresh, nil)
		if err != nil {
			return err
		}
	}
	if old.rep != nil {
		if err = f.Truncate(start); err != nil {
			return fmt.Errorf("discard duplicate file text at offset %d: %w", start, err)
		}
		node.text, node.offset = old.rep, old.offset
		return nil
	}
	return t.recordText(f, node, fresh)
}

// Publish the new text only after its indexes have been appended.
func (t *Transaction) recordText(f *os.File, node *txnNode, fresh repCandidate) error {
	fresh.rep.Item = fresh.offset
	if t.filesystem.format.Addressing == AddressingLogical {
		if int64(len(t.entries)) > math.MaxInt64-protoFirstDynamicItem {
			return svn.NewError(svn.ErrFSCorrupt, "protorev item index overflow")
		}
		fresh.rep.Item = int64(len(t.entries)) + protoFirstDynamicItem
		size := fresh.end - fresh.offset
		checksum, err := fnv1a32x4Reader(f, fresh.offset, size)
		if err != nil {
			return err
		}
		entry := p2lEntry{offset: fresh.offset, size: size, item: fresh.rep.Item, kind: p2lFileRepresentation, checksum: checksum}
		if err = t.appendIndexes(entry); err != nil {
			return err
		}
		t.entries = append(t.entries, entry)
	}
	node.text = fresh.rep
	node.offset = fresh.offset
	t.protoSize = fresh.end
	if t.filesystem.config.EnableRepSharing {
		if t.textReps == nil {
			t.textReps = make(map[string]repCandidate)
		}
		t.textReps[fresh.rep.SHA1] = fresh
	}
	return nil
}

func (t *Transaction) openProtorevHeaderAt(offset, end int64, rep *Representation) (representationHeader, error) {
	return t.openProtorevHeaderAtWithCtx(nil, nil, offset, end, rep)
}

func (t *Transaction) openProtorevHeaderAtWithCtx(done <-chan struct{}, ctxErr func() error, offset, end int64, rep *Representation) (representationHeader, error) {
	f, err := t.openProtorevReadOnlyWithCtx(done, ctxErr)
	if err != nil {
		return representationHeader{}, err
	}
	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return representationHeader{}, fmt.Errorf("stat transaction protorevision: %w", statErr)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return representationHeader{}, svn.ErrFSCorrupt
	}
	return headerAt(f, f.Close, offset, end, rep)
}

func (t *Transaction) fileContents(ctx context.Context, node *txnNode, w io.Writer) error {
	if node.text == nil {
		return t.filesystem.writeRepresentation(ctx, node.baseNode.Text, w)
	}
	if node.text.Revision.IsValid() {
		return t.filesystem.writeRepresentation(ctx, node.text, w)
	}
	h, err := t.openProtorevHeaderAtWithCtx(ctx.Done(), ctx.Err, node.offset, t.protoSize, node.text)
	if err != nil {
		return err
	}
	return t.filesystem.expand(ctx, node.text, h, w)
}

func (b *commitBuilder) container(ctx context.Context, node *txnNode, kind uint64, content []byte) (*Representation, error) {
	buf := acquireTxnScratchBuf()
	var src bytes.Reader
	src.Reset(content)
	rep, err := b.transaction.encodeRep(ctx, node, kind, &src, buf)
	if err != nil {
		releaseTxnScratchBuf(buf)
		return nil, err
	}
	if b.props != nil && kind != p2lDirRepresentation {
		fresh := repCandidate{rep: rep, props: content}
		old, err := b.transaction.sharedRep(ctx, fresh, b.props)
		if err != nil {
			releaseTxnScratchBuf(buf)
			return nil, err
		}
		if old.rep != nil && !old.rep.Revision.IsValid() {
			old.rep.Revision = b.revision
		}
		if old.rep != nil {
			releaseTxnScratchBuf(buf)
			return old.rep, nil
		}
		fresh.props = bytes.Clone(content)
		b.props[rep.SHA1] = fresh
	}
	rep.Revision = b.revision
	rep.Item = b.nextNumber()
	b.addItem(rep.Item, kind, detachTxnScratchBytes(buf))
	return rep, nil
}
