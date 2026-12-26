package client

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/editcleanup"
	"github.com/otuschhoff/go-svn/internal/spillbuf"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	"github.com/otuschhoff/go-svn/wc"
)

// ExportOptions controls Client.Export.
type ExportOptions struct {
	Depth *svn.Depth // nil exports the full tree.
	InfoOptions
	Force           bool
	IgnoreKeywords  bool
	NativeEOL       string
	IgnoreExternals bool
}

// Export writes an unversioned copy of source to destination and returns the exported revision.
func (client *Client) Export(ctx context.Context, source, destination string, options ExportOptions) (svn.Revnum, error) {
	if options.Revision.Kind == svn.RevisionUnspecified {
		options.Revision = options.PegRevision
	}
	if options.Revision.Kind == svn.RevisionUnspecified {
		_, peg, err := SplitPegTarget(source)
		if err != nil {
			return svn.InvalidRevnum, err
		}
		options.Revision = peg
	}
	target, err := client.resolveTarget(ctx, source, options.InfoOptions)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	defer target.close()
	if target.workingInfo != nil && (options.Revision.Kind == svn.RevisionUnspecified || options.Revision.Kind == svn.RevisionWorking) {
		return target.revision, client.exportWorkingTree(ctx, target.workingCopy, target.workingInfo, destination, options)
	}
	kind, err := target.session.CheckPath(ctx, target.path, target.revision)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	if kind == svn.NodeNone {
		return svn.InvalidRevnum, svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("URL '%s' doesn't exist", source))
	}
	if kind == svn.NodeFile {
		if err = client.exportTargetFile(ctx, target, destination, options); err == nil {
			client.notifyExported(destination, svn.InvalidRevnum)
		}
		// File exports have no update editor to supply a completion revision.
		return svn.InvalidRevnum, err
	}
	if mkdirErr := makeExportRoot(destination, options.Force); mkdirErr != nil {
		return svn.InvalidRevnum, mkdirErr
	}
	exportRoot, err := os.OpenRoot(destination)
	if err != nil {
		return svn.InvalidRevnum, fmt.Errorf("open export root: %w", err)
	}
	defer func() { _ = exportRoot.Close() }()
	expErr := client.exportRepositoryNode(ctx, target, "", exportRoot, ".", destination, kind, options, make(map[string]bool))
	if expErr != nil && !errors.Is(expErr, svn.ErrCLErrorProcessingExternals) {
		return svn.InvalidRevnum, expErr
	}
	client.notifyExported(destination, target.revision)
	return target.revision, expErr
}

// notifyExported reports the end of an export. A file or working copy has no revision.
func (client *Client) notifyExported(destination string, revision svn.Revnum) {
	client.notify(notify.Notify{Action: notify.ActionUpdateCompleted, Path: destination, Revision: revision})
}

const exportDirMode os.FileMode = 0o755

func (client *Client) exportTargetFile(ctx context.Context, target *resolvedTarget, destination string, options ExportOptions) error {
	u, err := url.Parse(target.url)
	if err != nil {
		return fmt.Errorf("parse export target URL: %w", err)
	}
	destination = exportFileDestination(destination, path.Base(u.Path))
	if err = checkExportFile(destination, options.Force); err != nil {
		return err
	}
	parentDir := filepath.Dir(destination)
	if mkdirErr := os.MkdirAll(parentDir, exportDirMode); mkdirErr != nil {
		return fmt.Errorf("create export parent directory: %w", mkdirErr)
	}
	exportRoot, err := os.OpenRoot(parentDir)
	if err != nil {
		return fmt.Errorf("open export parent root: %w", err)
	}
	defer func() { _ = exportRoot.Close() }()
	return client.exportRepositoryNode(ctx, target, "", exportRoot, filepath.Base(destination), destination, svn.NodeFile, options, make(map[string]bool))
}

func (client *Client) exportRepositoryNode(ctx context.Context, target *resolvedTarget, name string, exportRoot *os.Root, relDest, displayDest string, kind svn.NodeKind, options ExportOptions, visited map[string]bool) error {
	repositoryPath := path.Join(target.path, name)
	nodeURL := joinRepositoryURL(target.url, repositoryPath)
	if kind == svn.NodeDir {
		return client.exportRepositoryDir(ctx, target, name, repositoryPath, nodeURL, exportRoot, relDest, displayDest, options, visited)
	}
	return client.exportRepositoryFile(ctx, target, repositoryPath, nodeURL, exportRoot, relDest, displayDest, kind, name != "", options)
}

const (
	exportCopyBufSize   = 32 * 1024
	exportWriteQueueCap = 32
	maxExportWorkers    = 8
	exportTempPattern   = "gosvn-export-*"
)

// exportCopyBufPool reuses 32 KiB scratch buffers for file export copies.
//
//nolint:gochecknoglobals // process-wide sync.Pool for export I/O scratch buffers
var exportCopyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, exportCopyBufSize)
		return &buf
	},
}

