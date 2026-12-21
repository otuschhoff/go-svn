package radav

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

const (
	opUpdate = "update"
	opSwitch = "switch"
	opStatus = "status"
	opDiff   = "diff"
	opReplay = "replay"

	headerDeltaBase      = "SVN-Delta-Base"
	headerAcceptEncoding = "Accept-Encoding"
	encodingSvndiff      = "svndiff"
	encodingBase64       = "base64"

	maxEditorDepth        = 4096
	diffSkeltaFlushBatch  = 50
	skeltaPrefetchWorkers = 4
	maxPrefetchMemBytes   = 256 << 10
	fetchChunkSize        = 32 << 10
)

type reportEntry struct {
	path       string
	url        string
	revision   svn.Revnum
	depth      svn.Depth
	startEmpty bool
	lockToken  string
	deleted    bool
}

type updateReporter struct {
	session      *Session
	editor       delta.Editor
	operation    string
	revision     svn.Revnum
	target       string
	depth        svn.Depth
	switchURL    string
	sendCopyfrom bool
	ignore       bool
	textDeltas   bool

	mu         sync.Mutex
	entries    []reportEntry
	done       bool
	cancel     context.CancelFunc
	abortErr   func() error
	afterAbort func(func()) func() bool
}

type editorNode struct {
	name         string
	dir          delta.DirEditor
	file         delta.FileEditor
	checkedIn    string
	fetchFile    bool
	baseChecksum string
	deltaBase    string
}

// DoUpdate starts a DAV update report driving editor.
func (session *Session) DoUpdate(ctx context.Context, revision svn.Revnum, target string, depth svn.Depth, sendCopyfrom, ignoreAncestry bool, editor delta.Editor) (ra.Reporter, error) {
	return session.startReport(ctx, &updateReporter{
		session: session, operation: opUpdate, revision: revision, target: target,
		depth: depth, sendCopyfrom: sendCopyfrom, ignore: ignoreAncestry, textDeltas: true, editor: editor,
	})
}

// DoSwitch starts a DAV switch report driving editor.
func (session *Session) DoSwitch(ctx context.Context, revision svn.Revnum, target string, depth svn.Depth, switchURL string, sendCopyfrom, ignoreAncestry bool, editor delta.Editor) (ra.Reporter, error) {
	return session.startReport(ctx, &updateReporter{
		session: session, operation: opSwitch, revision: revision, target: target,
		depth: depth, switchURL: switchURL, sendCopyfrom: sendCopyfrom, ignore: ignoreAncestry, textDeltas: true, editor: editor,
	})
}

// DoStatus starts a DAV status report driving editor.
func (session *Session) DoStatus(ctx context.Context, target string, revision svn.Revnum, depth svn.Depth, editor delta.Editor) (ra.Reporter, error) {
	return session.startReport(ctx, &updateReporter{
		session: session, operation: opStatus, revision: revision, target: target,
		depth: depth, editor: editor,
	})
}

// DoDiff starts a DAV diff report driving editor.
func (session *Session) DoDiff(ctx context.Context, revision svn.Revnum, target string, depth svn.Depth, ignoreAncestry, textDeltas bool, versusURL string, editor delta.Editor) (ra.Reporter, error) {
	return session.startReport(ctx, &updateReporter{
		session: session, operation: opDiff, revision: revision, target: target,
		depth: depth, switchURL: versusURL, ignore: ignoreAncestry, textDeltas: textDeltas, editor: editor,
	})
}

func (session *Session) startReport(ctx context.Context, r *updateReporter) (ra.Reporter, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("start %s report: %w", r.operation, err)
	}
	if r.editor == nil {
		return nil, fmt.Errorf("%w: nil editor", svn.ErrIncorrectParams)
	}
	if err := validateRelpath(r.target); err != nil {
		return nil, err
	}
	reportCtx, cancel := context.WithCancel(ctx)
	r.cancel = cancel
	r.abortErr = reportCtx.Err
	r.afterAbort = func(fn func()) func() bool { return context.AfterFunc(reportCtx, fn) }
	return r, nil
}

func (reporter *updateReporter) checkActive(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("report canceled: %w", err)
	}
	if err := reporter.abortErr(); err != nil {
		return fmt.Errorf("report canceled: %w", err)
	}
	if reporter.done {
		return fmt.Errorf("%w: report complete", svn.ErrIncorrectParams)
	}
	return nil
}

func (reporter *updateReporter) SetPath(ctx context.Context, name string, revision svn.Revnum, depth svn.Depth, startEmpty bool, lockToken string) error {
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if err := reporter.checkActive(ctx); err != nil {
		return err
	}
	if err := validateRelpath(name); err != nil {
		return err
	}
	reporter.entries = append(reporter.entries, reportEntry{path: name, revision: revision, depth: depth, startEmpty: startEmpty, lockToken: lockToken})
	return nil
}

