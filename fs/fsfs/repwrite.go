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
	"math/bits"
	"os"
	"strconv"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
)

// libsvn_fs_fs/transaction.c:1971-2127 (shards_spanned, choose_delta_base).
func (t *Transaction) deltaBase(ctx context.Context, node *txnNode, props bool) (*Representation, error) {
	fs := t.filesystem
	count := node.baseNode.Count + 1
	walk := count & -count
	if node.newNode || walk <= 0 || walk > fs.config.MaxDeltificationWalk {
		return nil, nil
	}
	shardSize := svn.Revnum(max(1, fs.format.ShardSize))
	base, jumps, err := t.walkPredecessors(ctx, node.baseNode, walk, shardSize)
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
	if rep == nil || rep.ExpandedSize < 64 {
		return nil, nil
	}
	return fs.checkDeltaChain(rep, shardSize)
}

func (t *Transaction) walkPredecessors(ctx context.Context, base NodeRevision, walk int64, shardSize svn.Revnum) (NodeRevision, int, error) {
	last := t.base / shardSize
	jumps := 0
	for i := int64(0); i < walk; i++ {
		if err := ctx.Err(); err != nil {
			return NodeRevision{}, 0, errctx.Wrap("walk delta predecessors", err)
		}
		if i > 0 {
			if base.Predecessor == nil {
				return NodeRevision{}, 0, fmt.Errorf("%w: missing predecessor for %s", svn.ErrFSCorrupt, base.ID.String())
			}
			var err error
			base, err = t.filesystem.readNode(*base.Predecessor)
			if err != nil {
				return NodeRevision{}, 0, err
			}
		}
		if shard := base.ID.Revision / shardSize; shard != last {
			jumps++
			last = shard
		}
	}
	return base, jumps, nil
}

// Shared representations can have a different chain than the noderev.
func (fs *FS) checkDeltaChain(rep *Representation, shardSize svn.Revnum) (*Representation, error) {
	shards := 1
	last := rep.Revision / shardSize
	for r, n := rep, int64(1); r != nil; n++ {
		if n >= 2*fs.config.MaxLinearDeltification+2 || n >= maxRepresentationDepth {
			return nil, nil
		}
		if shard := r.Revision / shardSize; shard != last {
			last = shard
			shards++
			if shards >= 56 || 128<<shards >= rep.ExpandedSize {
				return nil, nil
			}
		}
		nextBase, err := fs.representationBase(r)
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
	header := "PLAIN\n"
	var base *Representation
	var err error
	if !plain {
		header = "DELTA\n"
		base, err = t.deltaBase(ctx, node, props)
		if err != nil {
			return nil, err
		}
		if base != nil {
			header = fmt.Sprintf("DELTA %d %d %d\n", base.Revision, base.Item, base.Length)
		}
	}
	if _, err = io.WriteString(out, header); err != nil {
		return nil, errctx.Wrap("write representation header", err)
	}
	data := &countingWriter{writer: out}
	sha := sha1.New()
	expanded := &countingWriter{writer: &contextWriter{ctx: ctx, writer: sha}}
	target := io.TeeReader(src, expanded)
	digest, err := t.writeRepPayload(ctx, plain, base, target, data)
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(out, "ENDREP\n"); err != nil {
		return nil, errctx.Wrap("write representation trailer", err)
	}
	rep := &Representation{Revision: svn.InvalidRevnum, Length: data.count, ExpandedSize: expanded.count, MD5: digest}
	if kind != p2lDirRepresentation && t.filesystem.format.Number >= 4 {
		rep.SHA1 = hex.EncodeToString(sha.Sum(nil))
		rep.Uniquifier = t.name + "/_" + strconv.FormatInt(t.nextNode, 36)
		t.nextNode++
	}
	return rep, nil
}

func (t *Transaction) writeRepPayload(ctx context.Context, plain bool, base *Representation, target io.Reader, data io.Writer) (string, error) {
	if plain {
		h := md5.New()
		if _, err := io.Copy(io.MultiWriter(data, h), target); err != nil {
			return "", errctx.Wrap("write plain representation", err)
		}
		return hex.EncodeToString(h.Sum(nil)), nil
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

// Do not roll back to protoSize until prepareProto has checked the on-disk indexes.
func (t *Transaction) openProtoForAppend() (*os.File, error) {
	f, err := os.OpenFile(t.protorevPath(), os.O_RDWR, 0)
	if err != nil {
		return nil, errctx.Wrap("open protorev for append", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, errctx.Wrap("stat protorev", err)
	}
	if err = t.prepareProto(f, info.Size()); err != nil {
		_ = f.Close()
		return nil, err
	}
	if _, err = f.Seek(t.protoSize, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, errctx.Wrap("seek to protorev end", err)
	}
	return f, nil
}

func (t *Transaction) appendText(ctx context.Context, node *txnNode, src io.Reader) (err error) {
	f, err := t.openProtoForAppend()
	if err != nil {
		return err
	}
	start := t.protoSize
	defer func() {
		if err != nil {
			err = errors.Join(err, f.Truncate(start))
		}
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	item := start
	logical := t.filesystem.format.Addressing == AddressingLogical
	if logical {
		item = int64(len(t.entries)) + 3
	}
	out := &countingWriter{writer: f}
	rep, err := t.encodeRep(ctx, node, p2lFileRepresentation, src, out)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return errctx.Wrap("append file text", err)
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
			return errctx.Wrap("discard duplicate file text", err)
		}
		node.text, node.offset = old.rep, old.offset
		return nil
	}
	rep.Item = item
	return t.recordText(f, node, fresh, logical)
}

// Publish the new text only after appending its indexes succeeds.
func (t *Transaction) recordText(f *os.File, node *txnNode, fresh repCandidate, logical bool) error {
	if logical {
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
		return errctx.Wrap("open protorev for reading", err)
	}
	h, err := headerAt(f, node.offset, t.protoSize, node.text)
	if err != nil {
		return err
	}
	return t.filesystem.expand(ctx, node.text, h, w)
}

func (b *commitBuilder) container(ctx context.Context, node *txnNode, kind uint64, content []byte) (*Representation, error) {
	var buf bytes.Buffer
	rep, err := b.transaction.encodeRep(ctx, node, kind, bytes.NewReader(content), &buf)
	if err != nil {
		return nil, err
	}
	if b.props != nil && kind != p2lDirRepresentation {
		fresh := repCandidate{rep: rep, props: content}
		old, err := b.transaction.sharedRep(ctx, fresh, b.props)
		if err != nil {
			return nil, err
		}
		if old.rep != nil && !old.rep.Revision.IsValid() {
			old.rep.Revision = b.revision
		}
		if old.rep != nil {
			return old.rep, nil
		}
		b.props[rep.SHA1] = fresh
	}
	rep.Revision = b.revision
	rep.Item = b.nextNumber()
	b.addItem(rep.Item, kind, buf.Bytes())
	return rep, nil
}
