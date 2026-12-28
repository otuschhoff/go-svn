package svnproto

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/editcleanup"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

// svnserve/serve.c (1.15.0): change_rev_prop, change_rev_prop2, do_change_rev_prop.
func (c *connection) changeRevProp(ctx context.Context, params []rasvn.Item, atomic bool) error {
	var rev svn.Revnum
	var name string
	// ParseTuple resets missing strings to nil. Preserve present empty values.
	value, previous := []byte{}, []byte{}
	dontCare := true
	if atomic {
		if err := rasvn.ParseTuple(params, "rc(?s)(b?s)", &rev, &name, &value, &dontCare, &previous); err != nil {
			return err
		}
		if dontCare && previous != nil {
			return c.failure(svn.NewError(svn.ErrIncorrectParams, "'previous-value' and 'dont-care' cannot both be set in 'change-rev-prop2' request"))
		}
	} else if err := rasvn.ParseTuple(params, "rc?s", &rev, &name, &value); err != nil {
		return err
	}
	if err := c.mustHaveAccess(ctx, "", true, false); err != nil {
		return err
	}
	if err := repos.ValidateWriteProp(name, value); err != nil {
		return c.failure(err)
	}
	if err := c.session.ChangeRevProp(ctx, rev, name, value, previous, dontCare); err != nil {
		if errors.Is(err, svn.ErrFSPropBasevalueMismatch) {
			err = svn.NewError(svn.ErrFSPropBasevalueMismatch, fmt.Sprintf("revprop '%s' has unexpected value in filesystem", name))
		}
		return c.failure(readError(err, rev, ""))
	}
	return c.reply("w()", wireSuccess)
}

// serve.c: add_lock_tokens. ralocal checks write access on each full path.
func commitTokens(ctx context.Context, items []rasvn.Item) (map[string]string, error) {
	tokens := make(map[string]string, len(items))
	for _, item := range items {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if item.Kind != rasvn.ListKind {
			return nil, svn.NewError(svn.ErrRASvnMalformedData, "Lock tokens aren't a list of lists")
		}
		if len(item.List) < 1 || item.List[0].Kind != rasvn.StringKind {
			return nil, svn.NewError(svn.ErrRASvnMalformedData, "Lock path isn't a string")
		}
		if len(item.List) < 2 || item.List[1].Kind != rasvn.StringKind {
			return nil, svn.NewError(svn.ErrRASvnMalformedData, "Lock token isn't a string")
		}
		name, err := readName(string(item.List[0].String))
		if err != nil {
			return nil, err
		}
		tokens[name] = string(item.List[1].String)
	}
	return tokens, nil
}

// serve.c: commit. The table replaces (rather than supplements) the legacy log.
func commitProps(ctx context.Context, log string, items []rasvn.Item) (svn.Props, error) {
	if items == nil {
		return svn.Props{props.Log: []byte(log)}, repos.ValidateWriteProp(props.Log, []byte(log))
	}
	revProps := make(svn.Props, len(items))
	for _, item := range items {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if item.Kind != rasvn.ListKind {
			return nil, svn.ErrRASvnMalformedData
		}
		var name string
		value := []byte{}
		if err := rasvn.ParseTuple(item.List, "cs", &name, &value); err != nil {
			return nil, err
		}
		// SetUser supplies the author. CommitTxn removes svn:txn-* after pre-commit.
		if name != props.Author {
			if err := repos.ValidateWriteProp(name, value); err != nil {
				return nil, err
			}
			revProps[name] = value
		}
	}
	return revProps, nil
}

type commitRequest struct {
	log       string
	locks     []rasvn.Item
	keepLocks bool
	revProps  []rasvn.Item // nil when a legacy client sent only a log message.
}

func parseCommit(params []rasvn.Item) (commitRequest, error) {
	req := commitRequest{keepLocks: true}
	if len(params) == 1 {
		return req, rasvn.ParseTuple(params, "c", &req.log)
	}
	err := rasvn.ParseTuple(params, "clb?l", &req.log, &req.locks, &req.keepLocks, &req.revProps)
	if len(params) >= 4 && req.revProps == nil {
		req.revProps = []rasvn.Item{}
	}
	return req, err
}

