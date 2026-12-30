package fsfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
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
	if rep == nil || rep.ExpandedSize < minDeltaBaseExpandedSize {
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
	for r, n := rep, int64(1); r != nil; n++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := tracker.visit(r); err != nil {
			return nil, err
		}
		if n >= 2*fs.config.MaxLinearDeltification+2 || n >= maxRepresentationDepth {
			return nil, nil
		}
		if shard := revShard(r.Revision, fs.format); shard != last {
			last = shard
			shards++
			if shards >= maxDeltaChainShards || (rep.ExpandedSize >= 0 && uint64(deltaChainShardSizeBase)<<uint(shards) >= uint64(rep.ExpandedSize)) {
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
	if _, err = out.Write(formatRepHeader(headerBuf[:0], plain, base)); err != nil {
		return nil, err
	}
	data := &countingWriter{writer: out}
	sha := sha1.New()
	expanded := &countingWriter{writer: &contextWriter{ctx: ctx, writer: sha}}
	target := io.TeeReader(src, expanded)
	digest, err := t.writeRepPayload(ctx, plain, base, target, data)
	if err != nil {
		return nil, err
	}
	if _, err = io.WriteString(out, repTrailer); err != nil {
		return nil, err
	}
	rep := &Representation{Revision: svn.InvalidRevnum, Length: data.count, ExpandedSize: expanded.count, MD5: digest}
	if kind != p2lDirRepresentation && t.filesystem.format.Number >= 4 {
		uniq, uniqErr := t.nextTempNodeID()
		if uniqErr != nil {
			return nil, uniqErr
		}
		var shaSum [sha1.Size]byte
		rep.SHA1 = hex.EncodeToString(sha.Sum(shaSum[:0]))
		rep.Uniquifier = t.name + "/" + uniq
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

func (t *Transaction) writeRepPayload(ctx context.Context, plain bool, base *Representation, target io.Reader, data io.Writer) (string, error) {
	if plain {
		h := md5.New()
		bufPtr, ok := fnvChecksumBufferPool.Get().(*[fnvChecksumChunkSize]byte)
		if !ok || bufPtr == nil {
			bufPtr = new([fnvChecksumChunkSize]byte)
		}
		_, copyErr := io.CopyBuffer(io.MultiWriter(data, h), target, bufPtr[:])
		fnvChecksumBufferPool.Put(bufPtr)
		if copyErr != nil {
			return "", copyErr
		}
		var mdSum [md5.Size]byte
		return hex.EncodeToString(h.Sum(mdSum[:0])), nil
	}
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
	sum, err := t.sendDelta(ctx, base, target, delta.NewSvndiffWriter(data, version, cfg.CompressionLevel))
	if err != nil {
		return "", err
	}
	return sum.Hex(), nil
}

func (t *Transaction) appendText(ctx context.Context, node *txnNode, src io.Reader) (err error) {
	f, err := os.OpenFile(t.protorevPath(), os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open protorev for append: %w", err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close protorev: %w", closeErr))
		}
	}()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat protorev: %w", err)
	}
	if err = t.prepareProto(f, info.Size()); err != nil {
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

func (t *Transaction) fileContents(ctx context.Context, node *txnNode, w io.Writer) error {
	if node.text == nil {
		return t.filesystem.writeRepresentation(ctx, node.baseNode.Text, w)
	}
	if node.text.Revision.IsValid() {
		return t.filesystem.writeRepresentation(ctx, node.text, w)
	}
	f, err := os.Open(t.protorevPath())
	if err != nil {
		return fmt.Errorf("open protorev for reading: %w", err)
	}
	h, err := headerAt(f, f.Close, node.offset, t.protoSize, node.text)
	if err != nil {
		return err
	}
	return t.filesystem.expand(ctx, node.text, h, w)
}

func (b *commitBuilder) container(ctx context.Context, node *txnNode, kind uint64, content []byte) (*Representation, error) {
	buf := acquireTxnScratchBuf()
	rep, err := b.transaction.encodeRep(ctx, node, kind, bytes.NewReader(content), buf)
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