func (reporter *updateReporter) LinkPath(ctx context.Context, name, rawURL string, revision svn.Revnum, depth svn.Depth, startEmpty bool, lockToken string) error {
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if err := reporter.checkActive(ctx); err != nil {
		return err
	}
	if err := validateRelpath(name); err != nil {
		return err
	}
	// libsvn_ra_serf/update.c:2118-2138 sends a decoded repository fspath.
	rel, ok := svnpath.URISkipAncestor(reporter.session.info.RepositoryRoot, rawURL)
	if !ok {
		return svn.ErrRAIllegalURL
	}
	if err := validateRelpath(rel); err != nil {
		return err
	}
	reporter.entries = append(reporter.entries, reportEntry{path: name, url: "/" + rel, revision: revision, depth: depth, startEmpty: startEmpty, lockToken: lockToken})
	return nil
}

func (reporter *updateReporter) DeletePath(ctx context.Context, name string) error {
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if err := reporter.checkActive(ctx); err != nil {
		return err
	}
	if err := validateRelpath(name); err != nil {
		return err
	}
	reporter.entries = append(reporter.entries, reportEntry{path: name, deleted: true})
	return nil
}

func (reporter *updateReporter) AbortReport(ctx context.Context) error {
	reporter.mu.Lock()
	reporter.done = true
	cancel := reporter.cancel
	reporter.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("abort report: %w", err)
	}
	return nil
}

func (reporter *updateReporter) FinishReport(ctx context.Context) error {
	reporter.mu.Lock()
	if err := reporter.checkActive(ctx); err != nil {
		reporter.mu.Unlock()
		return err
	}
	reporter.done = true
	body := reporter.requestBody()
	reporter.mu.Unlock()

	runCtx, runCancel := context.WithCancel(ctx)
	stopAfter := reporter.afterAbort(runCancel)
	defer func() {
		stopAfter()
		runCancel()
		reporter.cancel()
	}()

	reportURL, err := reporter.session.reportResource(runCtx)
	if err != nil {
		return err
	}
	err = reporter.session.report(runCtx, reportURL, body, func(decoder *xml.Decoder) error {
		return reporter.session.driveEditor(runCtx, decoder, reporter.editor, reporter.operation, reporter.textDeltas)
	})
	if err != nil {
		if abortErr := reporter.editor.AbortEdit(ctx); abortErr != nil {
			return errors.Join(err, fmt.Errorf("abort edit: %w", abortErr))
		}
	}
	return err
}

func writeXMLTag(buf *bytes.Buffer, name, value string) {
	buf.WriteByte('<')
	buf.WriteString(name)
	buf.WriteByte('>')
	writeXMLEscaped(buf, value)
	buf.WriteString("</")
	buf.WriteString(name)
	buf.WriteByte('>')
}

func writeXMLEscaped(buf *bytes.Buffer, value string) {
	if !strings.ContainsAny(value, "&<>'\"") {
		buf.WriteString(value)
		return
	}
	_ = xml.EscapeText(buf, []byte(value))
}

func (reporter *updateReporter) requestBody() []byte {
	var body bytes.Buffer
	body.Grow(256 + 64*len(reporter.entries))
	bulk := strings.EqualFold(reporter.session.info.BulkUpdates, "prefer")
	body.WriteString(`<S:update-report xmlns:S="svn:"`)
	if bulk {
		body.WriteString(` send-all="true"`)
	}
	body.WriteByte('>')
	if !bulk {
		writeXMLTag(&body, "S:include-props", "yes")
	}
	source := reporter.session.url
	if parsed, err := url.Parse(source); err == nil {
		source = parsed.EscapedPath()
	}
	writeXMLTag(&body, "S:src-path", source)
	if reporter.switchURL != "" {
		writeXMLTag(&body, "S:dst-path", reporter.switchURL)
	}
	if reporter.revision.IsValid() {
		var revBuf [20]byte
		writeXMLTag(&body, "S:target-revision", string(strconv.AppendInt(revBuf[:0], int64(reporter.revision), 10)))
	}
	if reporter.target != "" {
		writeXMLTag(&body, "S:update-target", reporter.target)
	}
	writeXMLTag(&body, "S:depth", reporter.depth.String())
	if reporter.depth == svn.DepthFiles || reporter.depth == svn.DepthEmpty {
		writeXMLTag(&body, "S:recursive", "no")
	}
	if reporter.ignore {
		writeXMLTag(&body, "S:ignore-ancestry", "yes")
	}
	if reporter.sendCopyfrom {
		writeXMLTag(&body, "S:send-copyfrom-args", "yes")
	}
	if !reporter.textDeltas {
		writeXMLTag(&body, "S:text-deltas", "no")
	}
	for _, entry := range reporter.entries {
		writeReportEntry(&body, entry)
	}
	body.WriteString(`</S:update-report>`)
	return body.Bytes()
}