func (c *connection) commit(ctx context.Context, params []rasvn.Item) error {
	req, err := parseCommit(params)
	if err != nil {
		return err
	}
	if err = c.mustHaveAccess(ctx, "", true, len(req.locks) != 0); err != nil {
		return err
	}
	tokens, err := commitTokens(ctx, req.locks)
	if err != nil {
		return c.failure(err)
	}
	props, err := commitProps(ctx, req.log, req.revProps)
	if err != nil {
		return c.failure(err)
	}
	// commit_done. Keep locks in FSFS until unlock_paths runs the hooks.
	var info *ra.CommitInfo
	editor, err := c.session.GetCommitEditor(ctx, props, tokens, true, func(result *ra.CommitInfo) error {
		info = result
		return nil
	})
	if err != nil {
		return c.failure(err)
	}
	if err = c.reply("w()", wireSuccess); err != nil {
		_ = editcleanup.Abort(ctx, editor)
		return err
	}
	// DriveEditor writes the close/abort status or the editor failure itself.
	rootPath, _ := c.fullPath("")
	if rootPath == "" {
		rootPath = "/"
	}
	drive := &commitEditor{Editor: editor, rootPath: rootPath}
	if err = rasvn.DriveEditor(ctx, c.reader, c.writer, drive, false); err != nil {
		c.commandCode = failureCode(err)
		if drive.closeFailed {
			return c.readAbort()
		}
		return transportError(err)
	}
	if info == nil {
		return nil
	}
	if err = c.trivialAuthRequest(); err != nil {
		return err
	}
	if !req.keepLocks && len(tokens) != 0 {
		_ = c.session.Unlock(context.WithoutCancel(ctx), tokens, false, func(string, *svn.Lock, error) error { return nil })
	}
	return c.replyCommit(info)
}

// readAbort reads the abort-edit that acknowledges a rejected close-edit. DriveEditor drains
// only errors during the edit.
func (c *connection) readAbort() error {
	var cmd string
	var args []rasvn.Item
	if err := c.read("wl", &cmd, &args); err != nil {
		return err
	}
	if cmd != wireAbortEdit {
		return svn.ErrRASvnMalformedData
	}
	return nil
}

// transportError drops editor errors, which are already sent and drained. Transport or framing
// errors instead terminate the connection.
func transportError(err error) error {
	code, ok := svn.ErrorCode(err)
	if !ok {
		return err
	}
	switch code { //nolint:exhaustive // All other codes come from the editor.
	case svn.ErrRASvnMalformedData, svn.ErrRASvnConnectionClosed, svn.ErrRASvnRequestSize, svn.ErrRASvnResponseSize:
		return err
	}
	return nil
}

func (c *connection) replyCommit(info *ra.CommitInfo) error {
	var date, author, post *string
	if !info.Date.IsZero() {
		s := svn.FormatDate(info.Date)
		date = &s
	}
	if info.Author != "" {
		author = &info.Author
	}
	if info.PostCommitError != "" {
		post = &info.PostCommitError
	}
	return c.reply("r(?c)(?c)(?c)", info.Revision, date, author, post)
}

type commitEditor struct {
	delta.Editor
	rootPath    string
	closeFailed bool
}

func (e *commitEditor) OpenRoot(ctx context.Context, rev svn.Revnum) (delta.DirEditor, error) {
	d, err := e.Editor.OpenRoot(ctx, rev)
	if err != nil || d == nil {
		return nil, err
	}
	root := e.rootPath
	if root == "" {
		root = "/"
	}
	return commitDir{DirEditor: d, root: root, path: root}, nil
}

func (e *commitEditor) AbortEdit(ctx context.Context) error {
	return editcleanup.Abort(ctx, e.Editor)
}

