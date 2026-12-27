package radav

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/spillbuf"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/skel"
)

const (
	contentSkel          = "application/vnd.svn-skel"
	headerSVNTxnName     = "SVN-Txn-Name"
	headerSVNVTxnName    = "SVN-VTxn-Name"
	headerSVNOptions     = "X-SVN-Options"
	headerSVNVersionName = "X-SVN-Version-Name"
	headerSVNBaseMD5     = "X-SVN-Base-Fulltext-MD5"
	headerSVNResultMD5   = "X-SVN-Result-Fulltext-MD5"
	txnPropClientCompat  = "svn:txn-client-compat-version"
	// Advertise 1.15.0 compatibility (our Apache SVN conformance target) for
	// pre-commit hook svn:txn-client-compat-version checks.
	txnClientCompatVersion = "1.15.0"
	txnPropUserAgent       = "svn:txn-user-agent"
)

type commitEditor struct {
	session          *Session
	revprops         svn.Props
	lockTokens       map[string]string
	keepLocks        bool
	callback         func(*ra.CommitInfo) error
	txnURL           string
	txnRootURL       string
	openBatons       int
	transaction      bool
	done             bool
	temporaries      map[*commitFile]struct{}
	deleted          map[string]bool
	svndiffVersion   int
	compressionLevel int
}

type commitDir struct {
	editor       *commitEditor
	name         string
	baseRevision svn.Revnum
	properties   svn.Props
	added        bool
	closed       bool
}

type commitFile struct {
	editor       *commitEditor
	name         string
	baseRevision svn.Revnum
	added        bool
	copied       bool
	properties   svn.Props
	deltaBuf     *spillbuf.Buffer
	baseChecksum *svn.Checksum
	deltaClosed  bool
	closed       bool
}

type commitDelta struct {
	file    *commitFile
	handler delta.WindowHandler
	closed  bool
}

type mergeProperties struct {
	Version string `xml:"version-name"`
	Date    string `xml:"creationdate"`
	Author  string `xml:"creator-displayname"`
	Error   string `xml:"post-commit-err"`
}

type mergeResponse struct {
	Responses []struct {
		Propstats []struct {
			Status string          `xml:"status"`
			Props  mergeProperties `xml:"prop"`
		} `xml:"propstat"`
	} `xml:"updated-set>response"`
}

func (session *Session) startCommit(revprops svn.Props, lockTokens map[string]string, keepLocks bool, callback func(*ra.CommitInfo) error) (delta.Editor, error) {
	if session.info.MeResource == "" || session.info.TxnRootStub == "" || session.info.TxnStub == "" {
		return nil, svn.NewError(svn.ErrUnsupportedFeature, "server does not advertise Subversion HTTPv2 transaction resources")
	}
	withProperties := session.info.SupportedPosts["create-txn-with-props"]
	for name := range revprops {
		// create-txn-with-props sends commit revprops as skel atoms rather than
		// XML tags (matching libsvn_ra_serf/commit.c and svnsync file://->HTTPv2),
		// so enforce XML tag grammar upfront only for the PROPPATCH fallback.
		if name == "" || strings.IndexByte(name, 0) >= 0 {
			return nil, svn.NewError(svn.ErrBadPropertyValue, fmt.Sprintf("invalid property name %q", name))
		}
		if !withProperties {
			if err := validDAVPropertyName(name); err != nil {
				return nil, err
			}
		}
	}
	for name, token := range lockTokens {
		if err := validateRelpath(name); err != nil {
			return nil, err
		}
		if err := validateLockToken(token); err != nil {
			return nil, err
		}
	}
	properties := cloneDAVProps(revprops)
	if properties == nil {
		properties = make(svn.Props)
	}
	if session.info.Capabilities[ra.CapabilityEphemeralTxnprops] {
		properties[txnPropClientCompat] = []byte(txnClientCompatVersion)
		properties[txnPropUserAgent] = []byte(userAgent)
	}
	version, compression := 0, zlib.NoCompression
	if session.info.Capabilities[ra.CapabilitySvndiff2] {
		version, compression = 2, zlib.BestSpeed
	} else if session.info.Capabilities[ra.CapabilitySvndiff1] {
		version, compression = 1, zlib.DefaultCompression
	}
	return &commitEditor{
		session: session, revprops: properties, lockTokens: maps.Clone(lockTokens), keepLocks: keepLocks, callback: callback,
		temporaries: make(map[*commitFile]struct{}), deleted: make(map[string]bool), svndiffVersion: version, compressionLevel: compression,
	}, nil
}

