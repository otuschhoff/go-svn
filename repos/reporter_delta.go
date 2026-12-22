package repos

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
)

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): get_revision_info
func (b *Report) revisionInfo(ctx context.Context, rev svn.Revnum) (svn.Props, error) {
	if info, ok := b.infos[rev]; ok {
		return info, nil
	}
	props, err := b.repo.fs.RevisionProps(ctx, rev)
	if err != nil {
		return nil, errctx.Wrap("read report revision properties", err)
	}
	info := svn.Props{"svn:date": props["svn:date"], "svn:author": props["svn:author"]}
	b.infos[rev] = info
	return info, nil
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): delta_proplists, delta_dirs
// APR enumerates hash buckets in ascending order (libsvn_subr/hash.c:
// hashfunc_compatible). Use name order to break ties, as for FSFS dirents.
func reportKeys[V any](entries map[string]V) []string {
	mask := 15
	for len(entries) > mask {
		mask = mask*2 + 1
	}
	bucket := func(key string) int {
		h := 0
		for i := 0; i < len(key); i++ {
			h = h*33 + int(key[i])
		}
		return h & mask
	}
	keys := slices.Sorted(maps.Keys(entries))
	slices.SortStableFunc(keys, func(a, c string) int { return cmp.Compare(bucket(a), bucket(c)) })
	return keys
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): delta_proplists
func (b *Report) deltaProps(ctx context.Context, src fs.Root, from, to, token string, change func(context.Context, string, []byte) error) error {
	if err := b.revisionProps(ctx, from, to, change); err != nil {
		return err
	}
	current, err := b.lockTokenCurrent(ctx, to, token)
	if err != nil {
		return err
	}
	if !current {
		if err = change(ctx, "svn:entry:lock-token", nil); err != nil {
			return err
		}
	}
	return sendPropDiffs(ctx, src, from, b.root, to, change)
}

func (b *Report) revisionProps(ctx context.Context, from, to string, change func(context.Context, string, []byte) error) error {
	rev, err := b.root.NodeCreatedRevision(ctx, to)
	if err != nil {
		return errctx.Wrap("read report node creation revision", err)
	}
	if !rev.IsValid() {
		return nil
	}
	if err = change(ctx, "svn:entry:committed-rev", fmt.Appendf(nil, "%d", rev)); err != nil {
		return err
	}
	info, err := b.revisionInfo(ctx, rev)
	if err != nil {
		return err
	}
	if date := info["svn:date"]; date != nil || from != "" {
		if err = change(ctx, "svn:entry:committed-date", date); err != nil {
			return err
		}
	}
	if author := info["svn:author"]; author != nil || from != "" {
		if err = change(ctx, "svn:entry:last-author", author); err != nil {
			return err
		}
	}
	return change(ctx, "svn:entry:uuid", []byte(b.uuid))
}

func (b *Report) lockTokenCurrent(ctx context.Context, to, token string) (bool, error) {
	if token == "" {
		return true, nil
	}
	lock, err := b.repo.GetLock(ctx, to)
	if err != nil {
		return false, err
	}
	return lock != nil && lock.Token == token, nil
}

// Ported from subversion/libsvn_subr/properties.c (1.15.0): svn_prop_diffs
func sendPropDiffs(ctx context.Context, src fs.Root, from string, root fs.Root, to string, change func(context.Context, string, []byte) error) error {
	var err error
	var old svn.Props
	if from != "" {
		old, err = src.NodeProps(ctx, from)
		if err != nil {
			return errctx.Wrap("read base node properties", err)
		}
	}
	props, err := root.NodeProps(ctx, to)
	if err != nil {
		return errctx.Wrap("read target node properties", err)
	}
	// svn_prop_diffs emits deletions and modifications before additions.
	for _, key := range reportKeys(old) {
		value, exists := props[key]
		if exists && bytes.Equal(old[key], value) {
			continue
		}
		if err = change(ctx, key, value); err != nil {
			return err
		}
	}
	for _, key := range reportKeys(props) {
		if _, exists := old[key]; exists {
			continue
		}
		if err = change(ctx, key, props[key]); err != nil {
			return err
		}
	}
	return nil
}

// The local RA passes zero for zero_copy_limit. Use the FS delta stream
// for all sizes rather than implementing the optional in-cache fast path.
//
// Ported from subversion/libsvn_repos/reporter.c (1.15.0): delta_files
func (b *Report) deltaFiles(ctx context.Context, file delta.FileEditor, src fs.Root, from, to, token string) error {
	if err := b.deltaProps(ctx, src, from, to, token, file.ChangeProp); err != nil {
		return err
	}
	sum, err := b.root.FileChecksum(ctx, to, svn.ChecksumMD5)
	if err != nil {
		return errctx.Wrap("read target MD5 checksum", err)
	}
	base, unchanged, err := b.fileDeltaBase(ctx, src, from, to, sum)
	if err != nil {
		return err
	}
	if !unchanged {
		if from == "" {
			src = nil
		}
		if err = sendTextDelta(ctx, file, base, src, from, b.root, to, b.text); err != nil {
			return err
		}
	}
	return file.Close(ctx, sum) //nolint:wrapcheck // Preserve the editor's checksum-verification error on close.
}

