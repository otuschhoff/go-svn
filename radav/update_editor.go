package radav

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

const (
	opUpdate = "update"
	opSwitch = "switch"
	opStatus = "status"
	opDiff   = "diff"
	opReplay = "replay"

	encodingBase64 = "base64"

	maxEditorDepth       = 4096
	diffSkeltaFlushBatch = 50
	reportBufBaseBytes   = 256
	reportBufEntryBytes  = 64
	abortCleanupTimeout  = 5 * time.Second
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

func withoutCancel(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return context.WithoutCancel(ctx)
}

func nonNilContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (session *Session) startReport(ctx context.Context, r *updateReporter) (ra.Reporter, error) {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.editor == nil {
		return nil, svn.NewError(svn.ErrIncorrectParams, "nil editor")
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
		return err
	}
	if err := reporter.abortErr(); err != nil {
		return err
	}
	if reporter.done {
		return svn.NewError(svn.ErrIncorrectParams, "report complete")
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
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

func (reporter *updateReporter) FinishReport(ctx context.Context) error {
	ctx = nonNilContext(ctx)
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
		cleanupCtx, cancelCleanup := context.WithTimeout(withoutCancel(ctx), abortCleanupTimeout)
		abortErr := reporter.editor.AbortEdit(cleanupCtx)
		cancelCleanup()
		if abortErr != nil {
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

//nolint:gochecknoglobals // immutable XML character escaping table
var xmlEscapeReplacer = strings.NewReplacer(
	"&", "&amp;",
	"<", "&lt;",
	">", "&gt;",
	`"`, "&quot;",
	"'", "&apos;",
)

func writeXMLEscaped(buf *bytes.Buffer, value string) {
	if !strings.ContainsAny(value, "&<>'\"") {
		buf.WriteString(value)
		return
	}
	_, _ = xmlEscapeReplacer.WriteString(buf, value)
}

func (reporter *updateReporter) requestBody() []byte {
	var body bytes.Buffer
	body.Grow(reportBufBaseBytes + reportBufEntryBytes*len(reporter.entries))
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
		body.WriteString("<S:target-revision>")
		body.Write(strconv.AppendInt(revBuf[:0], int64(reporter.revision), 10))
		body.WriteString("</S:target-revision>")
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
	revRootURL    string
	textDeltas    bool
	explicitClose bool
	skelta        bool
	rootOpened    bool
	reportEnded   bool
	inCheckedIn   bool
	stack         []editorNode
	pending       []editorNode
	deltaBuf      bytes.Buffer
}

func (session *Session) driveEditor(ctx context.Context, decoder *xml.Decoder, editor delta.Editor, operation string, textDeltas bool) error {
	var revRootURL string
	if session.info.RevRootStub != "" {
		var err error
		if revRootURL, err = resolveURL(session.url, session.info.RevRootStub); err != nil {
			return err
		}
	}
	d := &editorDriver{
		session:       session,
		decoder:       decoder,
		editor:        editor,
		operation:     operation,
		revRootURL:    revRootURL,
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
	if value.Name.Space == nsDAV {
		switch value.Name.Local {
		case "checked-in":
			d.inCheckedIn = true
		case "href":
			if d.inCheckedIn {
				return d.handleHref(value)
			}
		}
		return nil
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

func (d *editorDriver) resolveCallbackName(local, name string) (string, error) {
	if d.explicitClose {
		return name, nil
	}
	if local == "open-directory" && len(d.stack) == 0 {
		if name != "" {
			return "", malformed("root open-directory has unexpected name %q", name)
		}
		return "", nil
	}
	switch local {
	case "open-directory", "add-directory", "open-file", "add-file", "delete-entry", "absent-directory", "absent-file":
		if name == "" || strings.Contains(name, "/") || !svnpath.RelpathIsCanonical(name) {
			return "", malformed("%s has invalid entry name %q", local, name)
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

func (d *editorDriver) revisionURL(revision svn.Revnum, name string) string {
	if !revision.IsValid() || d.revRootURL == "" {
		return ""
	}
	return appendURLPath(d.revRootURL, strconv.FormatInt(int64(revision), 10), name)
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
		return d.pushNode(editorNode{name: callbackName, file: file, deltaBase: d.revisionURL(revision, callbackName)})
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
		deltaBase = d.revisionURL(copyFrom.Rev, strings.TrimPrefix(copyFrom.Path, "/"))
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

const (
	// Cap inline base64 <S:txdelta> XML bodies to prevent unbounded memory
	// growth from malformed or hostile DAV servers, and release oversized
	// scratch buffers once decoded.
	maxBulkTxdeltaBytes     = 256 << 20
	maxRetainedDeltaBufSize = 1 << 20
)

func (d *editorDriver) handleDeltaStart(ctx context.Context, value xml.StartElement) error {
	node, err := d.topFile("txdelta")
	if err != nil {
		return err
	}
	// Read character data directly into a reusable buffer to avoid per-file
	// reflection and string allocation from xml.Decoder.DecodeElement.
	d.deltaBuf.Reset()
	if err := readElementText(d.decoder, &d.deltaBuf, maxBulkTxdeltaBytes); err != nil {
		return fmt.Errorf("decode txdelta: %w", err)
	}
	checksum := attribute(value, "base-checksum")
	if checksum == "" {
		checksum = attribute(value, "checksum")
	}
	node.fetchFile = false
	applyErr := applyEncodedDeltaBytes(ctx, node.file, checksum, d.deltaBuf.Bytes())
	if d.deltaBuf.Cap() > maxRetainedDeltaBufSize {
		d.deltaBuf = bytes.Buffer{}
	}
	return applyErr
}

func readElementText(decoder *xml.Decoder, dst *bytes.Buffer, maxBytes int) error {
	depth := 1
	for depth > 0 {
		token, err := decoder.Token()
		if err != nil {
			return fmt.Errorf("read xml element text: %w", err)
		}
		switch value := token.(type) {
		case xml.CharData:
			if depth == 1 {
				if dst.Len()+len(value) > maxBytes {
					return svn.NewError(svn.ErrRADAVMalformedData, fmt.Sprintf("inline txdelta exceeds %d bytes", maxBytes))
				}
				dst.Write(value)
			}
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
		}
	}
	return nil
}

func (d *editorDriver) handleExplicitClose(ctx context.Context, value xml.StartElement) error {
	if !d.explicitClose {
		return nil
	}
	if value.Name.Local == "close-file" {
		if _, err := d.topFile("close-file"); err != nil {
			return err
		}
		node := d.stack[len(d.stack)-1]
		d.stack = d.stack[:len(d.stack)-1]
		checksum, err := parseOptionalChecksum(attribute(value, "checksum"))
		if err != nil {
			return err
		}
		if closeErr := node.file.Close(ctx, checksum); closeErr != nil {
			return fmt.Errorf("close file: %w", closeErr)
		}
		return nil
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

func (d *editorDriver) handleEndElement(ctx context.Context, value xml.EndElement) error {
	if value.Name.Space == nsDAV && value.Name.Local == "checked-in" {
		d.inCheckedIn = false
		return nil
	}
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
	if err != nil || value < 0 {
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