// validateLockToken rejects characters that would corrupt WebDAV If-header framing.
func validateLockToken(token string) error {
	if token == "" {
		return nil
	}
	for i := range len(token) {
		c := token[i]
		if c <= ' ' || c == '<' || c == '>' || c == 0x7f {
			return svn.NewError(svn.ErrIncorrectParams, "invalid lock token")
		}
	}
	return nil
}

func (editor *commitEditor) SetTargetRevision(context.Context, svn.Revnum) error {
	return editor.ensureActive()
}

func (editor *commitEditor) OpenRoot(ctx context.Context, revision svn.Revnum) (delta.DirEditor, error) {
	if err := editor.ensureActive(); err != nil {
		return nil, err
	}
	if editor.transaction {
		return nil, svn.NewError(svn.ErrIncorrectParams, "commit root is already open")
	}
	if err := editor.createTransaction(ctx); err != nil {
		return nil, err
	}
	editor.openBatons = 1
	return &commitDir{editor: editor, baseRevision: revision, properties: make(svn.Props)}, nil
}

func (editor *commitEditor) createTransaction(ctx context.Context) error {
	anchor, err := editor.session.sessionAnchor()
	if err != nil {
		return err
	}
	withProperties := editor.session.info.SupportedPosts["create-txn-with-props"]
	command := "create-txn"
	request := skel.NewList(skel.NewString(command))
	if withProperties {
		command = "create-txn-with-props"
		request = skel.NewList(skel.NewString(command), skel.PropsToProplist(editor.revprops))
	}
	body, err := request.MarshalBinary()
	if err != nil {
		return err
	}
	resource, err := resolveURL(editor.session.stubBase(), editor.session.info.MeResource)
	if err != nil {
		return err
	}
	response, err := editor.session.transport.request(ctx, http.MethodPost, resource, body, http.Header{"Content-Type": []string{contentSkel}})
	if err != nil {
		return err
	}
	defer drainAndClose(response)
	if response.StatusCode != http.StatusCreated {
		return responseError(response)
	}
	transactionName := response.Header.Get(headerSVNTxnName)
	rootStub, txnStub := editor.session.info.TxnRootStub, editor.session.info.TxnStub
	if transactionName == "" {
		transactionName = response.Header.Get(headerSVNVTxnName)
		rootStub, txnStub = editor.session.info.VTxnRootStub, editor.session.info.VTxnStub
	}
	if !isValidTxnSegment(transactionName) || rootStub == "" || txnStub == "" {
		return malformed("POST did not return usable transaction information")
	}
	txnRoot, err := resolveURL(editor.session.stubBase(), rootStub)
	if err != nil {
		return err
	}
	txn, err := resolveURL(editor.session.stubBase(), txnStub)
	if err != nil {
		return err
	}
	editor.txnRootURL = appendURLPath(txnRoot, transactionName, anchor)
	editor.txnURL = appendURLPath(txn, transactionName)
	editor.transaction = true
	if !withProperties && len(editor.revprops) > 0 {
		if err := editor.proppatch(ctx, editor.txnURL, svn.InvalidRevnum, "", editor.revprops); err != nil {
			// Clean up the server transaction even if the caller's context was canceled.
			cleanupCtx, cancel := context.WithTimeout(withoutCancel(ctx), abortCleanupTimeout)
			_ = editor.deleteTransaction(cleanupCtx)
			cancel()
			return err
		}
	}
	return nil
}

const asciiDEL = 0x7f

// isValidTxnSegment reports whether seg is a single non-empty canonical URI
// path segment free of '/', '.', '..', NUL, and ASCII control characters so an
// untrusted SVN-Txn-Name or SVN-VTxn-Name response header can never escape the
// advertised transaction collection via path.Join.
func isValidTxnSegment(seg string) bool {
	if seg == "" || strings.Contains(seg, "/") || !isSafeCanonicalRelpath(seg) {
		return false
	}
	for i := range len(seg) {
		if seg[i] < ' ' || seg[i] == asciiDEL {
			return false
		}
	}
	return true
}