func (b *Report) fileDeltaBase(ctx context.Context, src fs.Root, from, to string, sum *svn.Checksum) (*svn.Checksum, bool, error) {
	if from == "" {
		return nil, false, nil
	}
	base, err := src.FileChecksum(ctx, from, svn.ChecksumMD5)
	if err != nil {
		return nil, false, errctx.Wrap("read base MD5 checksum", err)
	}
	if !base.Equal(*sum) {
		return base, false, nil
	}
	// FSFS file_text_rep_equal also checks SHA1 on an MD5 match.
	a, err := src.FileChecksum(ctx, from, svn.ChecksumSHA1)
	if err != nil {
		return nil, false, errctx.Wrap("read base SHA1 checksum", err)
	}
	z, err := b.root.FileChecksum(ctx, to, svn.ChecksumSHA1)
	if err != nil {
		return nil, false, errctx.Wrap("read target SHA1 checksum", err)
	}
	return base, a.Equal(*z), nil
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): delta_files
func sendTextDelta(ctx context.Context, file delta.FileEditor, base *svn.Checksum, src fs.Root, from string, root fs.Root, to string, send bool) error {
	handler, err := file.ApplyTextDelta(ctx, base)
	if err != nil || handler == nil {
		return err //nolint:wrapcheck // ApplyTextDelta can reject the base with an editor-specific error.
	}
	if send {
		stream, streamErr := root.GetFileDelta(ctx, src, from, to)
		if streamErr != nil {
			return errctx.Wrap("open file delta", streamErr)
		}
		if closer, ok := stream.(io.Closer); ok {
			// The read-only stream must outlive the handler; close only releases resources.
			defer func() { _ = closer.Close() }()
		}
		if err = sendReportWindows(ctx, stream, handler); err != nil {
			return err
		}
	}
	return handler.Close() //nolint:wrapcheck // Preserve the final editor callback's result.
}

func sendReportWindows(ctx context.Context, stream delta.WindowReader, handler delta.WindowHandler) error {
	for {
		if err := ctx.Err(); err != nil {
			return errctx.Wrap("send delta window", err)
		}
		window, err := stream.NextWindow()
		if errors.Is(err, io.EOF) && !errors.Is(err, svn.ErrFSCorrupt) {
			return nil
		}
		if err != nil {
			return errctx.Wrap("read delta window", err)
		}
		if err = handler.Window(window); err != nil {
			return err //nolint:wrapcheck // Replay and report callers receive the handler's stop error verbatim.
		}
	}
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): add_file_smartly
func (b *Report) fileCopySource(ctx context.Context, to string) (*delta.CopySource, error) {
	if !b.copyfrom {
		return nil, nil
	}
	copied, rev, err := b.root.ClosestCopy(ctx, to)
	if err != nil || copied != to || !rev.IsValid() {
		return nil, errctx.Wrap("find closest file copy", err)
	}
	root, err := b.sourceRoot(ctx, rev)
	if err != nil {
		return nil, err
	}
	var source delta.CopySource
	if r, ok := root.(*fsfs.Root); ok {
		node, nodeErr := r.NodeRevisionAt(ctx, copied)
		if nodeErr != nil {
			return nil, errctx.Wrap("read copy node revision", nodeErr)
		}
		source.Path, source.Rev = node.CopyFromPath, node.CopyFromRev
	} else {
		changes, changesErr := root.PathsChanged(ctx)
		if changesErr != nil {
			return nil, errctx.Wrap("read copy revision changes", changesErr)
		}
		change := changes[copied]
		source.Path, source.Rev = change.CopyFromPath, change.CopyFromRev
	}
	if source.Path == "" || !source.Rev.IsValid() {
		return nil, nil
	}
	allowed, err := b.checkAuth(ctx, source.Path)
	if err != nil || !allowed {
		return nil, err
	}
	return &source, nil
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): add_file_smartly
func (b *Report) addFileSmartly(ctx context.Context, dir delta.DirEditor, name, to string) (delta.FileEditor, fs.Root, string, error) {
	source, err := b.fileCopySource(ctx, to)
	if err != nil {
		return nil, nil, "", err
	}
	if source == nil {
		file, addErr := dir.AddFile(ctx, name, nil)
		return file, nil, "", addErr //nolint:wrapcheck // Pass a plain-add rejection back to the editor caller unchanged.
	}
	src, err := b.sourceRoot(ctx, source.Rev)
	if err != nil {
		return nil, nil, "", err
	}
	from := source.Path
	file, err := dir.AddFile(ctx, name, source)
	if err != nil {
		return nil, nil, "", err //nolint:wrapcheck // Preserve the copy-add callback error, not a storage error.
	}
	// An in-memory editor has no working copy to resolve the copy base.
	if receiver, ok := file.(interface{ SetCopyBase([]byte, svn.Props) }); ok {
		props, err := src.NodeProps(ctx, from)
		if err != nil {
			return nil, nil, "", errctx.Wrap("read file copy base properties", err)
		}
		data, err := ReadFile(ctx, src, from)
		if err != nil {
			return nil, nil, "", err
		}
		receiver.SetCopyBase(data, props)
	}
	return file, src, from, nil
}