// exportRepositoryDir drives a single DoUpdate report (matching Apache
// libsvn_client/export.c) so multi-file exports over http://, svn://, and
// file:// stream in one pipelined report instead of N sequential GetFile RPCs.
func (client *Client) exportRepositoryDir(ctx context.Context, target *resolvedTarget, name, repositoryPath, _ string, exportRoot *os.Root, relDest, displayDest string, options ExportOptions, visited map[string]bool) error {
	depth := svn.DepthInfinity
	if options.Depth != nil && *options.Depth != svn.DepthUnknown {
		depth = *options.Depth
	}
	editor := newExportEditor(ctx, client, target, exportRoot, relDest, displayDest, repositoryPath, options)
	defer func() { _ = editor.waitWriters() }()
	reportTarget := path.Join(target.path, name)
	reporter, err := target.session.DoUpdate(ctx, target.revision, reportTarget, depth, false, false, editor)
	if err != nil {
		return err
	}
	if err = reporter.SetPath(ctx, "", target.revision, depth, true, ""); err != nil {
		_ = editcleanup.AbortReport(ctx, reporter)
		return err
	}
	if err = reporter.FinishReport(ctx); err != nil {
		_ = editcleanup.AbortReport(ctx, reporter)
		return err
	}
	if err = editor.waitWriters(); err != nil {
		return err
	}
	limited := options.Depth != nil && *options.Depth != svn.DepthInfinity
	if limited || options.IgnoreExternals {
		return nil
	}
	options.Force = true // like svn_client__export_externals
	var failed error
	for _, ext := range editor.externals {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := client.exportRepositoryExternals(ctx, target, ext.nodeURL, ext.raw, exportRoot, ext.relDest, ext.displayDest, options, visited)
		if errors.Is(err, svn.ErrCLErrorProcessingExternals) {
			failed = err
		} else if err != nil {
			return err
		}
	}
	return failed
}

type pendingExportExternal struct {
	nodeURL     string
	raw         string
	relDest     string
	displayDest string
}

type exportWriteJob struct {
	relDest    string
	event      *exportEvent
	contents   spillbuf.Buffer
	properties svn.Props
	keywords   props.KeywordValues
}

// exportEvent is a notification in the order of the edit. A file is ready once it is written.
type exportEvent struct {
	notify.Notify
	ready bool
}

type exportEditor struct {
	ctx             context.Context
	client          *Client
	target          *resolvedTarget
	exportRoot      *os.Root
	baseRelDest     string
	baseDisplayDest string
	baseRepoPath    string
	options         ExportOptions
	externals       []pendingExportExternal

	jobs      chan exportWriteJob
	wg        sync.WaitGroup
	closeOnce sync.Once
	notifyMu  sync.Mutex
	events    []*exportEvent
	errOnce   sync.Once
	failed    atomic.Bool
	writeErr  error
}

func newExportEditor(ctx context.Context, client *Client, target *resolvedTarget, exportRoot *os.Root, baseRelDest, baseDisplayDest, baseRepoPath string, options ExportOptions) *exportEditor {
	e := &exportEditor{
		ctx:             ctx,
		client:          client,
		target:          target,
		exportRoot:      exportRoot,
		baseRelDest:     baseRelDest,
		baseDisplayDest: baseDisplayDest,
		baseRepoPath:    baseRepoPath,
		options:         options,
		jobs:            make(chan exportWriteJob, exportWriteQueueCap),
	}
	workers := min(runtime.GOMAXPROCS(0), maxExportWorkers)
	for range workers {
		e.wg.Go(e.runWriter)
	}
	return e
}

func (e *exportEditor) runWriter() {
	for job := range e.jobs {
		written, err := e.writeExportJobSafe(&job)
		_ = job.contents.Close()
		if err != nil {
			e.recordWriteErr(err)
			continue
		}
		if written {
			e.finishEvent(job.event)
		}
	}
}

var errExportWriterPanic = errors.New("client: export writer panic")

func (e *exportEditor) writeExportJobSafe(job *exportWriteJob) (bool, error) {
	if e.failed.Load() {
		return false, nil
	}
	if err := e.ctx.Err(); err != nil {
		return false, err
	}
	var written bool
	var writeErr error
	func() {
		defer func() {
			if recover() != nil {
				written = false
				writeErr = fmt.Errorf("%s: %w", job.relDest, errExportWriterPanic)
			}
		}()
		reader, err := job.contents.Reader()
		if err != nil {
			writeErr = fmt.Errorf("open staged export buffer: %w", err)
			return
		}
		if err := writeExportedFile(e.exportRoot, job.relDest, reader, job.properties, job.keywords, true, e.options); err != nil {
			writeErr = err
			return
		}
		written = true
	}()
	return written, writeErr
}

func (e *exportEditor) recordWriteErr(err error) {
	e.failed.Store(true)
	e.errOnce.Do(func() { e.writeErr = err })
}