func (session *Session) sessionAnchor() (string, error) {
	return session.repositoryRelpath(session.url)
}

func (editor *commitEditor) CloseEdit(ctx context.Context) error {
	if err := editor.ensureActive(); err != nil {
		return err
	}
	if !editor.transaction || editor.openBatons != 0 {
		return svn.NewError(svn.ErrFSIncorrectEditorCompletion, fmt.Sprintf("closing commit with %d open editor batons", editor.openBatons))
	}
	body := editor.mergeBody()
	headers := http.Header{"Content-Type": []string{contentXML}}
	if !editor.keepLocks && len(editor.lockTokens) > 0 {
		headers.Set(headerSVNOptions, "release-locks")
	}
	response, err := editor.session.transport.request(ctx, "MERGE", editor.session.url, body, headers)
	if err != nil {
		return err
	}
	defer drainAndClose(response)
	if !isHTTPSuccess(response.StatusCode) {
		return responseError(response)
	}
	info, err := parseMergeResponse(response, editor.session.info.RepositoryRoot)
	if err != nil {
		return err
	}
	editor.done = true
	editor.txnURL = ""
	if info.Revision.IsValid() {
		editor.session.info.Youngest = info.Revision
	}
	if editor.callback != nil {
		return editor.callback(info)
	}
	return nil
}

func (editor *commitEditor) AbortEdit(ctx context.Context) error {
	if editor == nil || editor.done {
		return nil
	}
	for file := range editor.temporaries {
		file.cleanup()
	}
	if !editor.transaction || editor.txnURL == "" {
		editor.done = true
		return nil
	}
	// Protect transaction deletion when the caller's context is already canceled.
	cleanupCtx, cancel := context.WithTimeout(withoutCancel(ctx), abortCleanupTimeout)
	defer cancel()
	if err := editor.deleteTransaction(cleanupCtx); err != nil {
		return err
	}
	editor.done = true
	return nil
}

func (editor *commitEditor) deleteTransaction(ctx context.Context) error {
	response, err := editor.session.transport.request(ctx, http.MethodDelete, editor.txnURL, nil, nil)
	if err != nil {
		return err
	}
	defer drainAndClose(response)
	if response.StatusCode != http.StatusNoContent && response.StatusCode != http.StatusForbidden && response.StatusCode != http.StatusNotFound {
		return responseError(response)
	}
	editor.transaction = false
	editor.txnURL = ""
	return nil
}

func (editor *commitEditor) ensureActive() error {
	if editor == nil {
		return svn.ErrIncorrectParams
	}
	if editor.done {
		return svn.NewError(svn.ErrIncorrectParams, "commit editor is already complete")
	}
	return nil
}

func (directory *commitDir) DeleteEntry(ctx context.Context, name string, revision svn.Revnum) error {
	if err := directory.validateChild(name); err != nil {
		return err
	}
	headers := directory.editor.mutationHeaders(name, revision)
	if err := directory.editor.expectEmpty(ctx, http.MethodDelete, directory.editor.nodeURL(name), nil, headers, http.StatusNoContent); err != nil {
		return err
	}
	directory.editor.deleted[name] = true
	return nil
}

func (directory *commitDir) AddDirectory(ctx context.Context, name string, source *delta.CopySource) (delta.DirEditor, error) {
	if err := directory.validateChild(name); err != nil {
		return nil, err
	}
	resource := directory.editor.nodeURL(name)
	if source == nil {
		if err := directory.editor.expectEmpty(ctx, "MKCOL", resource, nil, directory.editor.recursiveLockHeaders(name), http.StatusCreated); err != nil {
			return nil, err
		}
	} else if err := directory.editor.copy(ctx, name, source, true); err != nil {
		return nil, err
	}
	directory.editor.openBatons++
	return &commitDir{editor: directory.editor, name: name, baseRevision: svn.InvalidRevnum, properties: make(svn.Props), added: true}, nil
}

