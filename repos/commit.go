package repos

import (
	"bytes"
	"cmp"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"errors"
	"fmt"
	"hash"
	"hash/fnv"
	"maps"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/fsaccess"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// CommitOptions specifies the editor's repository paths, transaction properties,
// lock handling and callbacks for authorization and successful publication.
type CommitOptions struct {
	BasePath      string
	RepositoryURL string
	Properties    svn.Props
	LockTokens    map[string]string
	KeepLocks     bool
	Callback      func(*ra.CommitInfo) error
	// Authz checks absolute repository paths, or "" for access anywhere.
	// A nil callback allows all access.
	Authz func(ctx context.Context, path string, write, recursive bool) (bool, error)
}

type commitEditor struct {
	repository  *Repository
	transaction fs.Txn
	root        fs.TxnRoot
	baseRoot    fs.Root
	options     CommitOptions
	base        svn.Revnum
	done        bool
	added       map[string]bool
}

type commitDir struct {
	editor       *commitEditor
	nodePath     string
	base         svn.Revnum
	checkedWrite bool
	copied       bool // or below a copied directory
}

type commitFile struct {
	editor       *commitEditor
	nodePath     string
	checkedWrite bool
}

// Ported from libsvn_repos/commit.c: check_authz.
func (options *CommitOptions) checkAuthz(ctx context.Context, name string, write, recursive bool) error {
	if options.Authz == nil {
		return nil
	}
	allowed, err := options.Authz(ctx, name, write, recursive)
	if err != nil || allowed {
		return err
	}
	if write {
		return svn.ErrAuthzUnwritable
	}
	return svn.ErrAuthzUnreadable
}

const (
	txnPropPrefix       = "svn:txn-"
	wcPropPrefix        = "svn:wc:"
	entryPropPrefix     = "svn:entry:"
	svnPropPrefix       = "svn:"
	commitHookStart     = "start-commit"
	commitHookPre       = "pre-commit"
	commitHookPost      = "post-commit"
	hookLockStdinHeader = "LOCK-TOKENS:\n"
	hookLockUnsafeASCII = " \"<>\\^`{|}"
	upperHexDigits      = "0123456789ABCDEF"
	hookLockEscapeExtra = 2 // "%XX" adds 2 bytes over the original ASCII byte
	hookLockEntryDelim  = 2 // "|" + "\n"
	stackCommitKeySlots = 16

	commitMergeinfoLeadingSpace = " \t\v\f\r"
	maxCommitMergeRevDigits     = 10      // svn_revnum_parse in libsvn_subr/types.c
	maxCommitMergeRangesPerLine = 1 << 17 // 131,072 disjoint ranges per line
	inlineCommitMergeRangeSlots = 8
)

type commitMergeRange struct {
	start       int32
	end         int32
	inheritable bool
}

func sortedMapKeys[V any](m map[string]V, scratch *[stackCommitKeySlots]string) []string {
	keys := scratch[:0]
	if len(m) > len(scratch) {
		keys = make([]string, 0, len(m))
	}
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// ValidateNodeWriteProp validates a node property write in the exact order of
// Apache Subversion 1.15.0 libsvn_repos/fs-wrap.c:svn_repos_fs_change_node_prop:
//
//  1. For non-nil svn:mergeinfo values, reject embedded NUL terminators and
//     invalid mergeinfo syntax with ErrMergeinfoParseError (E200020) BEFORE
//     generic UTF-8/LF validation so combined NUL/syntax + CRLF/UTF-8 inputs
//     report E200020 rather than E125005/E125017.
//  2. Delegate to ValidateWriteProp for property-name checks, non-regular
//     svn:wc:*/svn:entry:* rejection (allowing nil deletions), UTF-8 and LF-only
//     svn:* checks, and svn:date syntax validation.
func ValidateNodeWriteProp(ctx context.Context, nodePath, name string, value []byte) error {
	ctx = nonNilCoreCtx(ctx)
	if name != svnprops.Mergeinfo || value == nil {
		return ValidateWriteProp(name, value)
	}
	if nodePath == "" {
		nodePath = "/"
	}
	if bytes.IndexByte(value, 0) >= 0 {
		return svn.NewError(svn.ErrMergeinfoParseError, fmt.Sprintf("Commit rejected because mergeinfo on '%s' contains unexpected string terminator", nodePath))
	}
	if err := validateCommitMergeinfoBytes(ctx, value); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return svn.Wrap(svn.ErrMergeinfoParseError, fmt.Sprintf("Commit rejected because mergeinfo on '%s' is syntactically invalid", nodePath), err)
	}
	return ValidateWriteProp(name, value)
}

func validateCommitMergeinfoBytes(ctx context.Context, value []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(value) == 0 {
		return nil
	}
	var inline [inlineCommitMergeRangeSlots]commitMergeRange
	ranges := inline[:0]
	for rest := value; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, after, hadLF := bytes.Cut(rest, []byte{'\n'})
		var err error
		ranges, err = validateCommitMergeinfoLine(ctx, line, hadLF, ranges[:0])
		if err != nil {
			return err
		}
		if !hadLF || len(after) == 0 {
			return nil
		}
		rest = after
	}
}

