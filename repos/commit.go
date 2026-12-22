package repos

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"errors"
	"fmt"
	"hash"
	"hash/fnv"
	"maps"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/internal/fsaccess"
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

// ValidateWriteProp checks client properties (libsvn_repos/fs-wrap.c:206-263).
func ValidateWriteProp(name string, value []byte) error {
	if name == "" || strings.ContainsRune(name, 0) {
		return svn.ErrIncorrectParams
	}
	if value == nil || !strings.HasPrefix(name, "svn:") {
		return nil
	}
	if strings.HasPrefix(name, "svn:wc:") || strings.HasPrefix(name, "svn:entry:") {
		return &svn.Error{Code: svn.ErrReposBadArgs, Message: fmt.Sprintf("Storage of non-regular property '%s' is disallowed through the repository interface, and could indicate a bug in your client", name)}
	}
	if !utf8.Valid(value) {
		return &svn.Error{Code: svn.ErrBadPropertyValue, Message: fmt.Sprintf("Cannot accept '%s' property because it is not encoded in UTF-8", name)}
	}
	if bytes.IndexByte(value, '\r') >= 0 {
		return svn.Wrap(svn.ErrBadPropertyValue, "Invalid property value", svn.NewError(svn.ErrBadPropertyValueEol, fmt.Sprintf("Cannot accept non-LF line endings in '%s' property", name)))
	}
	if name == "svn:date" {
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
		delete(props, "svn:author")
		return props
	}
	if props == nil {
		props = make(svn.Props)
	}
	props["svn:author"] = []byte(*repository.user)
	return props
}

// BeginTxnForCommit starts a HEAD transaction and runs start-commit.
// libsvn_repos/fs-wrap.c:132-175. The caller owns the returned transaction.
func (repository *Repository) BeginTxnForCommit(ctx context.Context, options CommitOptions) (fs.Txn, error) {
	if err := options.checkAuthz(ctx, "", true, false); err != nil {
		return nil, err
	}
	base, err := repository.Youngest(ctx)
	if err != nil {
		return nil, err
	}
	transaction, err := repository.fs.BeginTxn(ctx, base)
	if err != nil {
		return nil, errctx.Wrap("begin commit transaction", err)
	}
	options.Properties = repository.commitProperties(options.Properties)
	for name, value := range options.Properties {
		if err := transaction.ChangeProperty(ctx, name, value); err != nil {
			_ = transaction.Abort(ctx)
			return nil, errctx.Wrap("set initial transaction property", err)
		}
	}
	author := string(options.Properties["svn:author"])
	if _, err := repository.RunHook(ctx, "start-commit", []string{repository.path, author, repository.capabilities, transaction.Name()}, nil); err != nil {
		_ = transaction.Abort(ctx)
		return nil, err
	}
	return transaction, nil
}

// OpenTxn resumes a named transaction for editing, committing or Abort.
func (repository *Repository) OpenTxn(ctx context.Context, name string) (fs.Txn, error) {
	opener, ok := repository.fs.(fs.TxnOpener)
	if !ok {
		return nil, svn.ErrUnsupportedFeature
	}
	txn, err := opener.OpenTxn(ctx, name)
	return txn, errctx.Wrap("reopen transaction", err)
}

// GetCommitEditor opens a transaction at HEAD. CloseEdit commits the changes;
// AbortEdit discards them.
func (repository *Repository) GetCommitEditor(ctx context.Context, options CommitOptions) (delta.Editor, error) {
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
		_ = transaction.Abort(ctx)
		return nil, errctx.Wrap("open commit editor root", err)
	}
	baseRoot, _, err := repository.Root(ctx, base)
	if err != nil {
		_ = transaction.Abort(ctx)
		return nil, err
	}
	return &commitEditor{repository: repository, transaction: transaction, root: root, baseRoot: baseRoot, options: options, base: base, added: make(map[string]bool)}, nil
}