func writeReportEntry(body *bytes.Buffer, entry reportEntry) {
	if entry.deleted {
		body.WriteString(`<S:missing>`)
		writeXMLEscaped(body, entry.path)
		body.WriteString(`</S:missing>`)
		return
	}
	var revBuf [20]byte
	body.WriteString(`<S:entry rev="`)
	body.Write(strconv.AppendInt(revBuf[:0], int64(entry.revision), 10))
	body.WriteByte('"')
	if entry.depth != svn.DepthUnknown {
		body.WriteString(` depth="`)
		body.WriteString(entry.depth.String())
		body.WriteByte('"')
	}
	if entry.startEmpty {
		body.WriteString(` start-empty="true"`)
	}
	if entry.lockToken != "" {
		body.WriteString(` lock-token="`)
		writeXMLEscaped(body, entry.lockToken)
		body.WriteByte('"')
	}
	if entry.url != "" {
		body.WriteString(` linkpath="`)
		writeXMLEscaped(body, entry.url)
		body.WriteByte('"')
	}
	body.WriteByte('>')
	writeXMLEscaped(body, entry.path)
	body.WriteString(`</S:entry>`)
}

type editorDriver struct {
	session       *Session
	decoder       *xml.Decoder
	editor        delta.Editor
	operation     string
	textDeltas    bool
	explicitClose bool
	skelta        bool
	rootOpened    bool
	reportEnded   bool
	stack         []editorNode
	pending       []editorNode
}

func (session *Session) driveEditor(ctx context.Context, decoder *xml.Decoder, editor delta.Editor, operation string, textDeltas bool) error {
	d := &editorDriver{
		session:       session,
		decoder:       decoder,
		editor:        editor,
		operation:     operation,
		textDeltas:    textDeltas,
		explicitClose: operation == opReplay,
	}
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("editor drive canceled: %w", err)
		}
		token, err := d.decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("decode editor xml: %w", err)
		}
		if err := d.handleToken(ctx, token); err != nil {
			return err
		}
	}
	if len(d.stack) != 0 {
		return malformed("unclosed editor nodes")
	}
	if d.explicitClose {
		return nil
	}
	if err := d.editor.CloseEdit(ctx); err != nil {
		return fmt.Errorf("close edit: %w", err)
	}
	return nil
}

func (d *editorDriver) pushNode(node editorNode) error {
	if len(d.stack) >= maxEditorDepth {
		return malformed("editor directory nesting exceeds %d levels", maxEditorDepth)
	}
	d.stack = append(d.stack, node)
	return nil
}

func (d *editorDriver) flush(ctx context.Context) error {
	// Serf processes inline deletions while skelta GETs are pending
	// (libsvn_ra_serf/update.c:243-256,1846-1864). Queue batons, not bodies.
	if len(d.pending) == 0 {
		return nil
	}
	if len(d.pending) == 1 {
		node := d.pending[0]
		clear(d.pending)
		d.pending = d.pending[:0]
		if err := d.session.fetchDelta(ctx, node.file, node.checkedIn, node.deltaBase, node.baseChecksum); err != nil {
			return err
		}
		if err := node.file.Close(ctx, nil); err != nil {
			return fmt.Errorf("close fetched file: %w", err)
		}
		return nil
	}
	batch := d.pending
	d.pending = nil
	return d.session.flushBatchConcurrently(ctx, batch)
}

func (d *editorDriver) parentDir(action string) (delta.DirEditor, error) {
	if len(d.stack) == 0 || d.stack[len(d.stack)-1].dir == nil {
		return nil, malformed("%s without parent", action)
	}
	return d.stack[len(d.stack)-1].dir, nil
}

func (d *editorDriver) topFile(action string) (*editorNode, error) {
	if len(d.stack) == 0 || d.stack[len(d.stack)-1].file == nil {
		return nil, malformed("%s without file", action)
	}
	return &d.stack[len(d.stack)-1], nil
}

func (d *editorDriver) handleToken(ctx context.Context, token xml.Token) error {
	switch value := token.(type) {
	case xml.CharData:
		if d.explicitClose && strings.TrimSpace(string(value)) != "" {
			return malformed("unexpected replay text")
		}
	case xml.StartElement:
		return d.handleStartElement(ctx, value)
	case xml.EndElement:
		return d.handleEndElement(ctx, value)
	}
	return nil
}