func hasCommitMergeinfoDotSegment(rawPath []byte) bool {
	for rem := rawPath; ; {
		seg, rest, more := bytes.Cut(rem, []byte{'/'})
		if len(seg) == 1 && seg[0] == '.' || len(seg) == 2 && seg[0] == '.' && seg[1] == '.' {
			return true
		}
		if !more {
			return false
		}
		rem = rest
	}
}

func validateCommitMergeinfoLine(ctx context.Context, line []byte, hadLF bool, dst []commitMergeRange) ([]commitMergeRange, error) {
	// libsvn_subr/mergeinfo.c:579-621 permits a trailing comma immediately before
	// LF (e.g. "/trunk:1,\n"), while rejecting trailing commas at EOF or before CR.
	// CR is intentionally not stripped here: Apache's parse_revlist rejects '\r'
	// in rangelists with E200020 before validate_prop's E125017 LF check runs.
	if hadLF && len(line) > 0 && line[len(line)-1] == ',' {
		line = line[:len(line)-1]
	}
	sep := bytes.LastIndexByte(line, ':')
	if sep < 0 {
		return dst, svn.NewError(svn.ErrMergeinfoParseError, "Pathname not terminated by ':'")
	}
	rawPath, rawRanges := line[:sep], line[sep+1:]
	if bytes.IndexByte(rawPath, 0) >= 0 || hasCommitMergeinfoDotSegment(rawPath) {
		return dst, svn.NewError(svn.ErrMergeinfoParseError, "invalid mergeinfo path")
	}
	return appendCommitRangelist(ctx, dst, rawRanges, maxCommitMergeRangesPerLine)
}

func appendCommitRangelist(ctx context.Context, dst []commitMergeRange, rawRanges []byte, limit int) ([]commitMergeRange, error) {
	rawRanges = bytes.TrimLeft(rawRanges, commitMergeinfoLeadingSpace)
	if len(rawRanges) == 0 {
		return dst, svn.NewError(svn.ErrMergeinfoParseError, "empty rangelist")
	}
	for rem := rawRanges; ; {
		if err := ctx.Err(); err != nil {
			return dst, err
		}
		field, rest, more := bytes.Cut(rem, []byte{','})
		next, err := parseCommitMergeRange(field)
		if err != nil {
			return dst, err
		}
		dst, err = pushCommitMergeRange(ctx, dst, next, limit)
		if err != nil {
			return dst, err
		}
		if !more {
			break
		}
		rem = rest
	}
	dst, err := compactCommitMergeRanges(ctx, dst)
	if err != nil {
		return dst, err
	}
	if len(dst) > limit {
		return dst, svn.NewError(svn.ErrMergeinfoParseError, "mergeinfo rangelist exceeds maximum range limit")
	}
	return dst, nil
}

// pushCommitMergeRange coalesces repeated/adjacent same-inheritance ranges
// inline (keeping "1,1,1,..." O(1) memory) and amortizes compaction using a
// 2*limit staging watermark: each compaction shrinks dst to <= limit (or
// rejects overflow), guaranteeing at least limit new inputs between
// compactions and O(N log M) worst-case time even on near-budget alternating
// duplicates.
func pushCommitMergeRange(ctx context.Context, dst []commitMergeRange, next commitMergeRange, limit int) ([]commitMergeRange, error) {
	if len(dst) > 0 {
		last := &dst[len(dst)-1]
		if next.start < last.end && last.start < next.end && next.inheritable != last.inheritable {
			return nil, svn.NewError(svn.ErrMergeinfoParseError, "overlapping revision ranges with different inheritance types")
		}
		if next.inheritable == last.inheritable && next.start <= last.end && last.start <= next.end {
			last.start = min(last.start, next.start)
			last.end = max(last.end, next.end)
			return dst, nil
		}
	}
	dst = append(dst, next)
	if limit <= 0 || len(dst) >= limit && len(dst)-limit >= limit {
		var err error
		dst, err = compactCommitMergeRanges(ctx, dst)
		if err != nil {
			return nil, err
		}
		if len(dst) > limit {
			return nil, svn.NewError(svn.ErrMergeinfoParseError, "mergeinfo rangelist exceeds maximum range limit")
		}
	}
	return dst, nil
}