// queueEvent keeps the place of an added node among the notifications.
func (e *exportEditor) queueEvent(displayDest string, kind svn.NodeKind) *exportEvent {
	event := &exportEvent{Notify: notify.Notify{Action: notify.ActionUpdateAdd, Path: displayDest, Kind: kind}}
	e.notifyMu.Lock()
	defer e.notifyMu.Unlock()
	e.events = append(e.events, event)
	return event
}

// finishEvent sends the notifications that no longer wait for an earlier file.
func (e *exportEditor) finishEvent(event *exportEvent) {
	if event == nil {
		return
	}
	e.notifyMu.Lock()
	defer e.notifyMu.Unlock()
	event.ready = true
	for len(e.events) > 0 && e.events[0].ready {
		e.client.notify(e.events[0].Notify)
		e.events[0] = nil
		e.events = e.events[1:]
	}
	if len(e.events) == 0 {
		e.events = e.events[:0]
	}
}

func (e *exportEditor) waitWriters() error {
	e.closeOnce.Do(func() { close(e.jobs) })
	e.wg.Wait()
	return e.writeErr
}

func (e *exportEditor) SetTargetRevision(context.Context, svn.Revnum) error { return nil }
func (e *exportEditor) CloseEdit(context.Context) error                     { return e.waitWriters() }

func (e *exportEditor) AbortEdit(context.Context) error {
	e.failed.Store(true)
	_ = e.waitWriters()
	return nil
}

func (e *exportEditor) OpenRoot(_ context.Context, _ svn.Revnum) (delta.DirEditor, error) {
	if err := makeExportDirInRoot(e.exportRoot, e.baseRelDest, e.options.Force); err != nil {
		return nil, err
	}
	e.finishEvent(e.queueEvent(e.baseDisplayDest, svn.NodeDir))
	return &exportDirEditor{editor: e, relPath: "", relDest: e.baseRelDest, displayDest: e.baseDisplayDest}, nil
}

type exportDirEditor struct {
	editor      *exportEditor
	relPath     string
	relDest     string
	displayDest string
}

func safeExportPath(name string) bool {
	if name == "" {
		return false
	}
	for seg := range strings.SplitSeq(name, "/") {
		if !safeEntryName(seg) {
			return false
		}
	}
	return true
}

func (d *exportDirEditor) DeleteEntry(context.Context, string, svn.Revnum) error { return nil }
func (d *exportDirEditor) AbsentDirectory(context.Context, string) error         { return nil }
func (d *exportDirEditor) AbsentFile(context.Context, string) error              { return nil }
func (d *exportDirEditor) Close(context.Context) error                           { return nil }

func (d *exportDirEditor) AddDirectory(_ context.Context, name string, _ *delta.CopySource) (delta.DirEditor, error) {
	if !safeExportPath(name) {
		return nil, svn.ErrRAIllegalURL
	}
	relDest := filepath.Join(d.editor.baseRelDest, filepath.FromSlash(name))
	displayDest := filepath.Join(d.editor.baseDisplayDest, filepath.FromSlash(name))
	if err := makeExportDirInRoot(d.editor.exportRoot, relDest, d.editor.options.Force); err != nil {
		return nil, err
	}
	d.editor.finishEvent(d.editor.queueEvent(displayDest, svn.NodeDir))
	return &exportDirEditor{editor: d.editor, relPath: name, relDest: relDest, displayDest: displayDest}, nil
}

func (d *exportDirEditor) OpenDirectory(_ context.Context, name string, _ svn.Revnum) (delta.DirEditor, error) {
	if !safeExportPath(name) {
		return nil, svn.ErrRAIllegalURL
	}
	return &exportDirEditor{
		editor:      d.editor,
		relPath:     name,
		relDest:     filepath.Join(d.editor.baseRelDest, filepath.FromSlash(name)),
		displayDest: filepath.Join(d.editor.baseDisplayDest, filepath.FromSlash(name)),
	}, nil
}

func (d *exportDirEditor) ChangeProp(_ context.Context, name string, value []byte) error {
	if name == props.Externals && len(value) != 0 {
		repoPath := path.Join(d.editor.baseRepoPath, d.relPath)
		d.editor.externals = append(d.editor.externals, pendingExportExternal{
			nodeURL:     joinRepositoryURL(d.editor.target.url, repoPath),
			raw:         string(value),
			relDest:     d.relDest,
			displayDest: d.displayDest,
		})
	}
	return nil
}

func (d *exportDirEditor) AddFile(_ context.Context, name string, _ *delta.CopySource) (delta.FileEditor, error) {
	if !safeExportPath(name) {
		return nil, svn.ErrRAIllegalURL
	}
	return &exportFileEditor{
		editor:      d.editor,
		relPath:     name,
		relDest:     filepath.Join(d.editor.baseRelDest, filepath.FromSlash(name)),
		displayDest: filepath.Join(d.editor.baseDisplayDest, filepath.FromSlash(name)),
		properties:  make(svn.Props),
		contents:    spillbuf.Buffer{Pattern: exportTempPattern},
	}, nil
}