func (e *commitEditor) CloseEdit(ctx context.Context) error {
	err := e.Editor.CloseEdit(ctx)
	e.closeFailed = err != nil
	return err
}

// libsvn_repos/commit.c: check_authz. Translate before
// DriveEditor writes the failure, including errors on nested batons.
func editError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, svn.ErrAuthzUnwritable) {
		return svn.NewError(svn.ErrAuthzUnwritable, "Access denied")
	}
	if errors.Is(err, svn.ErrAuthzUnreadable) {
		return svn.NewError(svn.ErrAuthzUnreadable, "Access denied")
	}
	return err
}

type (
	commitDir struct {
		delta.DirEditor
		// root is the edit-root fspath (session anchor); Subversion delta-editor
		// callback paths are always relative to the edit root, not the parent baton.
		root string
		path string
	}
	commitFileEditor struct {
		delta.FileEditor
		path string
	}
)

const (
	// Apache libsvn_subr/mergeinfo.c:parse_revlist skips leading ASCII isspace
	// bytes other than '\n' (' ', '\t', '\v', '\f', '\r'), allowing leading CR
	// to reach ValidateWriteProp's E125005/E125017 non-LF check.
	commitMergeinfoLeadingSpace = " \t\v\f\r"
	maxCommitMergeRevDigits     = 10      // svn_revnum_parse in libsvn_subr/types.c
	maxCommitMergeRangesPerLine = 1 << 17 // 131,072 distinct disjoint ranges (2x staging watermark <= ~3 MiB scratch cap)
)

type commitMergeRange struct {
	start       int32
	end         int32
	inheritable bool
}

// validateCommitNodeProp validates a node property write in the exact order of
// Apache Subversion 1.15.0 libsvn_repos/fs-wrap.c:svn_repos_fs_change_node_prop:
//
//  1. For non-nil svn:mergeinfo values, check for embedded NUL terminators
//     (E200020) and validate mergeinfo syntax (E200020, rejecting CR in
//     rangelists) BEFORE generic property validation. On multi-failure inputs
//     such as NUL+CRLF, NUL+invalid-UTF-8, or invalid-syntax+CRLF/UTF-8,
//     Apache surfaces E200020 rather than E125005/E125017.
//  2. Delegate to repos.ValidateWriteProp (libsvn_repos/fs-wrap.c:validate_prop)
//     for property name checks, non-regular svn:wc:*/svn:entry:* rejection
//     (allowing nil deletion), UTF-8 and LF-only checks on svn:* (including
//     invalid UTF-8 or CR inside a syntactically valid mergeinfo path), and
//     svn:date syntax validation.
func validateCommitNodeProp(ctx context.Context, nodePath, name string, value []byte) error {
	if name != props.Mergeinfo || value == nil {
		return repos.ValidateWriteProp(name, value)
	}
	if bytes.IndexByte(value, 0) >= 0 {
		return svn.NewError(svn.ErrMergeinfoParseError, fmt.Sprintf("Commit rejected because mergeinfo on '%s' contains unexpected string terminator", nodePath))
	}
	if err := validateCommitMergeinfo(ctx, string(value)); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return svn.Wrap(svn.ErrMergeinfoParseError, fmt.Sprintf("Commit rejected because mergeinfo on '%s' is syntactically invalid", nodePath), err)
	}
	return repos.ValidateWriteProp(name, value)
}

// validateCommitMergeinfo validates svn:mergeinfo syntax per Apache Subversion
// 1.15.0 libsvn_subr/mergeinfo.c (svn_mergeinfo_parse) without mutating the
// property bytes. Each line is validated independently in O(K log K) using a
// single reused scratch slice (matching Apache's per-line parse_revlist
// conflict check before repeated-path merge) with context cancellation checks
// and bounded scratch memory.
func validateCommitMergeinfo(ctx context.Context, value string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if value == "" {
		return nil
	}
	var ranges []commitMergeRange
	for rest := value; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, after, hadLF := strings.Cut(rest, "\n")
		if err := validateCommitMergeinfoLine(ctx, line, hadLF, &ranges); err != nil {
			return err
		}
		if !hadLF || after == "" {
			return nil
		}
		rest = after
	}
}