func (*commitEditor) SetTargetRevision(context.Context, svn.Revnum) error { return nil }

func (editor *commitEditor) OpenRoot(_ context.Context, revision svn.Revnum) (delta.DirEditor, error) {
	// An omitted open-root revision means this transaction's HEAD, not a later commit.
	if revision == svn.InvalidRevnum {
		revision = editor.base
	}
	if editor.done || !revision.IsValid() || revision > editor.base {
		return nil, fmt.Errorf("%w: invalid commit root revision", svn.ErrIncorrectParams)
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
	var buf bytes.Buffer
	buf.WriteString("LOCK-TOKENS:\n")
	for _, name := range slices.Sorted(maps.Keys(tokens)) {
		for i := 0; i < len(name); i++ {
			c := name[i]
			if strings.IndexByte(" \"<>\\^`{|}", c) >= 0 {
				fmt.Fprintf(&buf, "%%%02X", c)
			} else {
				buf.WriteByte(c)
			}
		}
		fmt.Fprintf(&buf, "|%s\n", tokens[name])
	}
	buf.WriteByte('\n')
	return buf.Bytes()
}

func (editor *commitEditor) CloseEdit(ctx context.Context) error {
	if editor.done {
		return fmt.Errorf("%w: commit editor complete", svn.ErrIncorrectParams)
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
		return nil, errctx.Wrap("read transaction properties before commit", err)
	}
	for name := range props {
		if !strings.HasPrefix(name, "svn:txn-") {
			continue
		}
		if err := txn.ChangeProperty(ctx, name, nil); err != nil {
			return nil, errctx.Wrap("remove transaction-only property", err)
		}
	}
	return props, nil
}

func cleanupFailedCommit(ctx context.Context, txn fs.Txn, props svn.Props, commitErr error) {
	if !errors.Is(commitErr, svn.ErrFSTxnOutOfDate) && !errors.Is(commitErr, svn.ErrFSRepBeingWritten) {
		_ = txn.Abort(ctx)
		return
	}
	// libsvn_repos/fs-wrap.c:96-113: best-effort restoration on failed publication.
	for name, value := range props {
		if strings.HasPrefix(name, "svn:txn-") {
			_ = txn.ChangeProperty(context.WithoutCancel(ctx), name, value)
		}
	}
}

// CommitTxn runs commit hooks and consumes txn. Reopen stale or busy
// transactions rejected at entry or publication. After publication, failures
// are warnings on the returned info, never a reason to retry the commit.
// libsvn_repos/fs-wrap.c:48-126, mod_dav_svn/version.c:1512-1546.
func (repository *Repository) CommitTxn(ctx context.Context, txn fs.Txn, options CommitOptions) (*ra.CommitInfo, error) {
	// A stale MERGE must not run hooks or abort the newer writer's transaction.
	if _, err := txn.Root(ctx); err != nil {
		return nil, errctx.Wrap("check transaction freshness", err)
	}
	if repository.user != nil && *repository.user == "" {
		options.LockTokens = nil
	}
	if _, err := repository.RunHook(ctx, "pre-commit", []string{repository.path, txn.Name()}, lockTokenContent(options.LockTokens)); err != nil {
		// libsvn_fs_fs/transaction.c:1453-1495: abort purges by ID, including edits made while the hook ran.
		_ = txn.Abort(ctx)
		return nil, err
	}
	props, err := stripTxnProperties(ctx, txn)
	if err != nil {
		_ = txn.Abort(ctx)
		return nil, err
	}
	commitCtx := ctx
	if user := repository.user; user != nil {
		commitCtx = fsaccess.WithUser(ctx, *user)
	}
	revision, fsErr := txn.Commit(commitCtx, options.LockTokens, options.KeepLocks)
	if !revision.IsValid() {
		cleanupFailedCommit(ctx, txn, props, fsErr)
		return nil, errctx.Wrap("publish transaction", fsErr)
	}
	postCtx, cancelPost := postHookContext(ctx)
	_, postCommitErr := repository.RunHook(postCtx, "post-commit", []string{repository.path, fmt.Sprint(revision), txn.Name()}, nil)
	cancelPost()

	properties, err := repository.RevisionProps(context.WithoutCancel(ctx), revision)
	if err != nil {
		properties = props
		if fsErr == nil {
			fsErr = err
		}
	}
	date, _ := revisionDate(properties)
	info := &ra.CommitInfo{Revision: revision, Date: date, Author: string(properties["svn:author"]), ReposRoot: options.RepositoryURL}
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
	if editor.done {
		return nil
	}
	editor.done = true
	return errctx.Wrap("abort commit edit", editor.transaction.Abort(ctx))
}

func (directory *commitDir) DeleteEntry(ctx context.Context, name string, revision svn.Revnum) error {
	nodePath, err := directory.editor.fullPath(name)
	if err != nil {
		return err
	}
	// libsvn_repos/commit.c: delete_entry treats a missing target as stale.
	kind, err := directory.editor.root.CheckPath(ctx, nodePath)
	if err != nil {
		return errctx.Wrap("check delete target", err)
	}
	if err := directory.checkEntry(ctx, nodePath, kind == svn.NodeDir); err != nil {
		return err
	}
	if kind == svn.NodeNone {
		return fmt.Errorf("%w: %s", svn.ErrFSOutOfDate, nodePath)
	}
	if err := directory.editor.checkOutOfDate(ctx, nodePath, revision); err != nil {
		return err
	}
	return errctx.Wrap("delete commit entry", directory.editor.root.Delete(ctx, nodePath))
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
			return errctx.Wrap("add commit directory", editor.root.MakeDir(ctx, nodePath))
		}
		return errctx.Wrap("add commit file", editor.root.MakeFile(ctx, nodePath))
	}
	sourcePath, err := editor.copySourcePath(source.Path)
	if err != nil {
		return err
	}
	if err := editor.checkCopySource(ctx, sourcePath, source, isDir); err != nil {
		return err
	}
	return errctx.Wrap("copy commit source", editor.root.Copy(ctx, source.Rev, sourcePath, nodePath))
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
		return errctx.Wrap("check copy source kind", err)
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
		return errctx.Wrap("list root copy subtrees", err)
	}
	for _, entry := range entries {
		if err := editor.options.checkAuthz(ctx, "/"+entry.Name, false, entry.Kind == svn.NodeDir); err != nil {
			return err
		}
	}
	return nil
}