func (directory *commitDir) OpenDirectory(_ context.Context, name string, revision svn.Revnum) (delta.DirEditor, error) {
	if err := directory.validateChild(name); err != nil {
		return nil, err
	}
	directory.editor.openBatons++
	return &commitDir{editor: directory.editor, name: name, baseRevision: revision, properties: make(svn.Props)}, nil
}

func validDAVPropertyName(name string) error {
	wire := davxml.WireName(name)
	if !davxml.ValidPropertyTag(name) || !davxml.ValidPropertyTag(wire.Local) {
		return svn.NewError(svn.ErrBadPropertyValue, fmt.Sprintf("invalid property name %q", name))
	}
	return nil
}

func (directory *commitDir) ChangeProp(_ context.Context, name string, value []byte) error {
	if directory == nil || directory.closed {
		return svn.NewError(svn.ErrIncorrectParams, "directory is closed")
	}
	if err := validDAVPropertyName(name); err != nil {
		return err
	}
	directory.properties[name] = bytes.Clone(value) // nil deletes, empty does not
	return nil
}

func (*commitDir) AbsentDirectory(context.Context, string) error { return nil }

func (directory *commitDir) AddFile(ctx context.Context, name string, source *delta.CopySource) (delta.FileEditor, error) {
	if err := directory.validateChild(name); err != nil {
		return nil, err
	}
	file := &commitFile{editor: directory.editor, name: name, baseRevision: svn.InvalidRevnum, added: true, properties: make(svn.Props)}
	switch {
	case source != nil:
		if err := directory.editor.copy(ctx, name, source, false); err != nil {
			return nil, err
		}
		file.copied = true
	case !directory.added && !directory.editor.wasDeleted(name):
		response, err := directory.editor.session.transport.request(ctx, http.MethodHead, appendURLPath(directory.editor.session.url, name), nil, nil)
		if err != nil {
			return nil, err
		}
		defer drainAndClose(response)
		if isHTTPSuccess(response.StatusCode) {
			return nil, svn.NewError(svn.ErrFSAlreadyExists, fmt.Sprintf("file %s already exists", name))
		}
		if response.StatusCode != http.StatusNotFound {
			return nil, responseError(response)
		}
	}
	directory.editor.openBatons++
	return file, nil
}

func (directory *commitDir) OpenFile(_ context.Context, name string, revision svn.Revnum) (delta.FileEditor, error) {
	if err := directory.validateChild(name); err != nil {
		return nil, err
	}
	directory.editor.openBatons++
	return &commitFile{editor: directory.editor, name: name, baseRevision: revision, properties: make(svn.Props)}, nil
}

func (*commitDir) AbsentFile(context.Context, string) error { return nil }

func (directory *commitDir) Close(ctx context.Context) error {
	if directory == nil || directory.closed {
		return svn.NewError(svn.ErrIncorrectParams, "directory is already closed")
	}
	directory.closed = true
	directory.editor.openBatons--
	if len(directory.properties) > 0 {
		if err := directory.editor.proppatch(ctx, directory.editor.nodeURL(directory.name), directory.baseRevision, directory.name, directory.properties); err != nil {
			return err
		}
	}
	return nil
}

func (directory *commitDir) validateChild(name string) error {
	if directory == nil || directory.closed {
		return svn.NewError(svn.ErrIncorrectParams, "directory is closed")
	}
	if err := validateRelpath(name); err != nil {
		return err
	}
	if directory.name != "" && name != directory.name && (len(name) <= len(directory.name) || name[len(directory.name)] != '/' || !strings.HasPrefix(name, directory.name)) {
		return svn.NewError(svn.ErrBadFilename, fmt.Sprintf("%q is not below %q", name, directory.name))
	}
	return directory.editor.ensureActive()
}

func (file *commitFile) ApplyTextDelta(_ context.Context, base *svn.Checksum) (delta.WindowHandler, error) {
	if file == nil || file.closed || file.deltaBuf != nil {
		return nil, svn.NewError(svn.ErrIncorrectParams, "invalid text delta state")
	}
	buf := spillbuf.New("go-svn-radav-delta-*")
	file.deltaBuf = buf
	file.baseChecksum = base
	file.editor.temporaries[file] = struct{}{}
	handler := delta.NewSvndiffWriter(buf, file.editor.svndiffVersion, file.editor.compressionLevel)
	return &commitDelta{file: file, handler: handler}, nil
}