func (d *editorDriver) handleStartElement(ctx context.Context, value xml.StartElement) error {
	if d.explicitClose {
		skip, err := d.validateReplayStart(value)
		if err != nil || skip {
			return err
		}
	}
	if value.Name.Space == nsDAV && value.Name.Local == "href" {
		return d.handleHref(value)
	}
	if value.Name.Space != nsSVN {
		return nil
	}
	return d.handleSVNStart(ctx, value)
}

func (d *editorDriver) validateReplayStart(value xml.StartElement) (bool, error) {
	if d.reportEnded {
		return false, malformed("multiple replay reports")
	}
	if value.Name.Space != nsSVN {
		if err := d.decoder.Skip(); err != nil {
			return false, fmt.Errorf("skip replay element: %w", err)
		}
		return true, nil
	}
	return false, validateReplayCommand(d.decoder, value, d.stack)
}

func (d *editorDriver) handleHref(value xml.StartElement) error {
	if len(d.stack) == 0 || d.stack[len(d.stack)-1].file == nil {
		return nil
	}
	var href string
	if err := d.decoder.DecodeElement(&href, &value); err != nil {
		return fmt.Errorf("decode href: %w", err)
	}
	d.stack[len(d.stack)-1].checkedIn = strings.TrimSpace(href)
	return nil
}

func validateUpdateEntryName(op, name string) error {
	if name == "" || strings.Contains(name, "/") || !svnpath.RelpathIsCanonical(name) {
		return malformed("%s has invalid entry name %q", op, name)
	}
	return nil
}

func (d *editorDriver) resolveCallbackName(local, name string) (string, error) {
	if d.explicitClose {
		return name, nil
	}
	switch local {
	case "open-directory":
		if len(d.stack) == 0 {
			if name != "" {
				return "", malformed("root open-directory has unexpected name %q", name)
			}
			return "", nil
		}
		if err := validateUpdateEntryName(local, name); err != nil {
			return "", err
		}
	case "add-directory", "open-file", "add-file", "delete-entry", "absent-directory", "absent-file":
		if err := validateUpdateEntryName(local, name); err != nil {
			return "", err
		}
	}
	if len(d.stack) > 0 && d.stack[len(d.stack)-1].name != "" {
		return path.Join(d.stack[len(d.stack)-1].name, name), nil
	}
	return name, nil
}

func (d *editorDriver) handleSVNStart(ctx context.Context, value xml.StartElement) error {
	name := attribute(value, "name")
	callbackName, err := d.resolveCallbackName(value.Name.Local, name)
	if err != nil {
		return err
	}
	revision := revisionAttribute(value, "rev")
	switch value.Name.Local {
	case "update-report":
		d.skelta = attribute(value, "send-all") != "true"
		return nil
	case "target-revision":
		if err := d.editor.SetTargetRevision(ctx, revision); err != nil {
			return fmt.Errorf("set target revision: %w", err)
		}
		return nil
	case "open-root", "open-directory", "add-directory":
		return d.handleDirStart(ctx, value, callbackName, revision)
	case "open-file", "add-file":
		return d.handleFileStart(ctx, value, callbackName, revision)
	case "delete-entry", "absent-directory", "absent-file":
		return d.handleDirEntryStart(ctx, value.Name.Local, callbackName, revision)
	case "set-prop", "remove-prop", "change-dir-prop", "change-file-prop":
		return d.handlePropStart(ctx, value, name)
	case "txdelta", "apply-textdelta":
		return d.handleDeltaStart(ctx, value)
	case "fetch-file":
		node, fetchErr := d.topFile("fetch-file")
		if fetchErr != nil {
			return fetchErr
		}
		node.fetchFile = true
		node.baseChecksum = attribute(value, "base-checksum")
		return nil
	case "close-file", "close-directory":
		return d.handleExplicitClose(ctx, value)
	default:
		return nil
	}
}

func (d *editorDriver) handleDirStart(ctx context.Context, value xml.StartElement, callbackName string, revision svn.Revnum) error {
	switch value.Name.Local {
	case "open-root":
		return d.openRootDir(ctx, revision)
	case "open-directory":
		return d.openSubDir(ctx, callbackName, revision)
	case "add-directory":
		parent, err := d.parentDir("add-directory")
		if err != nil {
			return err
		}
		copyFrom, err := parseCopySource(value)
		if err != nil {
			return err
		}
		directory, err := parent.AddDirectory(ctx, callbackName, copyFrom)
		if err != nil {
			return fmt.Errorf("add directory %s: %w", callbackName, err)
		}
		return d.pushNode(editorNode{name: callbackName, dir: directory})
	}
	return nil
}

