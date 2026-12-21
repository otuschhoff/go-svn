package radav

import (
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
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
	ctx          context.Context
	editor       delta.Editor
	operation    string
	revision     svn.Revnum
	target       string
	depth        svn.Depth
	switchURL    string
	sendCopyfrom bool
	ignore       bool
	textDeltas   bool
	entries      []reportEntry
	done         bool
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
	return session.newReporter(ctx, "update", revision, target, depth, "", sendCopyfrom, ignoreAncestry, true, editor)
}

// DoSwitch starts a DAV switch report driving editor.
func (session *Session) DoSwitch(ctx context.Context, revision svn.Revnum, target string, depth svn.Depth, switchURL string, sendCopyfrom, ignoreAncestry bool, editor delta.Editor) (ra.Reporter, error) {
	return session.newReporter(ctx, "switch", revision, target, depth, switchURL, sendCopyfrom, ignoreAncestry, true, editor)
}

// DoStatus starts a DAV status report driving editor.
func (session *Session) DoStatus(ctx context.Context, target string, revision svn.Revnum, depth svn.Depth, editor delta.Editor) (ra.Reporter, error) {
	return session.newReporter(ctx, "status", revision, target, depth, "", false, false, false, editor)
}

// DoDiff starts a DAV diff report driving editor.
func (session *Session) DoDiff(ctx context.Context, revision svn.Revnum, target string, depth svn.Depth, ignoreAncestry, textDeltas bool, versusURL string, editor delta.Editor) (ra.Reporter, error) {
	return session.newReporter(ctx, "diff", revision, target, depth, versusURL, false, ignoreAncestry, textDeltas, editor)
}

func (session *Session) newReporter(ctx context.Context, operation string, revision svn.Revnum, target string, depth svn.Depth, switchURL string, sendCopyfrom, ignore, textDeltas bool, editor delta.Editor) (ra.Reporter, error) {
	if editor == nil {
		return nil, fmt.Errorf("%w: nil editor", svn.ErrIncorrectParams)
	}
	if err := validateRelpath(target); err != nil {
		return nil, err
	}
	return &updateReporter{session: session, ctx: ctx, operation: operation, revision: revision, target: target, depth: depth, switchURL: switchURL, sendCopyfrom: sendCopyfrom, ignore: ignore, textDeltas: textDeltas, editor: editor}, nil
}

func (reporter *updateReporter) SetPath(_ context.Context, name string, revision svn.Revnum, depth svn.Depth, startEmpty bool, lockToken string) error {
	if reporter.done {
		return fmt.Errorf("%w: report complete", svn.ErrIncorrectParams)
	}
	if err := validateRelpath(name); err != nil {
		return err
	}
	reporter.entries = append(reporter.entries, reportEntry{path: name, revision: revision, depth: depth, startEmpty: startEmpty, lockToken: lockToken})
	return nil
}