var (
	errTextDeltaClosed        = errors.New("text delta is closed")
	errTextDeltaAlreadyClosed = errors.New("text delta is already closed")
)

func (stream *commitDelta) Window(window *delta.Window) error {
	if stream == nil || stream.closed {
		return errTextDeltaClosed
	}
	return stream.handler.Window(window)
}

func (stream *commitDelta) Close() error {
	if stream == nil || stream.closed {
		return errTextDeltaAlreadyClosed
	}
	stream.closed = true
	if err := stream.handler.Close(); err != nil {
		return err
	}
	stream.file.deltaClosed = true
	return nil
}

func (file *commitFile) ChangeProp(_ context.Context, name string, value []byte) error {
	if file == nil || file.closed {
		return svn.NewError(svn.ErrIncorrectParams, "file is closed")
	}
	if err := validDAVPropertyName(name); err != nil {
		return err
	}
	file.properties[name] = bytes.Clone(value)
	return nil
}

func (file *commitFile) Close(ctx context.Context, checksum *svn.Checksum) error {
	if file == nil || file.closed {
		return svn.NewError(svn.ErrIncorrectParams, "file is already closed")
	}
	file.closed = true
	file.editor.openBatons--
	defer file.cleanup()
	if file.deltaBuf != nil && !file.deltaClosed {
		return svn.NewError(svn.ErrFSIncorrectEditorCompletion, "text delta is not closed")
	}
	if file.deltaBuf != nil || file.added && !file.copied {
		if err := file.put(ctx, checksum); err != nil {
			return err
		}
	}
	if len(file.properties) > 0 {
		if err := file.editor.proppatch(ctx, file.editor.nodeURL(file.name), file.baseRevision, file.name, file.properties); err != nil {
			return err
		}
	}
	return nil
}

func (file *commitFile) putRequest(ctx context.Context, checksum *svn.Checksum) (*http.Response, error) {
	headers := file.editor.mutationHeaders(file.name, file.baseRevision)
	if file.deltaBuf == nil {
		headers.Set("Content-Type", "text/plain")
	} else {
		headers.Set("Content-Type", davxml.Svndiff)
	}
	if file.baseChecksum != nil {
		headers.Set(headerSVNBaseMD5, file.baseChecksum.Hex())
	}
	if checksum != nil {
		headers.Set(headerSVNResultMD5, checksum.Hex())
	}
	target := file.editor.nodeURL(file.name)
	if file.deltaBuf != nil {
		return file.editor.session.transport.requestSpill(ctx, http.MethodPut, target, file.deltaBuf, headers)
	}
	return file.editor.session.transport.request(ctx, http.MethodPut, target, nil, headers)
}

func (file *commitFile) put(ctx context.Context, checksum *svn.Checksum) error {
	response, err := file.putRequest(ctx, checksum)
	if err != nil {
		return err
	}
	defer drainAndClose(response)
	expected := http.StatusNoContent
	if file.added && !file.copied {
		expected = http.StatusCreated
	}
	if response.StatusCode != expected {
		return responseError(response)
	}
	if remote := response.Header.Get(headerSVNResultMD5); remote != "" && checksum != nil && !strings.EqualFold(remote, checksum.Hex()) {
		return svn.NewError(svn.ErrChecksumMismatch, "result checksum mismatch for "+file.name)
	}
	return nil
}

func (editor *commitEditor) wasDeleted(name string) bool {
	for name != "" {
		if editor.deleted[name] {
			return true
		}
		index := strings.LastIndexByte(name, '/')
		if index < 0 {
			break
		}
		name = name[:index]
	}
	return false
}

func (file *commitFile) cleanup() {
	delete(file.editor.temporaries, file)
	if file.deltaBuf != nil {
		_ = file.deltaBuf.Close()
		file.deltaBuf = nil
	}
}