func (d *editorDriver) openRootDir(ctx context.Context, revision svn.Revnum) error {
	if d.rootOpened {
		return malformed("multiple editor roots")
	}
	d.rootOpened = true
	directory, err := d.editor.OpenRoot(ctx, revision)
	if err != nil {
		return fmt.Errorf("open root: %w", err)
	}
	return d.pushNode(editorNode{dir: directory})
}

func (d *editorDriver) openSubDir(ctx context.Context, callbackName string, revision svn.Revnum) error {
	if len(d.stack) == 0 && !d.explicitClose {
		return d.openRootDir(ctx, revision)
	}
	parent, err := d.parentDir("open-directory")
	if err != nil {
		return err
	}
	directory, err := parent.OpenDirectory(ctx, callbackName, revision)
	if err != nil {
		return fmt.Errorf("open directory %s: %w", callbackName, err)
	}
	return d.pushNode(editorNode{name: callbackName, dir: directory})
}

func (d *editorDriver) handleFileStart(ctx context.Context, value xml.StartElement, callbackName string, revision svn.Revnum) error {
	parent, err := d.parentDir(value.Name.Local)
	if err != nil {
		return err
	}
	if value.Name.Local == "open-file" {
		file, openErr := parent.OpenFile(ctx, callbackName, revision)
		if openErr != nil {
			return fmt.Errorf("open file %s: %w", callbackName, openErr)
		}
		return d.pushNode(editorNode{name: callbackName, file: file, deltaBase: d.session.httpV2RevisionURL(revision, callbackName)})
	}
	copyFrom, err := parseCopySource(value)
	if err != nil {
		return err
	}
	file, addErr := parent.AddFile(ctx, callbackName, copyFrom)
	if addErr != nil {
		return fmt.Errorf("add file %s: %w", callbackName, addErr)
	}
	deltaBase := ""
	if copyFrom != nil {
		deltaBase = d.session.httpV2RevisionURL(copyFrom.Rev, strings.TrimPrefix(copyFrom.Path, "/"))
	}
	// libsvn_ra_serf/update.c:1622: skelta adds imply a GET.
	return d.pushNode(editorNode{name: callbackName, file: file, deltaBase: deltaBase, fetchFile: d.skelta})
}

func (d *editorDriver) handleDirEntryStart(ctx context.Context, local, callbackName string, revision svn.Revnum) error {
	parent, err := d.parentDir(local)
	if err != nil {
		return err
	}
	switch local {
	case "delete-entry":
		if err := parent.DeleteEntry(ctx, callbackName, revision); err != nil {
			return fmt.Errorf("delete entry %s: %w", callbackName, err)
		}
	case "absent-directory":
		if err := parent.AbsentDirectory(ctx, callbackName); err != nil {
			return fmt.Errorf("absent directory %s: %w", callbackName, err)
		}
	case "absent-file":
		if err := parent.AbsentFile(ctx, callbackName); err != nil {
			return fmt.Errorf("absent file %s: %w", callbackName, err)
		}
	}
	return nil
}

func (d *editorDriver) decodePropValue(value xml.StartElement, name string) ([]byte, error) {
	if value.Name.Local == "remove-prop" || attribute(value, "del") != "" {
		return nil, nil
	}
	var text string
	if err := d.decoder.DecodeElement(&text, &value); err != nil {
		return nil, fmt.Errorf("decode property %s: %w", name, err)
	}
	if !d.explicitClose && attribute(value, "encoding") != encodingBase64 {
		return []byte(text), nil
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(text))
	if err != nil {
		return nil, malformed("invalid property encoding")
	}
	return decoded, nil
}

func (d *editorDriver) handlePropStart(ctx context.Context, value xml.StartElement, name string) error {
	data, err := d.decodePropValue(value, name)
	if err != nil {
		return err
	}
	if len(d.stack) == 0 {
		return malformed("property without node")
	}
	top := d.stack[len(d.stack)-1]
	local := value.Name.Local
	if top.file != nil {
		if local == "change-dir-prop" {
			return malformed("change-dir-prop on file node")
		}
		if err := top.file.ChangeProp(ctx, name, data); err != nil {
			return fmt.Errorf("change file prop %s: %w", name, err)
		}
		return nil
	}
	if top.dir == nil || local == "change-file-prop" {
		return malformed("invalid %s without directory node", local)
	}
	if err := top.dir.ChangeProp(ctx, name, data); err != nil {
		return fmt.Errorf("change dir prop %s: %w", name, err)
	}
	return nil
}