func parseCommitMergeRange(field []byte) (commitMergeRange, error) {
	inheritable := len(field) == 0 || field[len(field)-1] != '*'
	trimmed := field
	if !inheritable {
		trimmed = field[:len(field)-1]
	}
	first, last, paired := bytes.Cut(trimmed, []byte{'-'})
	start, ok := parseCommitMergeRev(first)
	if !ok {
		return commitMergeRange{}, svn.NewError(svn.ErrMergeinfoParseError, fmt.Sprintf("Could not parse mergeinfo string '%s'", first))
	}
	end := start
	if paired {
		end, ok = parseCommitMergeRev(last)
		if !ok {
			return commitMergeRange{}, svn.NewError(svn.ErrMergeinfoParseError, fmt.Sprintf("Could not parse mergeinfo string '%s'", last))
		}
		if end <= start {
			return commitMergeRange{}, svn.NewError(svn.ErrMergeinfoParseError, fmt.Sprintf("Unable to parse reversed revision range '%s'", trimmed))
		}
	}
	return commitMergeRange{start: start - 1, end: end, inheritable: inheritable}, nil
}

func parseCommitMergeRev(field []byte) (int32, bool) {
	if len(field) == 0 || len(field) > maxCommitMergeRevDigits {
		return 0, false
	}
	var n int64
	for _, b := range field {
		if b < '0' || b > '9' {
			return 0, false
		}
		n = n*10 + int64(b-'0')
	}
	if n <= 0 || n > math.MaxInt32 {
		return 0, false
	}
	return int32(n), true
}