func (editor *commitEditor) nodeURL(name string) string {
	return appendURLPath(editor.txnRootURL, name)
}

func (editor *commitEditor) copy(ctx context.Context, name string, source *delta.CopySource, directory bool) error {
	sourceURL, err := editor.copySourceURL(ctx, source)
	if err != nil {
		return err
	}
	headers := editor.recursiveLockHeaders(name)
	headers.Set("Destination", editor.nodeURL(name))
	headers.Set("Overwrite", "F")
	if directory {
		headers.Set(davxml.Depth, "infinity")
	}
	return editor.expectEmpty(ctx, "COPY", sourceURL, nil, headers, http.StatusCreated)
}

func (editor *commitEditor) copySourceURL(ctx context.Context, source *delta.CopySource) (string, error) {
	if source == nil || !source.Rev.IsValid() {
		return "", svn.NewError(svn.ErrIncorrectParams, "invalid copy source")
	}
	name, err := editor.session.repositoryRelpath(source.Path)
	if err != nil {
		return "", err
	}
	resource, _, err := editor.session.repositoryRevisionURL(ctx, source.Rev, name)
	return resource, err
}

func (editor *commitEditor) mutationHeaders(name string, revision svn.Revnum) http.Header {
	headers := make(http.Header)
	if revision.IsValid() {
		headers.Set(headerSVNVersionName, strconv.FormatInt(int64(revision), 10))
	}
	if token := editor.lockTokens[name]; token != "" && !editor.deleted[name] {
		headers.Set("If", "<"+appendURLPath(editor.session.url, name)+"> (<"+token+">)")
		if editor.keepLocks {
			headers.Set(headerSVNOptions, "keep-locks")
		}
	}
	return headers
}

func (editor *commitEditor) recursiveLockHeaders(name string) http.Header {
	headers := make(http.Header)
	var conditions []string
	for lockedPath, token := range editor.lockTokens {
		if editor.deleted[lockedPath] {
			continue
		}
		if lockedPath == name || strings.HasPrefix(lockedPath, strings.TrimSuffix(name, "/")+"/") {
			conditions = append(conditions, "<"+appendURLPath(editor.session.url, lockedPath)+"> (<"+token+">)")
		}
	}
	slices.Sort(conditions)
	if len(conditions) > 0 {
		headers.Set("If", strings.Join(conditions, " "))
	}
	return headers
}

func (editor *commitEditor) expectEmpty(ctx context.Context, method, resource string, body []byte, headers http.Header, statuses ...int) error {
	response, err := editor.session.transport.request(ctx, method, resource, body, headers)
	if err != nil {
		return err
	}
	defer drainAndClose(response)
	if slices.Contains(statuses, response.StatusCode) {
		return nil
	}
	return responseError(response)
}

func (editor *commitEditor) proppatch(ctx context.Context, resource string, revision svn.Revnum, name string, properties svn.Props) error {
	body, err := propertyUpdateXML(properties, nil)
	if err != nil {
		return err
	}
	headers := editor.mutationHeaders(name, revision)
	headers.Set("Content-Type", contentXML)
	response, err := editor.session.transport.request(ctx, "PROPPATCH", resource, body, headers)
	if err != nil {
		return err
	}
	return checkProppatchResponse(response)
}

type proppatchMultiStatus struct {
	Responses []struct {
		Href      string `xml:"href"`
		Status    string `xml:"status"`
		Propstats []struct {
			Status      string `xml:"status"`
			Description string `xml:"responsedescription"`
			Prop        struct {
				Names []struct{ XMLName xml.Name } `xml:",any"`
			} `xml:"prop"`
		} `xml:"propstat"`
	} `xml:"response"`
}

func checkProppatchResponse(response *http.Response) error {
	if response.StatusCode != http.StatusMultiStatus {
		defer drainAndClose(response)
		if isHTTPSuccess(response.StatusCode) {
			return nil
		}
		return responseError(response)
	}
	// Close without draining so an oversized 207 response cannot force reading past maxDAVMetadataBytes.
	defer response.Body.Close()
	body, err := readDAVMetadataBody(response.Body, maxDAVMetadataBytes)
	if err != nil {
		return err
	}
	var multistatus proppatchMultiStatus
	if err := davxml.PropertyDecoder(body).Decode(&multistatus); err != nil {
		if valid, statusErr := malformedProppatchStatuses(body); valid {
			return statusErr
		}
		return malformed("invalid PROPPATCH response: %v: %s", err, body)
	}
	return multistatus.checkStatuses()
}