func (directory *commitDir) AddDirectory(ctx context.Context, name string, source *delta.CopySource) (delta.DirEditor, error) {
	nodePath, err := directory.editor.fullPath(name)
	if err != nil {
		return nil, err
	}
	if err := directory.add(ctx, nodePath, source, true); err != nil {
		return nil, err
	}
	directory.editor.added[nodePath] = true
	return &commitDir{editor: directory.editor, nodePath: nodePath, base: svn.InvalidRevnum, checkedWrite: true}, nil
}

func (directory *commitDir) OpenDirectory(ctx context.Context, name string, revision svn.Revnum) (delta.DirEditor, error) {
	nodePath, err := directory.editor.fullPath(name)
	if err != nil {
		return nil, err
	}
	kind, err := directory.editor.root.CheckPath(ctx, nodePath)
	if err != nil {
		return nil, errctx.Wrap("check directory path", err)
	}
	if kind == svn.NodeNone {
		return nil, &svn.Error{Code: svn.ErrFSNotDirectory, Message: fmt.Sprintf("Path '%s' not present", name)}
	}
	if kind != svn.NodeDir {
		return nil, fmt.Errorf("%w: %s", svn.ErrFSNotDirectory, nodePath)
	}
	return &commitDir{editor: directory.editor, nodePath: nodePath, base: revision}, nil
}