func validateCommitMergeinfoLine(ctx context.Context, line string, hadLF bool, ranges *[]commitMergeRange) error {
	// libsvn_subr/mergeinfo.c:579-621 permits a trailing comma immediately before
	// LF (e.g. "/trunk:1,\n"), while rejecting trailing commas at EOF or before CR.
	// CR is intentionally not stripped here: Apache's parse_revlist rejects '\r'
	// in rangelists with E200020 before validate_prop's E125017 LF check runs.
	if hadLF && strings.HasSuffix(line, ",") {
		line = line[:len(line)-1]
	}
	sep := strings.LastIndexByte(line, ':')
	if sep < 0 {
		return svn.NewError(svn.ErrMergeinfoParseError, "Pathname not terminated by ':'")
	}
	rawPath, rawRanges := line[:sep], line[sep+1:]
	if strings.IndexByte(rawPath, 0) >= 0 {
		return svn.NewError(svn.ErrMergeinfoParseError, "invalid mergeinfo path")
	}
	compacted, err := appendCommitRangelist(ctx, (*ranges)[:0], rawRanges, maxCommitMergeRangesPerLine)
	if err != nil {
		return err
	}
	*ranges = compacted
	return nil
}

func appendCommitRangelist(ctx context.Context, dst []commitMergeRange, value string, maxRanges int) ([]commitMergeRange, error) {
	value = strings.TrimLeft(value, commitMergeinfoLeadingSpace)
	if value == "" {
		return nil, svn.NewError(svn.ErrMergeinfoParseError, "empty rangelist")
	}
	for field := range strings.SplitSeq(value, ",") {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		next, err := parseCommitMergeRange(field)
		if err != nil {
			return nil, err
		}
		dst, err = pushCommitMergeRange(ctx, dst, next, maxRanges)
		if err != nil {
			return nil, err
		}
	}
	dst, err := compactCommitMergeRanges(ctx, dst)
	if err != nil {
		return nil, err
	}
	if len(dst) > maxRanges {
		return nil, svn.NewError(svn.ErrMergeinfoParseError, "mergeinfo rangelist exceeds maximum range limit")
	}
	return dst, nil
}

// pushCommitMergeRange coalesces repeated/adjacent same-inheritance ranges
// inline (keeping "1,1,1,..." O(1) memory) and amortizes compaction using a
// 2*maxRanges staging watermark: each compaction shrinks dst to <= maxRanges
// (or rejects overflow), guaranteeing at least maxRanges new inputs between
// compactions and strict O(N log M) worst-case time even on near-budget
// alternating duplicates.
func pushCommitMergeRange(ctx context.Context, dst []commitMergeRange, next commitMergeRange, maxRanges int) ([]commitMergeRange, error) {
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
	if len(dst) >= maxRanges*2 {
		var err error
		dst, err = compactCommitMergeRanges(ctx, dst)
		if err != nil {
			return nil, err
		}
		if len(dst) > maxRanges {
			return nil, svn.NewError(svn.ErrMergeinfoParseError, "mergeinfo rangelist exceeds maximum range limit")
		}
	}
	return dst, nil
}

func parseCommitMergeRange(field string) (commitMergeRange, error) {
	inheritable := !strings.HasSuffix(field, "*")
	trimmed := strings.TrimSuffix(field, "*")
	first, last, paired := strings.Cut(trimmed, "-")
	start, err := parseCommitMergeRev(first)
	if err != nil {
		return commitMergeRange{}, err
	}
	end := start
	if paired {
		end, err = parseCommitMergeRev(last)
		if err != nil {
			return commitMergeRange{}, err
		}
		if end <= start {
			return commitMergeRange{}, svn.NewError(svn.ErrMergeinfoParseError, fmt.Sprintf("Unable to parse reversed revision range '%s'", trimmed))
		}
	}
	return commitMergeRange{start: start - 1, end: end, inheritable: inheritable}, nil
}