func (d *editorDriver) handleDeltaStart(ctx context.Context, value xml.StartElement) error {
	node, err := d.topFile("txdelta")
	if err != nil {
		return err
	}
	var text string
	if err := d.decoder.DecodeElement(&text, &value); err != nil {
		return fmt.Errorf("decode txdelta: %w", err)
	}
	checksum := attribute(value, "base-checksum")
	if checksum == "" {
		checksum = attribute(value, "checksum")
	}
	node.fetchFile = false
	return applyEncodedDelta(ctx, node.file, checksum, text)
}

func (d *editorDriver) handleExplicitClose(ctx context.Context, value xml.StartElement) error {
	if !d.explicitClose {
		return nil
	}
	if value.Name.Local == "close-file" {
		return d.closeExplicitFile(ctx, value)
	}
	if _, err := d.parentDir("close-directory"); err != nil {
		return err
	}
	node := d.stack[len(d.stack)-1]
	d.stack = d.stack[:len(d.stack)-1]
	if err := node.dir.Close(ctx); err != nil {
		return fmt.Errorf("close directory: %w", err)
	}
	return nil
}

func (d *editorDriver) closeExplicitFile(ctx context.Context, value xml.StartElement) error {
	if _, err := d.topFile("close-file"); err != nil {
		return err
	}
	node := d.stack[len(d.stack)-1]
	d.stack = d.stack[:len(d.stack)-1]
	var checksum *svn.Checksum
	if raw := attribute(value, "checksum"); raw != "" {
		parsed, err := svn.ParseChecksum(raw)
		if err != nil {
			return fmt.Errorf("parse close-file checksum: %w", err)
		}
		checksum = &parsed
	}
	if err := node.file.Close(ctx, checksum); err != nil {
		return fmt.Errorf("close file: %w", err)
	}
	return nil
}

func (d *editorDriver) handleEndElement(ctx context.Context, value xml.EndElement) error {
	if value.Name.Space != nsSVN {
		return nil
	}
	if d.explicitClose {
		if value.Name.Local == "editor-report" {
			d.reportEnded = true
		}
		return nil
	}
	switch value.Name.Local {
	case "open-file", "add-file":
		if _, err := d.topFile(value.Name.Local); err != nil {
			return err
		}
		node := d.stack[len(d.stack)-1]
		d.stack = d.stack[:len(d.stack)-1]
		return d.finishFile(ctx, node)
	case "open-directory", "add-directory", "open-root":
		if err := d.flush(ctx); err != nil {
			return err
		}
		if _, err := d.parentDir(value.Name.Local); err != nil {
			return err
		}
		node := d.stack[len(d.stack)-1]
		d.stack = d.stack[:len(d.stack)-1]
		if err := node.dir.Close(ctx); err != nil {
			return fmt.Errorf("close directory: %w", err)
		}
		return nil
	default:
		return nil
	}
}

func (d *editorDriver) finishFile(ctx context.Context, node editorNode) error {
	if node.fetchFile && !d.textDeltas {
		h, err := node.file.ApplyTextDelta(ctx, nil)
		if err != nil {
			return fmt.Errorf("apply empty text delta: %w", err)
		}
		if err := h.Close(); err != nil {
			return fmt.Errorf("close empty text delta: %w", err)
		}
		if err := node.file.Close(ctx, nil); err != nil {
			return fmt.Errorf("close file: %w", err)
		}
		return nil
	}
	if node.fetchFile {
		d.pending = append(d.pending, node)
		if d.operation != opDiff || len(d.pending) == diffSkeltaFlushBatch {
			return d.flush(ctx)
		}
		return nil
	}
	if err := node.file.Close(ctx, nil); err != nil {
		return fmt.Errorf("close file: %w", err)
	}
	return nil
}

func applyEncodedDelta(ctx context.Context, file delta.FileEditor, baseChecksum, encoded string) error {
	base, err := parseOptionalChecksum(baseChecksum)
	if err != nil {
		return err
	}
	handler, err := file.ApplyTextDelta(ctx, base)
	if err != nil {
		return fmt.Errorf("apply inline text delta: %w", err)
	}
	reader := base64.NewDecoder(base64.StdEncoding, strings.NewReader(strings.TrimSpace(encoded)))
	return streamSvndiffDelta(ctx, reader, handler)
}

func parseOptionalChecksum(raw string) (*svn.Checksum, error) {
	if raw == "" {
		return nil, nil
	}
	parsed, err := svn.ParseChecksum(raw)
	if err != nil {
		return nil, fmt.Errorf("parse base checksum: %w", err)
	}
	return &parsed, nil
}

func (session *Session) httpV2RevisionURL(revision svn.Revnum, name string) string {
	if !revision.IsValid() || session.info.RevRootStub == "" {
		return ""
	}
	stub, err := resolveURL(session.url, session.info.RevRootStub)
	if err != nil {
		return ""
	}
	return appendURLPath(stub, strconv.FormatInt(int64(revision), 10), name)
}

