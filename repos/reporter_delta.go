package repos

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"slices"
	"strconv"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/fs/fsfs"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	// aprHashInitialMax and aprHashMultiplier match APR's INITIAL_MAX (15) and
	// DJBX33A hash multiplier (33) in apr_hash.c / libsvn_subr/hash.c.
	aprHashInitialMax      = 15
	aprHashMultiplier      = 33
	inlineReportKeyBuckets = 16

	entryPropCommittedRev  = "svn:entry:committed-rev"
	entryPropCommittedDate = "svn:entry:committed-date"
	entryPropLastAuthor    = "svn:entry:last-author"
	entryPropUUID          = "svn:entry:uuid"
	entryPropLock          = "svn:entry:lock-token"
)

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): get_revision_info
func (b *Report) revisionInfo(ctx context.Context, rev svn.Revnum) (reportRevInfo, error) {
	if info, ok := b.infos[rev]; ok {
		return info, nil
	}
	props, err := b.repo.fs.RevisionProps(ctx, rev)
	if err != nil {
		return reportRevInfo{}, err
	}
	info := reportRevInfo{
		rev:    strconv.AppendInt(nil, int64(rev), 10),
		date:   props[svnprops.Date],
		author: props[svnprops.Author],
	}
	if b.infos == nil {
		b.infos = make(map[svn.Revnum]reportRevInfo)
	} else if len(b.infos) >= maxReportRevInfoCache {
		clear(b.infos)
	}
	b.infos[rev] = info
	return info, nil
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): delta_proplists, delta_dirs
// APR enumerates hash buckets in ascending order (libsvn_subr/hash.c:
// hashfunc_compatible). Compute each key's DJBX33A bucket once and break ties
// lexicographically in a single sort pass, as for FSFS dirents.
func reportKeys[V any](entries map[string]V) []string {
	if len(entries) == 0 {
		return nil
	}
	if len(entries) == 1 {
		for key := range entries {
			return []string{key}
		}
	}
	mask := aprHashInitialMax
	for len(entries) > mask {
		mask = mask*2 + 1
	}
	type bucketedKey struct {
		bucket int
		key    string
	}
	var inline [inlineReportKeyBuckets]bucketedKey
	var items []bucketedKey
	if len(entries) <= len(inline) {
		items = inline[:0]
	} else {
		items = make([]bucketedKey, 0, len(entries))
	}
	for key := range entries {
		h := 0
		for i := range len(key) {
			h = h*aprHashMultiplier + int(key[i])
		}
		items = append(items, bucketedKey{bucket: h & mask, key: key})
	}
	slices.SortFunc(items, func(a, b bucketedKey) int {
		if c := cmp.Compare(a.bucket, b.bucket); c != 0 {
			return c
		}
		return cmp.Compare(a.key, b.key)
	})
	keys := make([]string, len(items))
	for i := range items {
		keys[i] = items[i].key
	}
	return keys
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): delta_proplists
func (b *Report) deltaProps(ctx context.Context, src fs.Root, from, to, token string, change func(context.Context, string, []byte) error) error {
	if err := b.revisionProps(ctx, from, to, change); err != nil {
		return err
	}
	if token != "" {
		if err := b.checkLockToken(ctx, to, token, change); err != nil {
			return err
		}
	}
	return sendPropDiffs(ctx, src, from, b.root, to, change)
}

func (b *Report) revisionProps(ctx context.Context, from, to string, change func(context.Context, string, []byte) error) error {
	rev, err := b.root.NodeCreatedRevision(ctx, to)
	if err != nil {
		return err
	}
	if !rev.IsValid() {
		return nil
	}
	info, err := b.revisionInfo(ctx, rev)
	if err != nil {
		return err
	}
	if err = change(ctx, entryPropCommittedRev, info.rev); err != nil {
		return err
	}
	if info.date != nil || from != "" {
		if err = change(ctx, entryPropCommittedDate, info.date); err != nil {
			return err
		}
	}
	if info.author != nil || from != "" {
		if err = change(ctx, entryPropLastAuthor, info.author); err != nil {
			return err
		}
	}
	return change(ctx, entryPropUUID, b.uuid)
}

func (b *Report) checkLockToken(ctx context.Context, to, token string, change func(context.Context, string, []byte) error) error {
	lock, err := b.repo.GetLock(ctx, to)
	if err != nil {
		return err
	}
	if lock == nil || lock.Token != token {
		return change(ctx, entryPropLock, nil)
	}
	return nil
}