func compactCommitMergeRanges(ctx context.Context, ranges []commitMergeRange) ([]commitMergeRange, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ranges) < 2 {
		return ranges, nil
	}
	slices.SortFunc(ranges, func(a, b commitMergeRange) int {
		return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.end, b.end))
	})
	var maxInh, maxNonInh int32
	out := ranges[:0]
	for _, r := range ranges {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if r.inheritable {
			if maxNonInh > r.start {
				return nil, svn.NewError(svn.ErrMergeinfoParseError, "overlapping revision ranges with different inheritance types")
			}
			maxInh = max(maxInh, r.end)
		} else {
			if maxInh > r.start {
				return nil, svn.NewError(svn.ErrMergeinfoParseError, "overlapping revision ranges with different inheritance types")
			}
			maxNonInh = max(maxNonInh, r.end)
		}
		if n := len(out); n > 0 && out[n-1].inheritable == r.inheritable && r.start <= out[n-1].end {
			out[n-1].end = max(out[n-1].end, r.end)
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

// ValidateWriteProp checks client properties (libsvn_repos/fs-wrap.c:206-263).
func ValidateWriteProp(name string, value []byte) error {
	if name == "" || strings.ContainsRune(name, 0) {
		return svn.ErrIncorrectParams
	}
	if value == nil || !strings.HasPrefix(name, svnPropPrefix) {
		return nil
	}
	if strings.HasPrefix(name, wcPropPrefix) || strings.HasPrefix(name, entryPropPrefix) {
		return svn.NewError(svn.ErrReposBadArgs, fmt.Sprintf("Storage of non-regular property '%s' is disallowed through the repository interface, and could indicate a bug in your client", name))
	}
	if !utf8.Valid(value) {
		return svn.NewError(svn.ErrBadPropertyValue, fmt.Sprintf("Cannot accept '%s' property because it is not encoded in UTF-8", name))
	}
	if bytes.IndexByte(value, '\r') >= 0 {
		return svn.Wrap(svn.ErrBadPropertyValue, "Invalid property value", svn.NewError(svn.ErrBadPropertyValueEol, fmt.Sprintf("Cannot accept non-LF line endings in '%s' property", name)))
	}
	if name == svnprops.Date {
		// libsvn_subr/time.c:145-169 stops at Z; dumps can include a trailing LF.
		if z := bytes.IndexByte(value, 'Z'); z >= 0 {
			value = value[:z+1]
		}
		if _, err := svn.ParseDate(string(value)); err != nil {
			return svn.Wrap(svn.ErrBadPropertyValue, "", err)
		}
	}
	return nil
}

func (repository *Repository) commitProperties(props svn.Props) svn.Props {
	if repository.user == nil {
		return props
	}
	props = maps.Clone(props)
	if *repository.user == "" {
		delete(props, svnprops.Author)
		return props
	}
	if props == nil {
		props = make(svn.Props)
	}
	props[svnprops.Author] = []byte(*repository.user)
	return props
}

// BeginTxnForCommit starts a HEAD transaction and runs start-commit.
// libsvn_repos/fs-wrap.c:132-175. The caller owns the returned transaction.
func (repository *Repository) BeginTxnForCommit(ctx context.Context, options CommitOptions) (fs.Txn, error) {
	if repository == nil || repository.fs == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	if err := options.checkAuthz(ctx, "", true, false); err != nil {
		return nil, err
	}
	base, err := repository.Youngest(ctx)
	if err != nil {
		return nil, err
	}
	transaction, err := repository.fs.BeginTxn(ctx, base)
	if err != nil {
		return nil, err
	}
	options.Properties = repository.commitProperties(options.Properties)
	var keyScratch [stackCommitKeySlots]string
	for _, name := range sortedMapKeys(options.Properties, &keyScratch) {
		if err := transaction.ChangeProperty(ctx, name, options.Properties[name]); err != nil {
			_ = transaction.Abort(withoutCancel(ctx))
			return nil, err
		}
	}
	author := string(options.Properties[svnprops.Author])
	if _, err := repository.RunHook(ctx, commitHookStart, []string{repository.path, author, repository.capabilities, transaction.Name()}, nil); err != nil {
		_ = transaction.Abort(withoutCancel(ctx))
		return nil, err
	}
	return transaction, nil
}

// OpenTxn resumes a named transaction for editing, committing or Abort.
func (repository *Repository) OpenTxn(ctx context.Context, name string) (fs.Txn, error) {
	if repository == nil || repository.fs == nil {
		return nil, svn.ErrIncorrectParams
	}
	opener, ok := repository.fs.(fs.TxnOpener)
	if !ok {
		return nil, svn.ErrUnsupportedFeature
	}
	return opener.OpenTxn(nonNilCoreCtx(ctx), name)
}

// GetCommitEditor opens a transaction at HEAD. CloseEdit commits the changes;
// AbortEdit discards them. File batons treat valid-length all-zero hex
// checksums in ApplyTextDelta and Close as Subversion wildcard sentinels
// matching any content (libsvn_subr/checksum.c:svn_checksum_match).
func (repository *Repository) GetCommitEditor(ctx context.Context, options CommitOptions) (delta.Editor, error) {
	if repository == nil || repository.fs == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	if invalidEditPath(options.BasePath) {
		return nil, svn.ErrFSPathSyntax
	}
	transaction, err := repository.BeginTxnForCommit(ctx, options)
	if err != nil {
		return nil, err
	}
	base := transaction.BaseRevision()
	root, err := transaction.Root(ctx)
	if err != nil {
		_ = transaction.Abort(withoutCancel(ctx))
		return nil, err
	}
	baseRoot, _, err := repository.Root(ctx, base)
	if err != nil {
		_ = transaction.Abort(withoutCancel(ctx))
		return nil, err
	}
	return &commitEditor{repository: repository, transaction: transaction, root: root, baseRoot: baseRoot, options: options, base: base, added: make(map[string]bool)}, nil
}

func (*commitEditor) SetTargetRevision(context.Context, svn.Revnum) error { return nil }

func (editor *commitEditor) OpenRoot(_ context.Context, revision svn.Revnum) (delta.DirEditor, error) {
	if editor == nil {
		return nil, svn.ErrIncorrectParams
	}
	// An omitted open-root revision means this transaction's HEAD, not a later commit.
	if revision == svn.InvalidRevnum {
		revision = editor.base
	}
	if editor.done || !revision.IsValid() || revision > editor.base {
		return nil, svn.NewError(svn.ErrIncorrectParams, "invalid commit root revision")
	}
	// libsvn_repos/commit.c: open_root leaves existence checks to the edit.
	basePath := cleanCommitPath(editor.options.BasePath)
	return &commitDir{editor: editor, nodePath: basePath, base: revision}, nil
}

// Ported from libsvn_repos/hooks.c: lock_token_content. URI autoescape
// escapes only the unsafe ASCII subset, not existing escapes or UTF-8.
func lockTokenContent(tokens map[string]string) []byte {
	if len(tokens) == 0 {
		return nil
	}
	capHint := len(hookLockStdinHeader) + 1
	for name, tok := range tokens {
		capHint += len(name) + len(tok) + hookLockEntryDelim
		for i := range len(name) {
			if strings.IndexByte(hookLockUnsafeASCII, name[i]) >= 0 {
				capHint += hookLockEscapeExtra
			}
		}
	}
	out := make([]byte, 0, capHint)
	out = append(out, hookLockStdinHeader...)
	if len(tokens) == 1 {
		for name, tok := range tokens {
			out = appendEscapedLockEntry(out, name, tok)
		}
		return append(out, '\n')
	}
	var keyScratch [stackCommitKeySlots]string
	for _, name := range sortedMapKeys(tokens, &keyScratch) {
		out = appendEscapedLockEntry(out, name, tokens[name])
	}
	return append(out, '\n')
}

func appendEscapedLockEntry(out []byte, name, tok string) []byte {
	for i := range len(name) {
		c := name[i]
		if strings.IndexByte(hookLockUnsafeASCII, c) >= 0 {
			out = append(out, '%', upperHexDigits[c>>4], upperHexDigits[c&0x0f])
		} else {
			out = append(out, c)
		}
	}
	out = append(out, '|')
	out = append(out, tok...)
	return append(out, '\n')
}

func (editor *commitEditor) CloseEdit(ctx context.Context) error {
	if editor == nil {
		return svn.ErrIncorrectParams
	}
	if editor.done {
		return svn.NewError(svn.ErrIncorrectParams, "commit editor complete")
	}
	editor.done = true
	info, err := editor.repository.CommitTxn(ctx, editor.transaction, editor.options)
	if err != nil || editor.options.Callback == nil {
		return err
	}
	return editor.options.Callback(info)
}

// Keep the original properties for retries and post-commit reporting.
func stripTxnProperties(ctx context.Context, txn fs.Txn) (svn.Props, error) {
	props, err := txn.Properties(ctx)
	if err != nil {
		return nil, err
	}
	var keyScratch [stackCommitKeySlots]string
	for _, name := range sortedMapKeys(props, &keyScratch) {
		if !strings.HasPrefix(name, txnPropPrefix) {
			continue
		}
		if err := txn.ChangeProperty(ctx, name, nil); err != nil {
			return nil, err
		}
	}
	return props, nil
}

func cleanupFailedCommit(ctx context.Context, txn fs.Txn, props svn.Props, commitErr error) {
	cleanupCtx := withoutCancel(ctx)
	if !errors.Is(commitErr, svn.ErrFSTxnOutOfDate) && !errors.Is(commitErr, svn.ErrFSRepBeingWritten) {
		_ = txn.Abort(cleanupCtx)
		return
	}
	// libsvn_repos/fs-wrap.c:96-113: best-effort restoration on failed publication.
	var keyScratch [stackCommitKeySlots]string
	for _, name := range sortedMapKeys(props, &keyScratch) {
		if strings.HasPrefix(name, txnPropPrefix) {
			_ = txn.ChangeProperty(cleanupCtx, name, props[name])
		}
	}
}

// CommitTxn runs commit hooks and consumes txn. Reopen stale or busy
// transactions rejected at entry or publication. After publication, failures
// are warnings on the returned info, never a reason to retry the commit.
// libsvn_repos/fs-wrap.c:48-126, mod_dav_svn/version.c:1512-1546.
func (repository *Repository) CommitTxn(ctx context.Context, txn fs.Txn, options CommitOptions) (*ra.CommitInfo, error) {
	if repository == nil || repository.fs == nil || isNilCoreArg(txn) {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	// A stale MERGE must not run hooks or abort the newer writer's transaction.
	if _, err := txn.Root(ctx); err != nil {
		return nil, err
	}
	if repository.user != nil && *repository.user == "" {
		options.LockTokens = nil
	}
	if _, err := repository.RunHook(ctx, commitHookPre, []string{repository.path, txn.Name()}, lockTokenContent(options.LockTokens)); err != nil {
		// libsvn_fs_fs/transaction.c:1453-1495: abort purges by ID, including edits made while the hook ran.
		_ = txn.Abort(withoutCancel(ctx))
		return nil, err
	}
	props, err := stripTxnProperties(ctx, txn)
	if err != nil {
		_ = txn.Abort(withoutCancel(ctx))
		return nil, err
	}
	commitCtx := ctx
	if user := repository.user; user != nil {
		commitCtx = fsaccess.WithUser(ctx, *user)
	}
	revision, fsErr := txn.Commit(commitCtx, options.LockTokens, options.KeepLocks)
	if !revision.IsValid() {
		cleanupFailedCommit(ctx, txn, props, fsErr)
		return nil, fsErr
	}
	postCtx, cancelPost := postHookContext(ctx)
	_, postCommitErr := repository.RunHook(postCtx, commitHookPost, []string{repository.path, strconv.FormatInt(int64(revision), 10), txn.Name()}, nil)
	cancelPost()

	properties, err := repository.RevisionProps(withoutCancel(ctx), revision)
	if err != nil {
		properties = props
		if fsErr == nil {
			fsErr = err
		}
	}
	date, _ := revisionDate(properties)
	info := &ra.CommitInfo{Revision: revision, Date: date, Author: string(properties[svnprops.Author]), ReposRoot: options.RepositoryURL}
	// libsvn_repos/commit.c:735-795 reports the FS error first, then the hook's own message.
	if fsErr != nil {
		info.PostCommitError = "post commit FS processing had error:\n" + fsErr.Error()
	}
	if postCommitErr != nil {
		if fsErr != nil {
			info.PostCommitError += "\n"
		}
		info.PostCommitError += postCommitErr.Error()
	}
	return info, nil
}

func (editor *commitEditor) AbortEdit(ctx context.Context) error {
	if editor == nil || editor.done {
		return nil
	}
	editor.done = true
	return editor.transaction.Abort(nonNilCoreCtx(ctx))
}

func (directory *commitDir) DeleteEntry(ctx context.Context, name string, revision svn.Revnum) error {
	if directory == nil || directory.editor == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	nodePath, err := directory.editor.fullPath(name)
	if err != nil {
		return err
	}
	// libsvn_repos/commit.c: delete_entry treats a missing target as stale.
	kind, err := directory.editor.root.CheckPath(ctx, nodePath)
	if err != nil {
		return err
	}
	if err := directory.checkEntry(ctx, nodePath, kind == svn.NodeDir); err != nil {
		return err
	}
	if kind == svn.NodeNone {
		return outOfDate(nodePath, kind)
	}
	if err := directory.editor.checkOutOfDate(ctx, nodePath, revision); err != nil {
		return err
	}
	return directory.editor.root.Delete(ctx, nodePath)
}

func (directory *commitDir) checkEntry(ctx context.Context, nodePath string, recursive bool) error {
	options := &directory.editor.options
	if err := options.checkAuthz(ctx, nodePath, true, recursive); err != nil {
		return err
	}
	return options.checkAuthz(ctx, path.Dir(nodePath), true, false)
}

// Ported from libsvn_repos/commit.c: add_file_or_directory.
func (directory *commitDir) add(ctx context.Context, nodePath string, source *delta.CopySource, isDir bool) error {
	editor := directory.editor
	if err := directory.checkEntry(ctx, nodePath, isDir && source != nil); err != nil {
		return err
	}
	if source == nil {
		if isDir {
			return editor.root.MakeDir(ctx, nodePath)
		}
		return editor.root.MakeFile(ctx, nodePath)
	}
	kind, err := editor.root.CheckPath(ctx, nodePath)
	if err != nil {
		return err
	}
	if kind != svn.NodeNone && !directory.copied {
		return outOfDate(nodePath, kind)
	}
	sourcePath, err := editor.copySourcePath(source.Path)
	if err != nil {
		return err
	}
	if err := editor.checkCopySource(ctx, sourcePath, source, isDir); err != nil {
		return err
	}
	return editor.root.Copy(ctx, source.Rev, sourcePath, nodePath)
}

func (editor *commitEditor) checkCopySource(ctx context.Context, sourcePath string, source *delta.CopySource, isDir bool) error {
	if err := editor.options.checkAuthz(ctx, sourcePath, false, isDir); err != nil {
		return err
	}
	// TxnRoot.Copy accepts either kind; don't let AddFile bypass recursive checks.
	if editor.options.Authz == nil || (isDir && sourcePath != "/") {
		return nil
	}
	root, _, err := editor.repository.Root(ctx, source.Rev)
	if err != nil {
		return err
	}
	kind, err := root.CheckPath(ctx, sourcePath)
	if err != nil {
		return err
	}
	if kind != svn.NodeDir {
		return nil
	}
	if !isDir {
		return svn.ErrFSNotFile
	}
	// authz.c: lookup consumes an empty segment at "/". Check each
	// actual subtree too, so a root copy cannot bypass a child denial.
	entries, err := root.DirEntries(ctx, sourcePath)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := editor.options.checkAuthz(ctx, "/"+entry.Name, false, entry.Kind == svn.NodeDir); err != nil {
			return err
		}
	}
	return nil
}

func (directory *commitDir) AddDirectory(ctx context.Context, name string, source *delta.CopySource) (delta.DirEditor, error) {
	if directory == nil || directory.editor == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	nodePath, err := directory.editor.fullPath(name)
	if err != nil {
		return nil, err
	}
	if err := directory.add(ctx, nodePath, source, true); err != nil {
		return nil, err
	}
	directory.editor.added[nodePath] = true
	return &commitDir{editor: directory.editor, nodePath: nodePath, base: svn.InvalidRevnum, checkedWrite: true, copied: source != nil}, nil
}

func (directory *commitDir) OpenDirectory(ctx context.Context, name string, revision svn.Revnum) (delta.DirEditor, error) {
	if directory == nil || directory.editor == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	nodePath, err := directory.editor.fullPath(name)
	if err != nil {
		return nil, err
	}
	kind, err := directory.editor.root.CheckPath(ctx, nodePath)
	if err != nil {
		return nil, err
	}
	if kind == svn.NodeNone {
		return nil, svn.NewError(svn.ErrFSNotDirectory, fmt.Sprintf("Path '%s' not present", name))
	}
	if kind != svn.NodeDir {
		return nil, svn.NewError(svn.ErrFSNotDirectory, nodePath)
	}
	return &commitDir{editor: directory.editor, nodePath: nodePath, base: revision, copied: directory.copied}, nil
}

func (directory *commitDir) ChangeProp(ctx context.Context, name string, value []byte) error {
	if directory == nil || directory.editor == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	if err := ValidateNodeWriteProp(ctx, directory.nodePath, name, value); err != nil {
		return err
	}
	// Matches libsvn_repos/commit.c: open_directory permits mixed-revision
	// parents; change_dir_prop checks the directory's own base revision.
	if !directory.checkedWrite {
		if err := directory.editor.options.checkAuthz(ctx, directory.nodePath, true, false); err != nil {
			return err
		}
		if err := directory.editor.checkOutOfDate(ctx, directory.nodePath, directory.base); err != nil {
			return err
		}
		directory.checkedWrite = true
	}
	return directory.editor.root.ChangeNodeProp(ctx, directory.nodePath, name, value)
}

func (*commitDir) AbsentDirectory(context.Context, string) error { return nil }

func (directory *commitDir) AddFile(ctx context.Context, name string, source *delta.CopySource) (delta.FileEditor, error) {
	if directory == nil || directory.editor == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	nodePath, err := directory.editor.fullPath(name)
	if err != nil {
		return nil, err
	}
	if err := directory.add(ctx, nodePath, source, false); err != nil {
		return nil, err
	}
	directory.editor.added[nodePath] = true
	return &commitFile{editor: directory.editor, nodePath: nodePath, checkedWrite: true}, nil
}

func (directory *commitDir) OpenFile(ctx context.Context, name string, revision svn.Revnum) (delta.FileEditor, error) {
	if directory == nil || directory.editor == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	nodePath, err := directory.editor.fullPath(name)
	if err != nil {
		return nil, err
	}
	if err = directory.editor.options.checkAuthz(ctx, nodePath, false, false); err != nil {
		return nil, err
	}
	if err = directory.editor.checkOutOfDate(ctx, nodePath, revision); err != nil {
		return nil, err
	}
	kind, err := directory.editor.root.CheckPath(ctx, nodePath)
	if err != nil {
		return nil, err
	}
	if kind != svn.NodeFile {
		return nil, svn.NewError(svn.ErrFSNotFile, nodePath)
	}
	return &commitFile{editor: directory.editor, nodePath: nodePath}, nil
}

func (*commitDir) AbsentFile(context.Context, string) error { return nil }
func (*commitDir) Close(context.Context) error              { return nil }

func (file *commitFile) checkWrite(ctx context.Context) error {
	if !file.checkedWrite {
		if err := file.editor.options.checkAuthz(ctx, file.nodePath, true, false); err != nil {
			return err
		}
		file.checkedWrite = true
	}
	return nil
}

// isWildcardZeroChecksum reports whether sum is a valid-length all-zero digest
// (Subversion's wildcard checksum sentinel in libsvn_subr/checksum.c:svn_checksum_match).
func isWildcardZeroChecksum(sum *svn.Checksum) bool {
	if sum == nil {
		return false
	}
	var wantLen int
	switch sum.Kind {
	case svn.ChecksumMD5:
		wantLen = md5.Size
	case svn.ChecksumSHA1:
		wantLen = sha1.Size
	case svn.ChecksumFNV1a32:
		wantLen = 4
	default:
		return false
	}
	if len(sum.Digest) != wantLen {
		return false
	}
	for _, b := range sum.Digest {
		if b != 0 {
			return false
		}
	}
	return true
}

func (file *commitFile) ApplyTextDelta(ctx context.Context, checksum *svn.Checksum) (delta.WindowHandler, error) {
	if file == nil || file.editor == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	if err := file.checkWrite(ctx); err != nil {
		return nil, err
	}
	if isWildcardZeroChecksum(checksum) {
		checksum = nil
	}
	return file.editor.root.ApplyTextDelta(ctx, file.nodePath, checksum)
}

func (file *commitFile) ChangeProp(ctx context.Context, name string, value []byte) error {
	if file == nil || file.editor == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilCoreCtx(ctx)
	if err := ValidateNodeWriteProp(ctx, file.nodePath, name, value); err != nil {
		return err
	}
	if err := file.checkWrite(ctx); err != nil {
		return err
	}
	return file.editor.root.ChangeNodeProp(ctx, file.nodePath, name, value)
}

func (file *commitFile) Close(ctx context.Context, checksum *svn.Checksum) error {
	if file == nil || file.editor == nil {
		return svn.ErrIncorrectParams
	}
	if checksum == nil || isWildcardZeroChecksum(checksum) {
		return nil
	}
	ctx = nonNilCoreCtx(ctx)
	// Fast path: FSFS transactions already compute and store MD5/SHA-1 during
	// ApplyTextDelta/ApplyText, avoiding a second full-file protorev read.
	if summer, ok := file.editor.root.(interface {
		FileChecksum(context.Context, string, svn.ChecksumKind) (*svn.Checksum, error)
	}); ok {
		actual, err := summer.FileChecksum(ctx, file.nodePath, checksum.Kind)
		if err != nil {
			return err
		}
		if actual == nil || !actual.Equal(*checksum) {
			return svn.NewError(svn.ErrChecksumMismatch, "result checksum")
		}
		return nil
	}
	var digest hash.Hash
	switch checksum.Kind {
	case svn.ChecksumMD5:
		digest = md5.New()
	case svn.ChecksumSHA1:
		digest = sha1.New()
	case svn.ChecksumFNV1a32:
		digest = fnv.New32a()
	default:
		return svn.ErrBadChecksumKind
	}
	if err := file.editor.root.FileContents(ctx, file.nodePath, digest); err != nil {
		return err
	}
	var sumBuf [sha1.Size]byte
	if !bytes.Equal(digest.Sum(sumBuf[:0]), checksum.Digest) {
		return svn.NewError(svn.ErrChecksumMismatch, "result checksum")
	}
	return nil
}

// Never let path.Join resolve a backpath against the session base.
func invalidEditPath(name string) bool {
	return strings.IndexByte(name, 0) >= 0 ||
		name == ".." ||
		strings.HasPrefix(name, "../") ||
		strings.HasSuffix(name, "/..") ||
		strings.Contains(name, "/../")
}

func (editor *commitEditor) fullPath(name string) (string, error) {
	if invalidEditPath(name) {
		return "", svn.ErrFSPathSyntax
	}
	return cleanCommitPath(path.Join(editor.options.BasePath, name)), nil
}

// outOfDate reports a node that changed since the editor's base revision (libsvn_repos/commit.c: out_of_date).
func outOfDate(nodePath string, kind svn.NodeKind) error {
	label := ""
	switch kind { //nolint:exhaustive // other kinds have no label
	case svn.NodeDir:
		label = "Directory "
	case svn.NodeFile:
		label = "File "
	}
	return svn.NewError(svn.ErrFSTxnOutOfDate, fmt.Sprintf("%s'%s' is out of date", label, nodePath))
}

func (editor *commitEditor) checkOutOfDate(ctx context.Context, nodePath string, revision svn.Revnum) error {
	if !revision.IsValid() {
		return nil
	}
	for p := nodePath; ; p = path.Dir(p) {
		if editor.added[p] {
			return nil
		}
		if p == "/" {
			break
		}
	}
	kind, err := editor.baseRoot.CheckPath(ctx, nodePath)
	if err != nil {
		return err
	}
	if kind == svn.NodeNone {
		return svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("File not found: transaction '%s', path '%s'", editor.transaction.Name(), nodePath))
	}
	createdRevision, err := editor.baseRoot.NodeCreatedRevision(ctx, nodePath)
	if err != nil {
		return err
	}
	if createdRevision > revision {
		return outOfDate(nodePath, kind)
	}
	return nil
}

func (editor *commitEditor) copySourcePath(value string) (string, error) {
	root := strings.TrimSuffix(editor.options.RepositoryURL, "/")
	if value == root {
		return "/", nil
	}
	if !strings.HasPrefix(value, root+"/") {
		return "", svn.NewError(svn.ErrRAIllegalURL, "copy source is outside repository")
	}
	// libsvn_repos/commit.c: add_file_or_directory decodes the URL once.
	rel, err := svnpath.URIDecode(strings.TrimPrefix(value, root))
	if err != nil || strings.ContainsRune(rel, 0) || cleanCommitPath(rel) != rel {
		return "", svn.ErrRAIllegalURL
	}
	return rel, nil
}

func cleanCommitPath(value string) string {
	return path.Clean("/" + strings.TrimPrefix(value, "/"))
}

var _ delta.Editor = (*commitEditor)(nil)