func (d *exportDirEditor) OpenFile(ctx context.Context, name string, _ svn.Revnum) (delta.FileEditor, error) {
	return d.AddFile(ctx, name, nil)
}

type exportFileEditor struct {
	editor      *exportEditor
	relPath     string
	relDest     string
	displayDest string
	properties  svn.Props
	contents    spillbuf.Buffer
	md5Hash     hash.Hash
}

func (f *exportFileEditor) ApplyTextDelta(_ context.Context, _ *svn.Checksum) (delta.WindowHandler, error) {
	f.md5Hash = md5.New()
	dst := io.MultiWriter(&f.contents, f.md5Hash)
	return delta.WindowHandlerFunc(func(window *delta.Window) error {
		if window == nil {
			return nil
		}
		target, err := delta.ApplyWindow(nil, *window)
		if err != nil {
			return err
		}
		_, err = dst.Write(target)
		return err
	}), nil
}

func (f *exportFileEditor) ChangeProp(_ context.Context, name string, value []byte) error {
	if value == nil {
		delete(f.properties, name)
		return nil
	}
	f.properties[name] = bytes.Clone(value)
	return nil
}

func (f *exportFileEditor) Close(ctx context.Context, expected *svn.Checksum) error {
	if expected != nil && f.md5Hash != nil && expected.Kind == svn.ChecksumMD5 {
		got := svn.Checksum{Kind: svn.ChecksumMD5, Digest: f.md5Hash.Sum(nil)}
		if !got.Equal(*expected) {
			_ = f.contents.Close()
			return svn.NewError(svn.ErrChecksumMismatch, f.relPath)
		}
	}
	if exported, symErr := tryExportSymlink(f.editor.exportRoot, f.relDest, &f.contents, f.properties, f.editor.options.Force); symErr != nil {
		_ = f.contents.Close()
		return symErr
	} else if exported {
		_ = f.contents.Close()
		f.editor.finishEvent(f.editor.queueEvent(f.displayDest, svn.NodeFile))
		return nil
	}
	repoPath := path.Join(f.editor.baseRepoPath, f.relPath)
	nodeURL := joinRepositoryURL(f.editor.target.url, repoPath)
	keywords, err := exportKeywordValues(ctx, f.editor.target, repoPath, nodeURL, f.properties, f.editor.options.IgnoreKeywords)
	if err != nil {
		_ = f.contents.Close()
		return err
	}
	// Hand off ownership of f.contents to the bounded writer pool so network/XML
	// decoding overlaps with disk writes.
	job := exportWriteJob{
		relDest:    f.relDest,
		event:      f.editor.queueEvent(f.displayDest, svn.NodeFile),
		contents:   f.contents,
		properties: f.properties,
		keywords:   keywords,
	}
	select {
	case f.editor.jobs <- job:
		return nil
	case <-ctx.Done():
		_ = f.contents.Close()
		return ctx.Err()
	}
}

// safeEntryName reports whether a name from the server is a single path
// component that cannot leave its directory or touch administrative data.
func safeEntryName(name string) bool {
	return filepath.IsLocal(name) && !strings.ContainsAny(name, "/\\") && name != "." && !strings.EqualFold(name, ".svn")
}

func (client *Client) exportRepositoryExternals(ctx context.Context, target *resolvedTarget, definingURL, rawExternals string, exportRoot *os.Root, relDest, displayDest string, options ExportOptions, visited map[string]bool) error {
	definitions, err := wc.ParseExternals(rawExternals)
	if err != nil {
		return err
	}
	var failed error
	for _, definition := range definitions {
		if err := ctx.Err(); err != nil {
			return err
		}
		localDisplay := filepath.Join(displayDest, filepath.FromSlash(definition.LocalPath))
		if !filepath.IsLocal(filepath.FromSlash(definition.LocalPath)) {
			return svn.NewError(svn.ErrWCObstructedUpdate, fmt.Sprintf("Path '%s' is not in the working copy", localDisplay))
		}
		client.notify(notify.Notify{Action: notify.ActionExternalBegin, Path: localDisplay})
		err := client.exportSingleExternal(ctx, target.repositoryRoot, definingURL, definition, exportRoot, relDest, localDisplay, options, visited)
		switch {
		case err == nil:
		case errors.Is(err, svn.ErrCLErrorProcessingExternals): // reported below
			failed = err
		case ctx.Err() != nil || errors.Is(err, svn.ErrClientCycleDetected):
			return err
		default:
			client.notify(notify.Notify{Action: notify.ActionFailedExternal, Path: localDisplay, Error: err})
			failed = svn.NewError(svn.ErrCLErrorProcessingExternals, "Failure occurred processing one or more externals definitions")
		}
	}
	return failed
}