func (reporter *updateReporter) LinkPath(_ context.Context, name, rawURL string, revision svn.Revnum, depth svn.Depth, startEmpty bool, lockToken string) error {
	if reporter.done {
		return fmt.Errorf("%w: report complete", svn.ErrIncorrectParams)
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

func (reporter *updateReporter) DeletePath(_ context.Context, name string) error {
	if reporter.done {
		return fmt.Errorf("%w: report complete", svn.ErrIncorrectParams)
	}
	if err := validateRelpath(name); err != nil {
		return err
	}
	reporter.entries = append(reporter.entries, reportEntry{path: name, deleted: true})
	return nil
}

func (reporter *updateReporter) AbortReport(context.Context) error { reporter.done = true; return nil }

func (reporter *updateReporter) FinishReport(ctx context.Context) error {
	if reporter.done {
		return fmt.Errorf("%w: report complete", svn.ErrIncorrectParams)
	}
	reporter.done = true
	body := reporter.requestBody()
	reportURL, err := reporter.session.reportResource(ctx)
	if err != nil {
		return err
	}
	err = reporter.session.report(ctx, reportURL, body, func(decoder *xml.Decoder) error {
		return reporter.session.driveEditor(ctx, decoder, reporter.editor, reporter.operation, reporter.textDeltas)
	})
	if err != nil {
		if abortErr := reporter.editor.AbortEdit(ctx); abortErr != nil {
			return fmt.Errorf("%w; abort edit: %v", err, abortErr)
		}
	}
	return err
}

func (reporter *updateReporter) requestBody() []byte {
	var body strings.Builder
	bulk := strings.EqualFold(reporter.session.info.BulkUpdates, "prefer")
	body.WriteString(`<S:update-report xmlns:S="svn:"`)
	if bulk {
		body.WriteString(` send-all="true"`)
	}
	body.WriteByte('>')
	if !bulk {
		xmlText(&body, "S:include-props", "yes")
	}
	source := reporter.session.url
	if parsed, err := url.Parse(source); err == nil {
		source = parsed.EscapedPath()
	}
	xmlText(&body, "S:src-path", source)
	if reporter.switchURL != "" {
		xmlText(&body, "S:dst-path", reporter.switchURL)
	}
	if reporter.revision.IsValid() {
		xmlText(&body, "S:target-revision", strconv.FormatInt(int64(reporter.revision), 10))
	}
	if reporter.target != "" {
		xmlText(&body, "S:update-target", reporter.target)
	}
	xmlText(&body, "S:depth", reporter.depth.String())
	if reporter.depth == svn.DepthFiles || reporter.depth == svn.DepthEmpty {
		xmlText(&body, "S:recursive", "no")
	}
	if reporter.ignore {
		xmlText(&body, "S:ignore-ancestry", "yes")
	}
	if reporter.sendCopyfrom {
		xmlText(&body, "S:send-copyfrom-args", "yes")
	}
	if !reporter.textDeltas {
		xmlText(&body, "S:text-deltas", "no")
	}
	xmlText(&body, "S:depth", reporter.depth.String())
	for _, entry := range reporter.entries {
		writeReportEntry(&body, entry)
	}
	body.WriteString(`</S:update-report>`)
	return []byte(body.String())
}

func writeReportEntry(body *strings.Builder, entry reportEntry) {
	if entry.deleted {
		body.WriteString(`<S:missing>`)
		_ = xml.EscapeText(body, []byte(entry.path))
		body.WriteString(`</S:missing>`)
		return
	}
	body.WriteString(`<S:entry rev="`)
	body.WriteString(strconv.FormatInt(int64(entry.revision), 10))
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
		_ = xml.EscapeText(body, []byte(entry.lockToken))
		body.WriteByte('"')
	}
	if entry.url != "" {
		body.WriteString(` linkpath="`)
		_ = xml.EscapeText(body, []byte(entry.url))
		body.WriteByte('"')
	}
	body.WriteByte('>')
	_ = xml.EscapeText(body, []byte(entry.path))
	body.WriteString(`</S:entry>`)
}

const diffSkeltaFlushBatch = 50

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
		explicitClose: operation == "replay",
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

func (d *editorDriver) flush(ctx context.Context) error {
	// Serf processes inline deletions while skelta GETs are pending
	// (libsvn_ra_serf/update.c:243-256,1846-1864). Queue batons, not bodies.
	for _, node := range d.pending {
		if err := d.session.fetchDelta(ctx, node.file, node.checkedIn, node.deltaBase, node.baseChecksum); err != nil {
			return err
		}
		if err := node.file.Close(ctx, nil); err != nil {
			return fmt.Errorf("close fetched file: %w", err)
		}
	}
	clear(d.pending)
	d.pending = d.pending[:0]
	return nil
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

func (d *editorDriver) handleSVNStart(ctx context.Context, value xml.StartElement) error {
	name := attribute(value, "name")
	callbackName := name
	if !d.explicitClose && len(d.stack) > 0 && d.stack[len(d.stack)-1].name != "" {
		callbackName = path.Join(d.stack[len(d.stack)-1].name, name)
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
		node, err := d.topFile("fetch-file")
		if err != nil {
			return err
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
		directory, err := parent.AddDirectory(ctx, callbackName, copySource(value))
		if err != nil {
			return fmt.Errorf("add directory %s: %w", callbackName, err)
		}
		d.stack = append(d.stack, editorNode{name: callbackName, dir: directory})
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
	d.stack = append(d.stack, editorNode{dir: directory})
	return nil
}

func (d *editorDriver) openSubDir(ctx context.Context, callbackName string, revision svn.Revnum) error {
	if len(d.stack) == 0 && !d.explicitClose {
		directory, err := d.editor.OpenRoot(ctx, revision)
		if err != nil {
			return fmt.Errorf("open root directory: %w", err)
		}
		d.stack = append(d.stack, editorNode{dir: directory})
		return nil
	}
	parent, err := d.parentDir("open-directory")
	if err != nil {
		return err
	}
	directory, err := parent.OpenDirectory(ctx, callbackName, revision)
	if err != nil {
		return fmt.Errorf("open directory %s: %w", callbackName, err)
	}
	d.stack = append(d.stack, editorNode{name: callbackName, dir: directory})
	return nil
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
		d.stack = append(d.stack, editorNode{name: callbackName, file: file, deltaBase: d.session.httpV2RevisionURL(revision, callbackName)})
		return nil
	}
	copyFrom := copySource(value)
	file, addErr := parent.AddFile(ctx, callbackName, copyFrom)
	if addErr != nil {
		return fmt.Errorf("add file %s: %w", callbackName, addErr)
	}
	deltaBase := ""
	if copyFrom != nil {
		deltaBase = d.session.httpV2RevisionURL(copyFrom.Rev, strings.TrimPrefix(copyFrom.Path, "/"))
	}
	// libsvn_ra_serf/update.c:1622: skelta adds imply a GET.
	d.stack = append(d.stack, editorNode{name: callbackName, file: file, deltaBase: deltaBase, fetchFile: d.skelta})
	return nil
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
	if !d.explicitClose && attribute(value, "encoding") != "base64" {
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
	if top.file != nil {
		if err := top.file.ChangeProp(ctx, name, data); err != nil {
			return fmt.Errorf("change file prop %s: %w", name, err)
		}
		return nil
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
		if d.operation != "diff" || len(d.pending) == diffSkeltaFlushBatch {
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
	var base *svn.Checksum
	if baseChecksum != "" {
		parsed, err := svn.ParseChecksum(baseChecksum)
		if err != nil {
			return err
		}
		base = &parsed
	}
	handler, err := file.ApplyTextDelta(ctx, base)
	if err != nil {
		return err
	}
	reader := base64.NewDecoder(base64.StdEncoding, strings.NewReader(strings.TrimSpace(encoded)))
	windows, err := delta.NewSvndiffReader(reader)
	if err != nil {
		return err
	}
	for {
		window, err := windows.NextWindow()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if err := handler.Window(window); err != nil {
			return err
		}
	}
	return handler.Close()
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

const fetchChunkSize = 32 << 10

//nolint:gochecknoglobals // process-wide sync.Pool for skelta GET scratch buffers
var fetchBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, fetchChunkSize)
		return &buf
	},
}

func (session *Session) fetchDelta(ctx context.Context, file delta.FileEditor, href, deltaBase, baseChecksum string) error {
	if href == "" {
		return malformed("fetch-file without href")
	}
	resource, err := resolveURL(session.url, href)
	if err != nil {
		return err
	}
	headers := make(http.Header)
	if deltaBase != "" {
		headers.Set("SVN-Delta-Base", deltaBase)
		headers.Set("Accept-Encoding", "svndiff")
	}
	response, err := session.transport.request(ctx, http.MethodGet, resource, nil, headers) //nolint:bodyclose // closed via defer drainAndClose(response.Body)
	if err != nil {
		return err
	}
	defer drainAndClose(response.Body)
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return responseError(response)
	}
	if returnedBase := response.Header.Get("SVN-Delta-Base"); returnedBase != "" && returnedBase != deltaBase {
		return fmt.Errorf("%w: unexpected delta base %q", svn.ErrRADAVRequestFailed, returnedBase)
	}
	var base *svn.Checksum
	if baseChecksum != "" {
		parsed, parseErr := svn.ParseChecksum(baseChecksum)
		if parseErr != nil {
			return fmt.Errorf("parse base checksum: %w", parseErr)
		}
		base = &parsed
	}
	handler, err := file.ApplyTextDelta(ctx, base)
	if err != nil {
		return fmt.Errorf("apply text delta: %w", err)
	}
	mediaType, _, _ := strings.Cut(response.Header.Get("Content-Type"), ";")
	if !strings.EqualFold(strings.TrimSpace(mediaType), davxml.Svndiff) {
		return streamPlainDelta(ctx, response.Body, handler)
	}
	return streamSvndiffDelta(ctx, response.Body, handler)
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
			data := append([]byte(nil), buffer[:count]...)
			window := &delta.Window{TargetLength: count, Ops: []delta.Op{{Kind: delta.OpNew, Length: count}}, NewData: data}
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
		return fmt.Errorf("decode fetched svndiff: %w", err)
	}
	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("fetch svndiff canceled: %w", ctxErr)
		}
		window, winErr := windows.NextWindow()
		if errors.Is(winErr, io.EOF) {
			break
		}
		if winErr != nil {
			return fmt.Errorf("read fetched svndiff window: %w", winErr)
		}
		if applyErr := handler.Window(window); applyErr != nil {
			return fmt.Errorf("apply fetched svndiff window: %w", applyErr)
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

func copySource(element xml.StartElement) *delta.CopySource {
	name := attribute(element, "copyfrom-path")
	if name == "" {
		return nil
	}
	return &delta.CopySource{Path: name, Rev: revisionAttribute(element, "copyfrom-rev")}
}