func (directory *commitDir) ChangeProp(ctx context.Context, name string, value []byte) error {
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
	return errctx.Wrap("change directory property", directory.editor.root.ChangeNodeProp(ctx, directory.nodePath, name, value))
}

func (*commitDir) AbsentDirectory(context.Context, string) error { return nil }

func (directory *commitDir) AddFile(ctx context.Context, name string, source *delta.CopySource) (delta.FileEditor, error) {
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
	nodePath, err := directory.editor.fullPath(name)
	if err != nil {
		return nil, err
	}
	if checkAuthzErr := directory.editor.options.checkAuthz(ctx, nodePath, false, false); checkAuthzErr != nil {
		return nil, checkAuthzErr
	}
	if checkOutOfDateErr := directory.editor.checkOutOfDate(ctx, nodePath, revision); checkOutOfDateErr != nil {
		return nil, checkOutOfDateErr
	}
	kind, err := directory.editor.root.CheckPath(ctx, nodePath)
	if err != nil {
		return nil, errctx.Wrap("check file path", err)
	}
	if kind != svn.NodeFile {
		return nil, fmt.Errorf("%w: %s", svn.ErrFSNotFile, nodePath)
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

func (file *commitFile) ApplyTextDelta(ctx context.Context, checksum *svn.Checksum) (delta.WindowHandler, error) {
	if err := file.checkWrite(ctx); err != nil {
		return nil, err
	}
	handler, err := file.editor.root.ApplyTextDelta(ctx, file.nodePath, checksum)
	return handler, errctx.Wrap("open commit text delta", err)
}

func (file *commitFile) ChangeProp(ctx context.Context, name string, value []byte) error {
	if err := file.checkWrite(ctx); err != nil {
		return err
	}
	return errctx.Wrap("change file property", file.editor.root.ChangeNodeProp(ctx, file.nodePath, name, value))
}

func (file *commitFile) Close(ctx context.Context, checksum *svn.Checksum) error {
	if checksum == nil {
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
		return errctx.Wrap("compute committed file checksum", err)
	}
	if !bytes.Equal(digest.Sum(nil), checksum.Digest) {
		return fmt.Errorf("%w: result checksum", svn.ErrChecksumMismatch)
	}
	return nil
}

// Never let path.Join resolve a backpath against the session base.
func invalidEditPath(name string) bool {
	return strings.ContainsRune(name, 0) || strings.Contains("/"+name+"/", "/../")
}

func (editor *commitEditor) fullPath(name string) (string, error) {
	if invalidEditPath(name) {
		return "", svn.ErrFSPathSyntax
	}
	return cleanCommitPath(path.Join(editor.options.BasePath, name)), nil
}

// StaleNodeError identifies the node that changed since the editor's base revision.
type StaleNodeError struct {
	Path string
	Kind svn.NodeKind
}

func (e *StaleNodeError) Error() string { return svn.ErrFSOutOfDate.Error() + ": " + e.Path }
func (e *StaleNodeError) Unwrap() error { return svn.ErrFSOutOfDate }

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
		return errctx.Wrap("check base path", err)
	}
	if kind == svn.NodeNone {
		return &svn.Error{Code: svn.ErrFSNotFound, Message: fmt.Sprintf("File not found: transaction '%s', path '%s'", editor.transaction.Name(), nodePath)}
	}
	createdRevision, err := editor.baseRoot.NodeCreatedRevision(ctx, nodePath)
	if err != nil {
		return errctx.Wrap("read base node revision", err)
	}
	if createdRevision > revision {
		return &StaleNodeError{Path: nodePath, Kind: kind}
	}
	return nil
}

func (editor *commitEditor) copySourcePath(value string) (string, error) {
	root := strings.TrimSuffix(editor.options.RepositoryURL, "/")
	if value == root {
		return "/", nil
	}
	if !strings.HasPrefix(value, root+"/") {
		return "", fmt.Errorf("%w: copy source is outside repository", svn.ErrRAIllegalURL)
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