func (client *Client) exportSingleExternal(ctx context.Context, repositoryRoot, definingURL string, definition wc.ExternalDefinition, exportRoot *os.Root, relDest, localDisplay string, options ExportOptions, visited map[string]bool) error {
	externalURL, err := resolveExportExternalURL(repositoryRoot, definingURL, definition.URL)
	if err != nil {
		return err
	}
	peg := definition.PegRevision
	if peg.Kind != svn.RevisionUnspecified {
		externalURL += "@" + peg.String()
	}
	if visited[externalURL] {
		return svn.NewError(svn.ErrClientCycleDetected, fmt.Sprintf("recursive external %s", externalURL))
	}
	visited[externalURL] = true
	defer delete(visited, externalURL)

	revision := definition.OperativeRevision
	if revision.Kind == svn.RevisionUnspecified {
		revision = peg
	}
	resolved, err := client.resolveTarget(ctx, externalURL, InfoOptions{PegRevision: peg, Revision: revision})
	if err != nil {
		return err
	}
	defer resolved.close()

	kind, err := resolved.session.CheckPath(ctx, resolved.path, resolved.revision)
	if err != nil {
		return err
	}
	if kind == svn.NodeNone {
		return svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("URL '%s' doesn't exist", resolved.url))
	}
	localRel := filepath.Join(relDest, filepath.FromSlash(definition.LocalPath))
	err = client.exportRepositoryNode(ctx, resolved, "", exportRoot, localRel, localDisplay, kind, options, visited)
	if err != nil && !errors.Is(err, svn.ErrCLErrorProcessingExternals) {
		return err
	}
	event := notify.Notify{Action: notify.ActionExternalEnd, Path: localDisplay, Revision: resolved.revision}
	if kind == svn.NodeFile {
		event.Revision = svn.InvalidRevnum
	}
	client.notify(event)
	return err
}

func (client *Client) exportRepositoryFile(ctx context.Context, target *resolvedTarget, repositoryPath, nodeURL string, exportRoot *os.Root, relDest, displayDest string, kind svn.NodeKind, parentCreated bool, options ExportOptions) error {
	contents := spillbuf.Buffer{Pattern: "gosvn-export-*"}
	defer func() { _ = contents.Close() }()

	_, properties, err := target.session.GetFile(ctx, repositoryPath, target.revision, &contents, true)
	if err != nil {
		return err
	}
	if exported, symErr := tryExportSymlink(exportRoot, relDest, &contents, properties, options.Force); symErr != nil {
		return symErr
	} else if exported {
		client.notify(notify.Notify{Action: notify.ActionUpdateAdd, Path: displayDest, Kind: kind})
		return nil
	}
	keywords, err := exportKeywordValues(ctx, target, repositoryPath, nodeURL, properties, options.IgnoreKeywords)
	if err != nil {
		return err
	}
	reader, err := contents.Reader()
	if err != nil {
		return fmt.Errorf("open staged export buffer: %w", err)
	}
	if err := writeExportedFile(exportRoot, relDest, reader, properties, keywords, parentCreated, options); err != nil {
		return err
	}
	client.notify(notify.Notify{Action: notify.ActionUpdateAdd, Path: displayDest, Kind: kind})
	return nil
}

func tryExportSymlink(exportRoot *os.Root, relDest string, contents *spillbuf.Buffer, properties svn.Props, force bool) (bool, error) {
	if len(properties[props.Special]) == 0 || runtime.GOOS == "windows" || contents.Spilled() {
		return false, nil
	}
	linkTarget, decErr := props.DecodeSpecial(contents.Bytes())
	if decErr != nil {
		return false, nil //nolint:nilerr // non-link svn:special payloads fall back to exporting raw file bytes
	}
	linkTarget = strings.TrimSuffix(linkTarget, "\n")
	if dir := filepath.Dir(relDest); dir != "." {
		if mkdirErr := exportRoot.MkdirAll(dir, 0o755); mkdirErr != nil {
			return false, fmt.Errorf("create export parent directory: %w", mkdirErr)
		}
	}
	if force {
		_ = exportRoot.Remove(relDest)
	}
	if symErr := exportRoot.Symlink(linkTarget, relDest); symErr != nil {
		return false, fmt.Errorf("create export symlink %s: %w", relDest, symErr)
	}
	return true, nil
}

func openExportFile(exportRoot *os.Root, relDest string, parentCreated, force bool) (*os.File, error) {
	flag := os.O_WRONLY | os.O_CREATE
	if force {
		if dst, statErr := exportRoot.Lstat(relDest); statErr == nil && !dst.Mode().IsRegular() {
			return nil, svn.ErrWCObstructedUpdate
		}
		flag |= os.O_TRUNC
	} else {
		flag |= os.O_EXCL
	}
	if !parentCreated {
		if dir := filepath.Dir(relDest); dir != "." {
			if mkdirErr := exportRoot.MkdirAll(dir, 0o755); mkdirErr != nil {
				return nil, fmt.Errorf("create export parent directory: %w", mkdirErr)
			}
		}
	}
	output, err := exportRoot.OpenFile(relDest, flag, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open export file %s: %w", relDest, err)
	}
	return output, nil
}