func (multistatus proppatchMultiStatus) checkStatuses() error {
	var dependency error
	for _, item := range multistatus.Responses {
		if err := checkProppatchStatus(item.Status); err != nil {
			return err
		}
		for _, propstat := range item.Propstats {
			err := checkProppatchStatus(propstat.Status)
			if err == nil {
				continue
			}
			if strings.Contains(propstat.Status, " 424 ") { // Failed because another property failed.
				dependency = err
				continue
			}
			description := strings.TrimSpace(propstat.Description)
			if description == "" || len(propstat.Prop.Names) == 0 {
				return err
			}
			propName := davxml.PropertyName(propstat.Prop.Names[0].XMLName)
			if propName == "" {
				propName = davxml.UnescapeLocal(propstat.Prop.Names[0].XMLName.Local)
			}
			return svn.Wrap(svn.ErrRADAVProppatchFailed, fmt.Sprintf("While handling the '%s' property on '%s':", propName, item.Href), svn.NewError(svn.ErrRADAVProppatchFailed, description))
		}
	}
	return dependency
}

func malformedProppatchStatuses(body []byte) (bool, error) {
	remaining := string(body)
	found := false
	for {
		start := strings.Index(remaining, ">HTTP/")
		if start < 0 {
			break
		}
		remaining = remaining[start+1:]
		end := strings.IndexByte(remaining, '<')
		if end < 0 {
			return false, nil
		}
		status := strings.TrimSpace(remaining[:end])
		found = true
		if err := checkProppatchStatus(status); err != nil {
			return true, err
		}
		remaining = remaining[end+1:]
	}
	return found, nil
}

func checkProppatchStatus(status string) error {
	if status == "" {
		return nil
	}
	if fields := strings.Fields(status); len(fields) >= 2 {
		code, err := strconv.Atoi(fields[1])
		if err == nil && isHTTPSuccess(code) {
			return nil
		}
	}
	return svn.NewError(svn.ErrRADAVProppatchFailed, "PROPPATCH failed: "+strings.TrimSpace(status))
}

