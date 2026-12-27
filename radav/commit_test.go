package radav

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/spillbuf"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

type recordedDAVRequest struct {
	method string
	path   string
	header http.Header
	body   string
}

func TestHTTPv2CommitEditorRequestSequence(t *testing.T) {
	var mutex sync.Mutex
	var requests []recordedDAVRequest
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Fatal(err)
		}
		mutex.Lock()
		requests = append(requests, recordedDAVRequest{method: request.Method, path: request.URL.Path, header: request.Header.Clone(), body: string(body)})
		mutex.Unlock()
		switch request.Method {
		case http.MethodOptions:
			writer.Header().Set("SVN-Repository-Root", "/repo")
			writer.Header().Set("SVN-Repository-UUID", "uuid")
			writer.Header().Set("SVN-Youngest-Rev", "0")
			writer.Header().Set("SVN-Me-Resource", "/repo/!svn/me")
			writer.Header().Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
			writer.Header().Set("SVN-Rev-Stub", "/repo/!svn/rev")
			writer.Header().Set("SVN-Txn-Root-Stub", "/repo/!svn/txr")
			writer.Header().Set("SVN-Txn-Stub", "/repo/!svn/txn")
			writer.Header().Add("SVN-Supported-Posts", "create-txn")
			writer.Header().Add("SVN-Supported-Posts", "create-txn-with-props")
			writer.Header().Set("DAV", "http://subversion.tigris.org/xmlns/dav/svn/svndiff2")
		case http.MethodPost:
			writer.Header().Set("SVN-Txn-Name", "1-1")
			writer.WriteHeader(http.StatusCreated)
		case "MKCOL", http.MethodPut:
			writer.WriteHeader(http.StatusCreated)
		case "PROPPATCH":
			writer.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(writer, multistatusXML(propResponseXML(request.URL.Path, "")))
		case "MERGE":
			writer.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(writer, `<D:merge-response xmlns:D="DAV:"><D:updated-set><D:response><D:href>/repo/!svn/vcc/default</D:href><D:propstat><D:prop><D:resourcetype><D:baseline/></D:resourcetype><D:version-name>1</D:version-name><D:creationdate>2026-01-02T03:04:05.000000Z</D:creationdate><D:creator-displayname>alice</D:creator-displayname></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:updated-set></D:merge-response>`)
		default:
			writer.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()

	session := openTestSession(t, server.URL+"/repo")
	var committed int64
	editor, err := session.GetCommitEditor(t.Context(), svn.Props{"svn:log": []byte("message"), "custom:rev": []byte("value")}, nil, false, func(info *ra.CommitInfo) error { committed = int64(info.Revision); return nil })
	_ = editor
	_ = committed
	if err != nil {
		t.Fatal(err)
	}
	root, err := editor.OpenRoot(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	directory, err := root.AddDirectory(t.Context(), "project", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = directory.ChangeProp(t.Context(), "custom:directory", []byte("set")); err != nil {
		t.Fatal(err)
	}
	file, err := directory.AddFile(t.Context(), "project/data.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	windows, err := file.ApplyTextDelta(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.Window(&delta.Window{TargetLength: 4, Ops: []delta.Op{{Kind: delta.OpNew, Length: 4}}, NewData: []byte("data")}); err != nil {
		t.Fatal(err)
	}
	if err := windows.Close(); err != nil {
		t.Fatal(err)
	}
	checksum := svn.Sum(svn.ChecksumMD5, []byte("data"))
	if err := file.Close(t.Context(), &checksum); err != nil {
		t.Fatal(err)
	}
	if err := directory.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := root.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := editor.CloseEdit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if committed != 1 {
		t.Fatalf("committed revision=%d", committed)
	}

	mutex.Lock()
	defer mutex.Unlock()
	sequence := make([]string, 0, len(requests)-1)
	for _, request := range requests[1:] {
		sequence = append(sequence, request.method+" "+request.path)
	}
	want := []string{"POST /repo/!svn/me", "MKCOL /repo/!svn/txr/1-1/project", "PUT /repo/!svn/txr/1-1/project/data.txt", "PROPPATCH /repo/!svn/txr/1-1/project", "MERGE /repo"}
	if strings.Join(sequence, "\n") != strings.Join(want, "\n") {
		t.Fatalf("sequence:\n%s", strings.Join(sequence, "\n"))
	}
	if !strings.Contains(requests[1].body, "create-txn-with-props") || !strings.Contains(requests[1].body, "custom:rev") {
		t.Fatalf("POST body=%q", requests[1].body)
	}
	if requests[3].header.Get("Content-Type") != "application/vnd.svn-svndiff" || !strings.HasPrefix(requests[3].body, "SVN\x02") {
		t.Fatalf("PUT headers=%v body=%q", requests[3].header, requests[3].body)
	}
	if revision := requests[3].header.Get("X-SVN-Version-Name"); revision != "" {
		t.Fatalf("added file base revision = %q", revision)
	}
}

func TestHTTPv1CommitRejectedBeforeMutation(t *testing.T) {
	var mutations int
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.Method {
		case http.MethodOptions:
		case "PROPFIND":
			writer.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(writer, multistatusXML(propResponseXML("/repo", `<D:version-controlled-configuration><D:href>/repo/!svn/vcc/default</D:href></D:version-controlled-configuration><V:repository-uuid xmlns:V="http://subversion.tigris.org/xmlns/dav/">uuid</V:repository-uuid><V:baseline-relative-path xmlns:V="http://subversion.tigris.org/xmlns/dav/"></V:baseline-relative-path>`)))
		default:
			mutations++
			writer.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()
	session := openTestSession(t, server.URL+"/repo")
	_, err := session.GetCommitEditor(t.Context(), nil, nil, false, nil)
	if !errors.Is(err, svn.ErrUnsupportedFeature) {
		t.Fatalf("error=%v", err)
	}
	if mutations != 0 {
		t.Fatalf("mutating requests=%d", mutations)
	}
}

func TestCommitAbortCleansDeltaAndTransaction(t *testing.T) {
	var deleted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.Method {
		case http.MethodOptions:
			setHTTPv2Headers(writer.Header(), true)
		case http.MethodPost:
			writer.Header().Set("SVN-Txn-Name", "1-1")
			writer.WriteHeader(http.StatusCreated)
		case http.MethodHead:
			writer.WriteHeader(http.StatusNotFound)
		case http.MethodDelete:
			deleted.Store(true)
			writer.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	session := openTestSession(t, server.URL+"/repo")
	editor, err := session.GetCommitEditor(t.Context(), nil, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	root, err := editor.OpenRoot(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	fileEditor, err := root.AddFile(t.Context(), "open.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	wh, err := fileEditor.ApplyTextDelta(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	cf := fileEditor.(*commitFile)
	if cf.deltaBuf.TempName() != "" {
		t.Fatalf("small commit delta unexpectedly created temp file %q", cf.deltaBuf.TempName())
	}
	// Force spill past MaxInMemoryBytes using incompressible bytes so AbortEdit cleans up the temp file.
	large := make([]byte, spillbuf.MaxInMemoryBytes+8192)
	for i := range large {
		v := uint(i)*131 + uint(i)>>7
		large[i] = byte(v & 0xff)
	}
	if err := wh.Window(&delta.Window{TargetLength: len(large), Ops: []delta.Op{{Kind: delta.OpNew, Length: len(large)}}, NewData: large}); err != nil {
		t.Fatal(err)
	}
	temporary := cf.deltaBuf.TempName()
	if temporary == "" {
		t.Fatal("expected oversized delta to spill to temporary file")
	}
	if err := editor.AbortEdit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !deleted.Load() {
		t.Fatal("transaction was not deleted")
	}
	if _, err := os.Stat(temporary); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary delta still exists: %v", err)
	}
}

func TestCommitRollsBackTransactionWhenRevpropsFail(t *testing.T) {
	var deleted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.Method {
		case http.MethodOptions:
			setHTTPv2Headers(writer.Header(), false)
		case http.MethodPost:
			writer.Header().Set("SVN-Txn-Name", "1-1")
			writer.WriteHeader(http.StatusCreated)
		case "PROPPATCH":
			body, err := io.ReadAll(request.Body)
			if err != nil || !strings.Contains(string(body), "<D:set>") || strings.Contains(string(body), "<D:remove>") {
				t.Errorf("empty log must be set: %s (%v)", body, err)
			}
			writer.WriteHeader(http.StatusForbidden)
		case http.MethodDelete:
			deleted.Store(true)
			writer.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	session := openTestSession(t, server.URL+"/repo")
	editor, err := session.GetCommitEditor(t.Context(), svn.Props{"svn:log": []byte("")}, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := editor.OpenRoot(t.Context(), 0); err == nil {
		t.Fatal("OpenRoot unexpectedly succeeded")
	}
	if !deleted.Load() {
		t.Fatal("failed transaction was not rolled back")
	}
}

func TestCommitRejectsAddOfExistingFile(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.Method {
		case http.MethodOptions:
			setHTTPv2Headers(writer.Header(), true)
		case http.MethodPost:
			writer.Header().Set("SVN-Txn-Name", "1-1")
			writer.WriteHeader(http.StatusCreated)
		case http.MethodHead:
			writer.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()
	session := openTestSession(t, server.URL+"/repo")
	editor, err := session.GetCommitEditor(t.Context(), nil, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	root, err := editor.OpenRoot(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := root.AddFile(t.Context(), "existing.txt", nil); !errors.Is(err, svn.ErrFSAlreadyExists) {
		t.Fatalf("error=%v", err)
	}
}

func TestProppatchMultiStatusFailure(t *testing.T) {
	body := `<D:multistatus xmlns:D="DAV:"><D:response><D:href>/repo/file</D:href>
		<D:propstat><D:prop/><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
		<D:propstat><D:prop/><D:status> HTTP/1.1 409 Conflict </D:status></D:propstat>
		</D:response></D:multistatus>`
	response := &http.Response{StatusCode: http.StatusMultiStatus, Body: io.NopCloser(strings.NewReader(body))}
	if err := checkProppatchResponse(response); !errors.Is(err, svn.ErrRADAVProppatchFailed) || err.Error() != "PROPPATCH failed: HTTP/1.1 409 Conflict" {
		t.Fatalf("error=%v", err)
	}
}

func TestProppatchHookMessage(t *testing.T) {
	body := `<D:multistatus xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/"><D:response><D:href>/repo/!svn/bln/2</D:href>
		<D:propstat><D:prop><C:other/></D:prop><D:status>HTTP/1.1 424 Failed Dependency</D:status></D:propstat>
		<D:propstat><D:prop><C:deny/></D:prop><D:status>HTTP/1.1 500 (status)</D:status><D:responsedescription>
blocked by hook
</D:responsedescription></D:propstat></D:response></D:multistatus>`
	err := checkProppatchResponse(&http.Response{StatusCode: http.StatusMultiStatus, Body: io.NopCloser(strings.NewReader(body))})
	top, ok := errors.AsType[*svn.Error](err)
	if !ok || top.Code != svn.ErrRADAVProppatchFailed || top.Message != "While handling the 'deny' property on '/repo/!svn/bln/2':" || top.Child == nil || top.Child.Error() != "blocked by hook" {
		t.Fatalf("error=%#v", err)
	}
	body = strings.Replace(body, "500 (status)", "200 OK", 1)
	if err := checkProppatchResponse(&http.Response{StatusCode: http.StatusMultiStatus, Body: io.NopCloser(strings.NewReader(body))}); !errors.Is(err, svn.ErrRADAVProppatchFailed) {
		t.Fatalf("a failed dependency alone was accepted: %v", err)
	}
}

func TestProppatchMalformedPropertyNameWithSuccessfulStatus(t *testing.T) {
	body := `<D:multistatus xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/"><D:response><D:propstat><D:prop><C:matrix:root/></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`
	response := &http.Response{StatusCode: http.StatusMultiStatus, Body: io.NopCloser(strings.NewReader(body))}
	if err := checkProppatchResponse(response); err != nil {
		t.Fatal(err)
	}
}

func TestAtomicAndBinaryPropertyXML(t *testing.T) {
	oldAbsent := map[string]*[]byte{"custom:prop": nil}
	body, err := propertyUpdateXML(svn.Props{"custom:prop": []byte{0, 1, 2}}, oldAbsent)
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	if !strings.Contains(text, `V:encoding="base64"`) || !strings.Contains(text, `<V:old-value V:absent="1">`) || !strings.Contains(text, `</V:old-value>AAEC`) {
		t.Fatalf("body=%s", text)
	}
	old := []byte("current")
	body, err = propertyUpdateXML(svn.Props{"custom:prop": nil}, map[string]*[]byte{"custom:prop": &old})
	if err != nil {
		t.Fatal(err)
	}
	text = string(body)
	if !strings.Contains(text, `C:custom:prop V:absent="1"`) || !strings.Contains(text, `<V:old-value>current</V:old-value>`) {
		t.Fatalf("delete body=%s", text)
	}
}

func TestCommitLockTokenHeaders(t *testing.T) {
	editor := &commitEditor{
		session:    &Session{url: "https://example.test/repo"},
		lockTokens: map[string]string{"dir/file": "opaquelocktoken:file", "dir/child/file": "opaquelocktoken:child"},
		keepLocks:  true,
		deleted:    make(map[string]bool),
	}
	headers := editor.mutationHeaders("dir/file", 7)
	if headers.Get("X-SVN-Version-Name") != "7" || headers.Get("If") != `<https://example.test/repo/dir/file> (<opaquelocktoken:file>)` || headers.Get("X-SVN-Options") != "keep-locks" {
		t.Fatalf("mutation headers=%v", headers)
	}
	recursive := editor.recursiveLockHeaders("dir")
	if !strings.Contains(recursive.Get("If"), "opaquelocktoken:file") || !strings.Contains(recursive.Get("If"), "opaquelocktoken:child") {
		t.Fatalf("recursive headers=%v", recursive)
	}
	editor.deleted["dir/file"] = true
	if got := editor.mutationHeaders("dir/file", 7).Get("If"); got != "" {
		t.Fatalf("deleted path lock header=%q", got)
	}
}

func TestCommitConflictReturnsAcceptedDAVError(t *testing.T) {
	response := &http.Response{
		StatusCode: http.StatusConflict, Status: "409 Conflict", Request: httptest.NewRequest("MERGE", "/repo", nil),
		Body: io.NopCloser(strings.NewReader(`<D:error xmlns:D="DAV:" xmlns:S="svn:"><S:human-readable>out of date: file</S:human-readable></D:error>`)),
	}
	err := responseError(response)
	if !errors.Is(err, svn.ErrFSConflict) || err.Error() != "out of date: file" {
		t.Fatalf("error=%v", err)
	}
}

func setHTTPv2Headers(header http.Header, withProps bool) {
	header.Set("SVN-Repository-Root", "/repo")
	header.Set("SVN-Repository-UUID", "uuid")
	header.Set("SVN-Youngest-Rev", "0")
	header.Set("SVN-Me-Resource", "/repo/!svn/me")
	header.Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
	header.Set("SVN-Rev-Stub", "/repo/!svn/rev")
	header.Set("SVN-Txn-Root-Stub", "/repo/!svn/txr")
	header.Set("SVN-Txn-Stub", "/repo/!svn/txn")
	if withProps {
		header.Set("SVN-Supported-Posts", "create-txn-with-props")
	}
}

func TestCommitRejectsInvalidLockToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodOptions {
			setHTTPv2Headers(writer.Header(), true)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	session := openTestSession(t, server.URL+"/repo")
	for _, bad := range []string{"tok>en", "tok<en", "tok en", "tok\nen"} {
		if _, err := session.GetCommitEditor(t.Context(), nil, map[string]string{"file.txt": bad}, false, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("token %q: err=%v, want ErrIncorrectParams", bad, err)
		}
	}
}

func TestAbortEditDeletesTxnOnCanceledContext(t *testing.T) {
	var deleted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.Method {
		case http.MethodOptions:
			setHTTPv2Headers(writer.Header(), true)
		case http.MethodPost:
			writer.Header().Set("SVN-Txn-Name", "1-1")
			writer.WriteHeader(http.StatusCreated)
		case http.MethodDelete:
			deleted.Store(true)
			writer.WriteHeader(http.StatusNoContent)
		default:
			writer.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	session := openTestSession(t, server.URL+"/repo")
	editor, err := session.GetCommitEditor(t.Context(), nil, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = editor.OpenRoot(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err = editor.AbortEdit(canceled); err != nil {
		t.Fatalf("AbortEdit with canceled ctx failed: %v", err)
	}
	if !deleted.Load() {
		t.Fatal("expected DELETE transaction request even with canceled context")
	}
}

func TestCreateTransactionValidatesSingleSegmentTxnNames(t *testing.T) {
	t.Parallel()
	var (
		txnHeaderName atomic.Value
		txnHeaderVal  atomic.Value
		outOfBoundsOp atomic.Int64
	)
	txnHeaderName.Store(headerSVNTxnName)
	txnHeaderVal.Store("")

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch {
		case request.Method == http.MethodOptions:
			setHTTPv2Headers(writer.Header(), false)
			writer.Header().Set("SVN-VTxn-Root-Stub", "/repo/!svn/vtxr")
			writer.Header().Set("SVN-VTxn-Stub", "/repo/!svn/vtxn")
		case request.Method == http.MethodPost && request.URL.Path == "/repo/!svn/me":
			writer.Header().Set(txnHeaderName.Load().(string), txnHeaderVal.Load().(string))
			writer.WriteHeader(http.StatusCreated)
		case strings.HasPrefix(request.URL.Path, "/repo/!svn/txn/valid-") || strings.HasPrefix(request.URL.Path, "/repo/!svn/vtxn/valid-"):
			if request.Method == "PROPPATCH" {
				writer.Header().Set("Content-Type", contentXML)
				writer.WriteHeader(http.StatusMultiStatus)
				_, _ = writer.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>/repo/!svn/txn/valid</D:href><D:propstat><D:prop/><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`))
				return
			}
			writer.WriteHeader(http.StatusNoContent)
		default:
			outOfBoundsOp.Add(1)
			writer.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()

	for _, rawBad := range []string{"", ".", "..", "../../x", "1-1/../../x", "a/b", "/1-1", "1-1/", "1-1\x00bad", "1-1\nbad", "1-1\rbad", "1-1\x7fbad", "1-1\x07bad"} {
		if isValidTxnSegment(rawBad) {
			t.Fatalf("isValidTxnSegment(%q) = true, want false", rawBad)
		}
	}

	session := openTestSession(t, server.URL+"/repo")
	for _, hdr := range []string{headerSVNTxnName, headerSVNVTxnName} {
		txnHeaderName.Store(hdr)
		for _, bad := range []string{
			"",
			".",
			"..",
			"../../x",
			"1-1/../../x",
			"a/b",
			"/1-1",
			"1-1/",
			"1\t1",
		} {
			txnHeaderVal.Store(bad)
			editor, err := session.GetCommitEditor(t.Context(), svn.Props{"svn:log": []byte("msg")}, nil, false, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, openErr := editor.OpenRoot(t.Context(), 0); !errors.Is(openErr, svn.ErrRADAVMalformedData) {
				t.Fatalf("%s=%q OpenRoot err = %v, want ErrRADAVMalformedData", hdr, bad, openErr)
			}
			if abortErr := editor.AbortEdit(t.Context()); abortErr != nil {
				t.Fatalf("%s=%q AbortEdit err = %v", hdr, bad, abortErr)
			}
			if outOfBoundsOp.Load() != 0 {
				t.Fatalf("%s=%q issued %d out-of-bounds write/cleanup requests", hdr, bad, outOfBoundsOp.Load())
			}
		}

		// Valid single-segment transaction names (including UUID-style VTxn IDs) must succeed.
		txnHeaderVal.Store("valid-550e8400-e29b-41d4-a716-446655440000")
		editor, err := session.GetCommitEditor(t.Context(), svn.Props{"svn:log": []byte("msg")}, nil, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, openErr := editor.OpenRoot(t.Context(), 0); openErr != nil {
			t.Fatalf("%s valid segment OpenRoot failed: %v", hdr, openErr)
		}
		if abortErr := editor.AbortEdit(t.Context()); abortErr != nil {
			t.Fatalf("%s valid segment AbortEdit failed: %v", hdr, abortErr)
		}
		if outOfBoundsOp.Load() != 0 {
			t.Fatalf("%s valid segment hit unexpected path", hdr)
		}
	}
}