func writeExportedFile(exportRoot *os.Root, relDest string, reader io.Reader, properties svn.Props, keywords props.KeywordValues, parentCreated bool, options ExportOptions) error {
	output, err := openExportFile(exportRoot, relDest, parentCreated, options.Force)
	if err != nil {
		return err
	}
	eol := string(properties[props.EOLStyle])
	if eol == "native" && options.NativeEOL != "" {
		eol = options.NativeEOL
	}
	var writeErr error
	if len(keywords) == 0 && eol == "" {
		bufPtr, ok := exportCopyBufPool.Get().(*[]byte)
		if !ok || bufPtr == nil {
			buf := make([]byte, exportCopyBufSize)
			bufPtr = &buf
		}
		_, writeErr = io.CopyBuffer(output, reader, *bufPtr)
		exportCopyBufPool.Put(bufPtr)
	} else {
		writeErr = props.Translate(reader, output, eol, keywords, true, true)
	}
	closeErr := output.Close()
	if writeErr != nil {
		return fmt.Errorf("translate export file %s: %w", relDest, writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close export file %s: %w", relDest, closeErr)
	}
	if _, ok := properties[props.Executable]; ok {
		if chmodErr := exportRoot.Chmod(relDest, 0o755); chmodErr != nil {
			return fmt.Errorf("chmod export file %s: %w", relDest, chmodErr)
		}
	}
	return nil
}

func exportKeywordValues(ctx context.Context, target *resolvedTarget, repositoryPath, nodeURL string, properties svn.Props, ignoreKeywords bool) (props.KeywordValues, error) {
	spec := string(properties[props.Keywords])
	if ignoreKeywords || spec == "" {
		return nil, nil
	}
	relPath := strings.TrimPrefix(nodeURL, target.repositoryRoot+"/")
	if revRaw := properties[svn.EntryCommittedRev]; len(revRaw) != 0 {
		if parsedRev, err := strconv.ParseInt(string(revRaw), 10, 64); err == nil && svn.Revnum(parsedRev).IsValid() {
			committedDate, _ := svn.ParseDate(string(properties[svn.EntryCommittedDate]))
			return props.ParseKeywords(spec, props.KeywordContext{
				Author: string(properties[svn.EntryLastAuthor]), Basename: path.Base(nodeURL),
				Date: committedDate, Revision: svn.Revnum(parsedRev), Path: relPath,
				RootURL: target.repositoryRoot, URL: nodeURL,
			}), nil
		}
	}
	entry, err := target.session.Stat(ctx, repositoryPath, target.revision)
	if err != nil {
		return nil, fmt.Errorf("stat export file %s: %w", repositoryPath, err)
	}
	if entry == nil {
		return nil, svn.NewError(svn.ErrFSNotFound, repositoryPath)
	}
	return props.ParseKeywords(spec, props.KeywordContext{
		Author: entry.LastAuthor, Basename: path.Base(nodeURL), Date: entry.Time, Revision: entry.CreatedRev,
		Path: relPath, RootURL: target.repositoryRoot, URL: nodeURL,
	}), nil
}

func makeExportDirInRoot(exportRoot *os.Root, relDest string, force bool) error {
	if relDest == "." {
		return nil
	}
	if force {
		if st, err := exportRoot.Lstat(relDest); err == nil && !st.IsDir() {
			return svn.ErrWCObstructedUpdate
		}
		if err := exportRoot.MkdirAll(relDest, 0o755); err != nil {
			return fmt.Errorf("create export directory: %w", err)
		}
		return nil
	}
	if dir := filepath.Dir(relDest); dir != "." {
		if err := exportRoot.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create export parent directory: %w", err)
		}
	}
	if err := exportRoot.Mkdir(relDest, 0o755); err != nil {
		return fmt.Errorf("create export directory: %w", err)
	}
	return nil
}

// makeExportRoot creates the directory for an export of a URL (export.c: open_root_internal).
func makeExportRoot(destination string, force bool) error {
	st, err := os.Lstat(destination)
	switch {
	case err != nil:
		return makeExportDirectory(destination, force)
	case !st.IsDir():
		return svn.NewError(svn.ErrWCNotWorkingCopy, fmt.Sprintf("'%s' exists and is not a directory", destination))
	case !force:
		return svn.NewError(svn.ErrWCObstructedUpdate, fmt.Sprintf("'%s' already exists", destination))
	}
	return nil
}

// checkExportFile refuses to replace a directory, and without force anything else.
func checkExportFile(destination string, force bool) error {
	st, err := os.Lstat(destination)
	switch {
	case err != nil:
		return nil //nolint:nilerr // creating the file reports other problems
	case st.IsDir():
		return svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("Destination '%s' exists. Cannot overwrite directory with non-directory", destination))
	case !force:
		return svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("Destination file '%s' exists, and will not be overwritten unless forced", destination))
	}
	return nil
}