// Ported from subversion/libsvn_subr/properties.c (1.15.0): svn_prop_diffs
func sendPropDiffs(ctx context.Context, src fs.Root, from string, root fs.Root, to string, change func(context.Context, string, []byte) error) error {
	var err error
	var old svn.Props
	if from != "" && src != nil {
		old, err = src.NodeProps(ctx, from)
		if err != nil {
			return err
		}
	}
	props, err := root.NodeProps(ctx, to)
	if err != nil || (len(old) == 0 && len(props) == 0) {
		return err
	}
	return emitPropDiffs(ctx, old, props, change)
}

func emitPropDiffs(ctx context.Context, old, props svn.Props, change func(context.Context, string, []byte) error) error {
	// svn_prop_diffs emits deletions and modifications before additions.
	for _, key := range reportKeys(old) {
		if err := ctx.Err(); err != nil {
			return err
		}
		value, exists := props[key]
		if exists && bytes.Equal(old[key], value) {
			continue
		}
		if err := change(ctx, key, value); err != nil {
			return err
		}
	}
	for _, key := range reportKeys(props) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, exists := old[key]; exists {
			continue
		}
		if err := change(ctx, key, props[key]); err != nil {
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
		return err
	}
	var base *svn.Checksum
	if from != "" {
		var unchanged bool
		base, unchanged, err = b.fileDeltaBase(ctx, src, from, to, sum)
		if err != nil {
			return err
		}
		if unchanged {
			return file.Close(ctx, sum)
		}
	} else {
		src = nil
	}
	if err := sendTextDelta(ctx, file, base, src, from, b.root, to, b.text); err != nil {
		return err
	}
	return file.Close(ctx, sum)
}

func (b *Report) fileDeltaBase(ctx context.Context, src fs.Root, from, to string, sum *svn.Checksum) (*svn.Checksum, bool, error) {
	base, err := src.FileChecksum(ctx, from, svn.ChecksumMD5)
	if err != nil {
		return nil, false, err
	}
	if base == nil || sum == nil || !base.Equal(*sum) {
		return base, false, nil
	}
	// FSFS file_text_rep_equal also checks SHA1 on an MD5 match.
	a, err := src.FileChecksum(ctx, from, svn.ChecksumSHA1)
	if err != nil {
		return nil, false, err
	}
	z, err := b.root.FileChecksum(ctx, to, svn.ChecksumSHA1)
	if err != nil {
		return nil, false, err
	}
	return base, a != nil && z != nil && a.Equal(*z), nil
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): delta_files
func sendTextDelta(ctx context.Context, file delta.FileEditor, base *svn.Checksum, src fs.Root, from string, root fs.Root, to string, send bool) error {
	handler, err := file.ApplyTextDelta(ctx, base)
	if err != nil || handler == nil {
		return err
	}
	if send {
		stream, streamErr := root.GetFileDelta(ctx, src, from, to)
		if streamErr != nil {
			return streamErr
		}
		if closer, ok := stream.(io.Closer); ok {
			// The read-only stream must outlive the handler; close only releases resources.
			defer func() { _ = closer.Close() }()
		}
		if err = sendReportWindows(ctx, stream, handler); err != nil {
			return err
		}
	}
	return handler.Close()
}

func sendReportWindows(ctx context.Context, stream delta.WindowReader, handler delta.WindowHandler) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		window, err := stream.NextWindow()
		if errors.Is(err, io.EOF) && !errors.Is(err, svn.ErrFSCorrupt) {
			return nil
		}
		if err != nil {
			return err
		}
		if err = handler.Window(window); err != nil {
			return err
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
		return nil, err
	}
	root, err := b.sourceRoot(ctx, rev)
	if err != nil {
		return nil, err
	}
	var source delta.CopySource
	if r, ok := root.(*fsfs.Root); ok {
		node, nodeErr := r.NodeRevisionAt(ctx, copied)
		if nodeErr != nil {
			return nil, nodeErr
		}
		source.Path, source.Rev = node.CopyFromPath, node.CopyFromRev
	} else {
		changes, changesErr := root.PathsChanged(ctx)
		if changesErr != nil {
			return nil, changesErr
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
		return file, nil, "", addErr
	}
	src, err := b.sourceRoot(ctx, source.Rev)
	if err != nil {
		return nil, nil, "", err
	}
	from := source.Path
	file, err := dir.AddFile(ctx, name, source)
	if err != nil {
		return nil, nil, "", err
	}
	// An in-memory editor has no working copy to resolve the copy base.
	if receiver, ok := file.(interface{ SetCopyBase([]byte, svn.Props) }); ok {
		props, err := src.NodeProps(ctx, from)
		if err != nil {
			return nil, nil, "", err
		}
		data, err := ReadFile(ctx, src, from)
		if err != nil {
			return nil, nil, "", err
		}
		receiver.SetCopyBase(data, props)
	}
	return file, src, from, nil
}