func (editor *commitEditor) mergeBody() []byte {
	var output bytes.Buffer
	output.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:merge xmlns:D="DAV:" xmlns:S="svn:"><D:source><D:href>`)
	_ = xml.EscapeText(&output, []byte(editor.txnURL))
	output.WriteString(`</D:href></D:source><D:no-auto-merge/><D:no-checkout/><D:prop><D:checked-in/><D:version-name/><D:resourcetype/><D:creationdate/><D:creator-displayname/></D:prop>`)
	if len(editor.lockTokens) > 0 {
		output.WriteString(`<S:lock-token-list>`)
		for _, name := range slices.Sorted(maps.Keys(editor.lockTokens)) {
			output.WriteString(`<S:lock><S:lock-path>`)
			_ = xml.EscapeText(&output, []byte(name))
			output.WriteString(`</S:lock-path><S:lock-token>`)
			_ = xml.EscapeText(&output, []byte(editor.lockTokens[name]))
			output.WriteString(`</S:lock-token></S:lock>`)
		}
		output.WriteString(`</S:lock-token-list>`)
	}
	output.WriteString(`</D:merge>`)
	return output.Bytes()
}

func parseMergeResponse(response *http.Response, repositoryRoot string) (*ra.CommitInfo, error) {
	body, err := readDAVMetadataBody(response.Body, maxDAVMetadataBytes)
	if err != nil {
		return nil, err
	}
	var parsed mergeResponse
	if err := xml.NewDecoder(bytes.NewReader(body)).Decode(&parsed); err != nil {
		return nil, malformed("invalid MERGE response: %v", err)
	}
	for _, item := range parsed.Responses {
		for _, stat := range item.Propstats {
			if !isHTTPStatusCode(stat.Status, http.StatusOK) || strings.TrimSpace(stat.Props.Version) == "" {
				continue
			}
			return stat.Props.commitInfo(repositoryRoot)
		}
	}
	return nil, malformed("MERGE response contains no committed revision")
}

func isHTTPStatusCode(status string, want int) bool {
	fields := strings.Fields(status)
	if len(fields) < 2 {
		return false
	}
	code, err := strconv.Atoi(fields[1])
	return err == nil && code == want
}

func (props mergeProperties) commitInfo(repositoryRoot string) (*ra.CommitInfo, error) {
	revision, err := strconv.ParseInt(strings.TrimSpace(props.Version), 10, 64)
	if err != nil || revision < 0 {
		return nil, malformed("invalid committed revision %q", props.Version)
	}
	info := &ra.CommitInfo{Revision: svn.Revnum(revision), Author: props.Author, PostCommitError: props.Error, ReposRoot: repositoryRoot}
	if value := strings.TrimSpace(props.Date); value != "" {
		info.Date, err = time.Parse(time.RFC3339Nano, value)
		if err != nil {
			return nil, malformed("invalid commit date %q", value)
		}
	}
	return info, nil
}

func propertyUpdateXML(properties svn.Props, oldValues map[string]*[]byte) ([]byte, error) {
	var sets, removes strings.Builder
	for _, name := range slices.Sorted(maps.Keys(properties)) {
		value := properties[name]
		old, hasOld := oldValues[name]
		dst := &removes
		if value != nil || hasOld {
			dst = &sets
		}
		if err := writePropertyElement(dst, name, value, old, hasOld); err != nil {
			return nil, err
		}
	}
	var output strings.Builder
	output.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:propertyupdate xmlns:D="` + davxml.DAV + `" xmlns:V="` + davxml.DAVSVN + `" xmlns:C="` + davxml.Custom + `" xmlns:S="` + davxml.SVNProp + `">`)
	if sets.Len() > 0 {
		output.WriteString(`<D:set><D:prop>`)
		output.WriteString(sets.String())
		output.WriteString(`</D:prop></D:set>`)
	}
	if removes.Len() > 0 {
		output.WriteString(`<D:remove><D:prop>`)
		output.WriteString(removes.String())
		output.WriteString(`</D:prop></D:remove>`)
	}
	output.WriteString(`</D:propertyupdate>`)
	return []byte(output.String()), nil
}

func writePropertyElement(output *strings.Builder, name string, value []byte, old *[]byte, hasOld bool) error {
	if err := validDAVPropertyName(name); err != nil {
		return err
	}
	wire := davxml.WireName(name)
	prefix, local := "C", wire.Local
	if wire.Space == davxml.SVNProp {
		prefix = "S"
	}
	output.WriteByte('<')
	output.WriteString(prefix)
	output.WriteByte(':')
	output.WriteString(local)
	encoded, encoding := davxml.EncodeValue(value)
	if value == nil {
		output.WriteString(` V:` + davxml.Absent + `="1"`)
	} else if encoding != "" {
		output.WriteString(` V:encoding="base64"`)
	}
	output.WriteByte('>')
	if hasOld {
		var oldBytes []byte
		if old != nil {
			oldBytes = *old
		}
		oldEncoded, oldEncoding := davxml.EncodeValue(oldBytes)
		output.WriteString(`<V:old-value`)
		if old == nil {
			output.WriteString(` V:` + davxml.Absent + `="1"`)
		} else if oldEncoding != "" {
			output.WriteString(` V:encoding="base64"`)
		}
		output.WriteByte('>')
		output.WriteString(oldEncoded)
		output.WriteString(`</V:old-value>`)
	}
	output.WriteString(encoded)
	output.WriteString("</")
	output.WriteString(prefix)
	output.WriteByte(':')
	output.WriteString(local)
	output.WriteByte('>')
	return nil
}

func cloneDAVProps(properties svn.Props) svn.Props {
	if properties == nil {
		return nil
	}
	cloned := make(svn.Props, len(properties))
	for name, value := range properties {
		// A new transaction sets every supplied revprop; nil means remove in PROPPATCH.
		cloned[name] = append([]byte{}, value...)
	}
	return cloned
}