func makeExportDirectory(destination string, force bool) error {
	if force {
		if st, err := os.Lstat(destination); err == nil && !st.IsDir() {
			return svn.ErrWCObstructedUpdate
		}
		if err := os.MkdirAll(destination, 0o755); err != nil { //nolint:gosec // exported directory respects user umask
			return fmt.Errorf("create export directory: %w", err)
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil { //nolint:gosec // exported directory respects user umask
		return fmt.Errorf("create export parent directory: %w", err)
	}
	err := os.Mkdir(destination, 0o755) //nolint:gosec // exported directory respects user umask
	if errors.Is(err, os.ErrExist) {
		return svn.Wrap(svn.ErrAPRExist, "Destination directory exists, and will not be overwritten unless forced", svn.NewError(svn.ErrAPRExist, fmt.Sprintf("Can't create directory '%s': File exists", destination)))
	}
	if err != nil {
		return fmt.Errorf("create export directory: %w", err)
	}
	return nil
}

func exportFileDestination(destination, basename string) string {
	if st, err := os.Stat(destination); err == nil && st.IsDir() {
		if filepath.IsLocal(basename) && !strings.ContainsAny(basename, "/\\") && basename != "." {
			return filepath.Join(destination, basename)
		}
	}
	return destination
}

type workingExporter struct {
	client            *Client
	db                *wc.Database
	root, destination string
	options           ExportOptions
}

// export.c:export_node. Never export unversioned files from disk.
func (client *Client) exportWorkingTree(ctx context.Context, db *wc.Database, root *wc.Info, destination string, options ExportOptions) error {
	name := destination
	destination, err := filepath.Abs(destination)
	if err != nil {
		return fmt.Errorf("export destination: %w", err)
	}
	depth := svn.DepthInfinity
	if options.Depth != nil && *options.Depth != svn.DepthUnknown {
		depth = *options.Depth
	}
	if root.Kind == svn.NodeFile {
		destination = exportFileDestination(destination, filepath.Base(root.Path))
		if err = checkExportFile(destination, options.Force); err != nil {
			return err
		}
	}
	e := &workingExporter{client: client, db: db, root: root.Path, destination: destination, options: options}
	if err = db.WalkInfo(ctx, root.Path, depth, func(node *wc.Info) error { return e.node(ctx, node) }); err != nil {
		return err
	}
	if !options.IgnoreExternals && root.Kind == svn.NodeDir {
		e.options.Force = true // like svn_client_export5
		if err = e.externals(ctx); err != nil {
			return err
		}
	}
	client.notifyExported(name, svn.InvalidRevnum)
	return nil
}

func (e *workingExporter) externals(ctx context.Context) error {
	externals, err := e.db.Externals(ctx)
	if err != nil {
		return err
	}
	for _, ext := range externals {
		if err := e.external(ctx, ext); err != nil {
			return err
		}
	}
	return nil
}

func (e *workingExporter) node(ctx context.Context, node *wc.Info) error {
	if node.Schedule == wc.ScheduleDelete || node.Presence != wc.PresenceNormal {
		return nil
	}
	rel, err := filepath.Rel(e.root, node.Path)
	if err != nil {
		return fmt.Errorf("export path: %w", err)
	}
	if node.FileExternal && rel != "." { // exported with the other externals
		return nil
	}
	out := filepath.Join(e.destination, rel)
	stat, err := os.Lstat(node.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat export source: %w", err)
	}
	if err := e.write(ctx, node, stat, out); err != nil {
		return err
	}
	if node.Kind != svn.NodeDir || rel != "." {
		e.client.notify(notify.Notify{Action: notify.ActionUpdateAdd, Path: out, Kind: node.Kind})
	}
	return nil
}

func (e *workingExporter) write(ctx context.Context, node *wc.Info, stat os.FileInfo, out string) error {
	if node.Kind == svn.NodeDir {
		if !stat.IsDir() {
			return svn.ErrWCObstructedUpdate
		}
		return makeExportDirectory(out, e.options.Force)
	}
	keywords, err := e.keywords(ctx, node, stat)
	if err != nil {
		return err
	}
	return copyExportPath(node.Path, out, stat, e.options, node.WorkingProperties, keywords)
}

func (e *workingExporter) keywords(ctx context.Context, node *wc.Info, stat os.FileInfo) (props.KeywordValues, error) {
	spec := string(node.WorkingProperties[props.Keywords])
	if spec == "" {
		return nil, nil
	}
	kw := props.KeywordContext{Author: node.ChangedAuthor, Basename: filepath.Base(node.Path), Date: node.ChangedDate, Path: node.RepositoryPath, Revision: node.ChangedRevision, RootURL: node.RepositoryRoot, URL: node.URL}
	keywords := props.ParseKeywords(spec, kw)
	if e.options.IgnoreKeywords {
		return keywords, nil
	}
	err := e.db.Status(ctx, node.Path, wc.StatusOptions{Depth: svn.DepthEmpty}, func(s *wc.Status) error {
		if s.TextStatus != wc.StatusNormal {
			kw.Date = stat.ModTime()
			keywords = props.ParseModifiedKeywords(spec, kw)
		}
		return nil
	})
	return keywords, err
}

func (e *workingExporter) external(ctx context.Context, ext wc.External) error {
	src, err := e.db.ExternalPath(ext.LocalPath)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(e.root, src)
	if err != nil {
		return fmt.Errorf("export external path: %w", err)
	}
	if !filepath.IsLocal(rel) || rel == "." {
		return nil
	}
	if ext.Kind == svn.NodeFile {
		info, infoErr := e.db.Info(ctx, src)
		if errors.Is(infoErr, svn.ErrWCPathNotFound) {
			return nil
		}
		if infoErr != nil {
			return infoErr
		}
		return e.exportExternal(ctx, e.db, info, rel)
	}
	nested, err := wc.Open(ctx, src, wc.Options{Callbacks: e.client.Callbacks})
	if errors.Is(err, svn.ErrWCNotWorkingCopy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = nested.Close() }()
	if nested.RootPath() != src {
		return nil
	}
	info, err := nested.Info(ctx, src)
	if err != nil {
		return err
	}
	return e.exportExternal(ctx, nested, info, rel)
}

func (e *workingExporter) exportExternal(ctx context.Context, db *wc.Database, info *wc.Info, rel string) error {
	destination := filepath.Join(e.destination, rel)
	// The depth of the export can leave out the parent.
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil { //nolint:gosec // exported directory respects user umask
		return fmt.Errorf("create export directory: %w", err)
	}
	return e.client.exportWorkingTree(ctx, db, info, destination, e.options)
}

func resolveExportExternalURL(repositoryRoot, definingURL, value string) (string, error) {
	root, err := url.Parse(repositoryRoot)
	if err != nil {
		return "", fmt.Errorf("parse repository root URL: %w", err)
	}
	switch {
	case strings.HasPrefix(value, "^/"):
		joined, joinErr := url.JoinPath(repositoryRoot, strings.TrimPrefix(value, "^/"))
		if joinErr != nil {
			return "", fmt.Errorf("join external URL: %w", joinErr)
		}
		return joined, nil
	case strings.HasPrefix(value, "//"):
		return root.Scheme + ":" + value, nil
	case strings.HasPrefix(value, "/"):
		return root.Scheme + "://" + root.Host + path.Clean(value), nil
	case strings.Contains(value, "://"):
		return value, nil
	default:
		base, parseErr := url.Parse(strings.TrimSuffix(definingURL, "/") + "/")
		if parseErr != nil {
			return "", fmt.Errorf("parse defining URL: %w", parseErr)
		}
		reference, parseErr := url.Parse(value)
		if parseErr != nil {
			return "", fmt.Errorf("parse external URL: %w", parseErr)
		}
		return base.ResolveReference(reference).String(), nil
	}
}

func copyExportPath(source, destination string, info os.FileInfo, options ExportOptions, properties svn.Props, keywords props.KeywordValues) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return copyExportSymlink(source, destination, options.Force)
	}
	if !info.Mode().IsRegular() {
		return svn.ErrWCObstructedUpdate
	}
	if dst, err := os.Lstat(destination); err == nil && (os.SameFile(info, dst) || !dst.Mode().IsRegular()) {
		return svn.ErrWCObstructedUpdate
	}
	input, err := os.Open(source) //nolint:gosec // versioned path inside the working copy
	if err != nil {
		return fmt.Errorf("open export source: %w", err)
	}
	defer func() { _ = input.Close() }()
	flag := os.O_WRONLY | os.O_CREATE
	if options.Force {
		flag |= os.O_TRUNC
	} else {
		flag |= os.O_EXCL
	}
	output, err := os.OpenFile(destination, flag, info.Mode().Perm()) //nolint:gosec // caller-selected export destination
	if err != nil {
		return fmt.Errorf("create export file: %w", err)
	}
	copyErr := translateExport(input, output, options, properties, keywords)
	closeErr := output.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return fmt.Errorf("close export file: %w", closeErr)
	}
	return nil
}

func copyExportSymlink(source, destination string, force bool) error {
	target, err := os.Readlink(source)
	if err != nil {
		return fmt.Errorf("read export symlink: %w", err)
	}
	if force {
		_ = os.Remove(destination)
	}
	if err := os.Symlink(target, destination); err != nil {
		return fmt.Errorf("create export symlink: %w", err)
	}
	return nil
}

func translateExport(input io.Reader, output io.Writer, options ExportOptions, properties svn.Props, keywords props.KeywordValues) error {
	eol := string(properties[props.EOLStyle])
	if eol == "native" && options.NativeEOL != "" {
		eol = options.NativeEOL
	}
	if eol == "" && len(keywords) == 0 {
		_, err := io.Copy(output, input)
		return err
	}
	err := props.Translate(input, output, eol, keywords, !options.IgnoreKeywords, false)
	if errors.Is(err, svn.ErrIOInconsistentEol) {
		return svn.ErrIOInconsistentEol
	}
	return err
}