//nolint:gochecknoglobals // process-wide sync.Pool for skelta GET scratch buffers
var fetchBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, fetchChunkSize)
		return &buf
	},
}

func (session *Session) resolveSkeltaURL(href string) (string, error) {
	if href == "" {
		return "", malformed("fetch-file without href")
	}
	resource, err := resolveURL(session.url, href)
	if err != nil {
		return "", err
	}
	baseURL, baseErr := url.Parse(session.url)
	targetURL, targetErr := url.Parse(resource)
	if baseErr != nil || targetErr != nil || authOriginKey(baseURL.Scheme, baseURL.Host) != authOriginKey(targetURL.Scheme, targetURL.Host) {
		return "", fmt.Errorf("%w: cross-origin skelta href %q", svn.ErrRAIllegalURL, href)
	}
	return resource, nil
}

func (session *Session) openDeltaResponse(ctx context.Context, href, deltaBase string) (*http.Response, error) {
	resource, err := session.resolveSkeltaURL(href)
	if err != nil {
		return nil, err
	}
	headers := make(http.Header)
	if deltaBase != "" {
		headers.Set(headerDeltaBase, deltaBase)
		headers.Set(headerAcceptEncoding, encodingSvndiff)
	}
	response, err := session.transport.request(ctx, http.MethodGet, resource, nil, headers)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		defer drainAndClose(response.Body)
		return nil, responseError(response)
	}
	if returnedBase := response.Header.Get(headerDeltaBase); returnedBase != "" && returnedBase != deltaBase {
		defer drainAndClose(response.Body)
		return nil, fmt.Errorf("%w: unexpected delta base %q", svn.ErrRADAVRequestFailed, returnedBase)
	}
	return response, nil
}

func (session *Session) fetchDelta(ctx context.Context, file delta.FileEditor, href, deltaBase, baseChecksum string) error {
	response, err := session.openDeltaResponse(ctx, href, deltaBase) //nolint:bodyclose // closed via defer drainAndClose(response.Body)
	if err != nil {
		return err
	}
	defer drainAndClose(response.Body)
	return applyDeltaBody(ctx, file, baseChecksum, response.Header.Get("Content-Type"), response.Body)
}

func applyDeltaBody(ctx context.Context, file delta.FileEditor, baseChecksum, contentType string, body io.Reader) error {
	base, err := parseOptionalChecksum(baseChecksum)
	if err != nil {
		return err
	}
	handler, err := file.ApplyTextDelta(ctx, base)
	if err != nil {
		return fmt.Errorf("apply text delta: %w", err)
	}
	mediaType, _, _ := strings.Cut(contentType, ";")
	if !strings.EqualFold(strings.TrimSpace(mediaType), davxml.Svndiff) {
		return streamPlainDelta(ctx, body, handler)
	}
	return streamSvndiffDelta(ctx, body, handler)
}

type prefetchedSkelta struct {
	done        chan struct{}
	contentType string
	mem         []byte
	spill       *os.File
	err         error
}

func (p *prefetchedSkelta) close() {
	if p.spill != nil {
		name := p.spill.Name()
		_ = p.spill.Close()
		_ = os.Remove(name)
		p.spill = nil
	}
}

func (p *prefetchedSkelta) reader() io.Reader {
	if p.spill != nil {
		return p.spill
	}
	return bytes.NewReader(p.mem)
}

func (session *Session) flushBatchConcurrently(ctx context.Context, batch []editorNode) error {
	fetchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	slots := make([]prefetchedSkelta, len(batch))
	for i := range slots {
		slots[i].done = make(chan struct{})
	}
	defer func() {
		for i := range slots {
			<-slots[i].done
			slots[i].close()
		}
	}()

	sem := make(chan struct{}, skeltaPrefetchWorkers)
	for i := range batch {
		go func(idx int, node editorNode) {
			defer close(slots[idx].done)
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-fetchCtx.Done():
				slots[idx].err = fmt.Errorf("prefetch canceled: %w", fetchCtx.Err())
				return
			}
			slots[idx].prefetch(fetchCtx, session, node.checkedIn, node.deltaBase)
		}(i, batch[i])
	}

	for i, node := range batch {
		<-slots[i].done
		if slots[i].err != nil {
			cancel()
			return slots[i].err
		}
		err := applyDeltaBody(ctx, node.file, node.baseChecksum, slots[i].contentType, slots[i].reader())
		slots[i].close()
		if err != nil {
			cancel()
			return err
		}
		if closeErr := node.file.Close(ctx, nil); closeErr != nil {
			cancel()
			return fmt.Errorf("close fetched file: %w", closeErr)
		}
	}
	return nil
}