// parseCommitMergeRev enforces Apache libsvn_subr/types.c:svn_revnum_parse limits:
// positive decimal revision numbers of at most 10 digits and <= math.MaxInt32.
func parseCommitMergeRev(field string) (int32, error) {
	if field == "" || len(field) > maxCommitMergeRevDigits || field[0] < '0' || field[0] > '9' {
		return 0, svn.NewError(svn.ErrMergeinfoParseError, fmt.Sprintf("Could not parse mergeinfo string '%s'", field))
	}
	n, err := strconv.ParseInt(field, 10, 64)
	if err != nil || n <= 0 || n > math.MaxInt32 {
		return 0, svn.NewError(svn.ErrMergeinfoParseError, fmt.Sprintf("Could not parse mergeinfo string '%s'", field))
	}
	return int32(n), nil
}

// compactCommitMergeRanges sorts ranges in-place, rejects overlapping ranges
// with differing inheritance, and coalesces adjacent/overlapping same-inheritance
// intervals to keep per-line scratch memory bounded.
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

func (d commitDir) AddDirectory(ctx context.Context, name string, src *delta.CopySource) (delta.DirEditor, error) {
	name, err := readName(name)
	if err != nil {
		return nil, err
	}
	child, err := d.DirEditor.AddDirectory(ctx, name, src)
	if err != nil || child == nil {
		return nil, editError(err)
	}
	return commitDir{DirEditor: child, root: d.root, path: path.Join(d.root, name)}, nil
}

func (d commitDir) OpenDirectory(ctx context.Context, name string, rev svn.Revnum) (delta.DirEditor, error) {
	name, err := readName(name)
	if err != nil {
		return nil, err
	}
	child, err := d.DirEditor.OpenDirectory(ctx, name, rev)
	if err != nil || child == nil {
		return nil, editError(err)
	}
	return commitDir{DirEditor: child, root: d.root, path: path.Join(d.root, name)}, nil
}

func (d commitDir) AddFile(ctx context.Context, name string, src *delta.CopySource) (delta.FileEditor, error) {
	name, err := readName(name)
	if err != nil {
		return nil, err
	}
	file, err := d.DirEditor.AddFile(ctx, name, src)
	if err != nil || file == nil {
		return nil, editError(err)
	}
	return commitFileEditor{FileEditor: file, path: path.Join(d.root, name)}, nil
}

func (d commitDir) OpenFile(ctx context.Context, name string, rev svn.Revnum) (delta.FileEditor, error) {
	name, err := readName(name)
	if err != nil {
		return nil, err
	}
	file, err := d.DirEditor.OpenFile(ctx, name, rev)
	if err != nil || file == nil {
		return nil, editError(err)
	}
	return commitFileEditor{FileEditor: file, path: path.Join(d.root, name)}, nil
}

func (d commitDir) DeleteEntry(ctx context.Context, name string, rev svn.Revnum) error {
	name, err := readName(name)
	if err != nil {
		return err
	}
	return editError(d.DirEditor.DeleteEntry(ctx, name, rev))
}

func (d commitDir) ChangeProp(ctx context.Context, name string, value []byte) error {
	if err := validateCommitNodeProp(ctx, d.path, name, value); err != nil {
		return err
	}
	return editError(d.DirEditor.ChangeProp(ctx, name, value))
}

func (f commitFileEditor) ChangeProp(ctx context.Context, name string, value []byte) error {
	if err := validateCommitNodeProp(ctx, f.path, name, value); err != nil {
		return err
	}
	return editError(f.FileEditor.ChangeProp(ctx, name, value))
}

func (f commitFileEditor) ApplyTextDelta(ctx context.Context, base *svn.Checksum) (delta.WindowHandler, error) {
	h, err := f.FileEditor.ApplyTextDelta(ctx, base)
	return h, editError(err)
}