func (p *prefetchedSkelta) prefetch(ctx context.Context, session *Session, href, deltaBase string) {
	response, err := session.openDeltaResponse(ctx, href, deltaBase) //nolint:bodyclose // closed via defer drainAndClose(response.Body)
	if err != nil {
		p.err = err
		return
	}
	defer drainAndClose(response.Body)
	p.contentType = response.Header.Get("Content-Type")

	head, readErr := io.ReadAll(io.LimitReader(response.Body, maxPrefetchMemBytes+1))
	if readErr != nil {
		p.err = fmt.Errorf("prefetch skelta body: %w", readErr)
		return
	}
	if len(head) <= maxPrefetchMemBytes {
		p.mem = head
		return
	}
	p.spillToTemp(head, response.Body)
}

func (p *prefetchedSkelta) spillToTemp(head []byte, rest io.Reader) {
	f, err := os.CreateTemp("", "gosvn-skelta-*")
	if err != nil {
		p.err = fmt.Errorf("create skelta temp file: %w", err)
		return
	}
	if _, err := f.Write(head); err != nil {
		p.err = fmt.Errorf("write skelta temp file: %w", err)
		_ = f.Close()
		_ = os.Remove(f.Name())
		return
	}
	if _, err := io.Copy(f, rest); err != nil {
		p.err = fmt.Errorf("copy skelta temp file: %w", err)
		_ = f.Close()
		_ = os.Remove(f.Name())
		return
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		p.err = fmt.Errorf("rewind skelta temp file: %w", err)
		_ = f.Close()
		_ = os.Remove(f.Name())
		return
	}
	p.spill = f
}

func acquireFetchBuf() *[]byte {
	if bufPtr, ok := fetchBufPool.Get().(*[]byte); ok && bufPtr != nil {
		return bufPtr
	}
	b := make([]byte, fetchChunkSize)
	return &b
}

func streamPlainDelta(ctx context.Context, body io.Reader, handler delta.WindowHandler) error {
	bufPtr := acquireFetchBuf()
	defer fetchBufPool.Put(bufPtr)
	buffer := *bufPtr
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("fetch file canceled: %w", err)
		}
		count, readErr := body.Read(buffer)
		if count > 0 {
			window := &delta.Window{TargetLength: count, Ops: []delta.Op{{Kind: delta.OpNew, Length: count}}, NewData: bytes.Clone(buffer[:count])}
			if winErr := handler.Window(window); winErr != nil {
				return fmt.Errorf("write plain delta window: %w", winErr)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return fmt.Errorf("read fetched file: %w", readErr)
		}
	}
	if closeErr := handler.Close(); closeErr != nil {
		return fmt.Errorf("close plain delta handler: %w", closeErr)
	}
	return nil
}

func streamSvndiffDelta(ctx context.Context, body io.Reader, handler delta.WindowHandler) error {
	windows, err := delta.NewSvndiffReader(body)
	if err != nil {
		return fmt.Errorf("decode svndiff: %w", err)
	}
	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("svndiff canceled: %w", ctxErr)
		}
		window, winErr := windows.NextWindow()
		if errors.Is(winErr, io.EOF) {
			break
		}
		if winErr != nil {
			return fmt.Errorf("read svndiff window: %w", winErr)
		}
		if applyErr := handler.Window(window); applyErr != nil {
			return fmt.Errorf("apply svndiff window: %w", applyErr)
		}
	}
	if err := handler.Close(); err != nil {
		return fmt.Errorf("close svndiff delta handler: %w", err)
	}
	return nil
}

func attribute(element xml.StartElement, name string) string {
	for _, value := range element.Attr {
		if value.Name.Local == name {
			return value.Value
		}
	}
	return ""
}

func revisionAttribute(element xml.StartElement, name string) svn.Revnum {
	value, err := strconv.ParseInt(attribute(element, name), 10, 64)
	if err != nil {
		return svn.InvalidRevnum
	}
	return svn.Revnum(value)
}

func parseCopySource(element xml.StartElement) (*delta.CopySource, error) {
	name := attribute(element, "copyfrom-path")
	rawRev := attribute(element, "copyfrom-rev")
	if name == "" && rawRev == "" {
		return nil, nil
	}
	rev := revisionAttribute(element, "copyfrom-rev")
	rel := strings.TrimPrefix(name, "/")
	if name == "" || !rev.IsValid() || !svnpath.RelpathIsCanonical(rel) {
		return nil, malformed("invalid copy source %q@%s", name, rawRev)
	}
	return &delta.CopySource{Path: name, Rev: rev}, nil
}
