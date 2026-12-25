package radav

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func TestLockUnlockAndAtomicRevpropRequests(t *testing.T) {
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		methods = append(methods, request.Method+" "+request.URL.Path)
		switch request.Method {
		case http.MethodOptions:
			writer.Header().Set("SVN-Repository-Root", "/repo")
			writer.Header().Set("SVN-Repository-UUID", "uuid")
			writer.Header().Set("SVN-Youngest-Rev", "3")
			writer.Header().Set("SVN-Me-Resource", "/repo/!svn/me")
			writer.Header().Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
			writer.Header().Set("SVN-Rev-Stub", "/repo/!svn/rev")
			writer.Header().Set("SVN-Txn-Root-Stub", "/repo/!svn/txr")
			writer.Header().Set("SVN-Txn-Stub", "/repo/!svn/txn")
			writer.Header().Set("DAV", nsDAVSVN+"svn/atomic-revprops")
		case "LOCK":
			if request.Header.Get("X-SVN-Version-Name") != "3" || request.Header.Get("Timeout") != "Infinite" || !strings.Contains(string(body), "comment") {
				t.Errorf("LOCK headers=%v body=%s", request.Header, body)
			}
			writer.Header().Set("X-SVN-Lock-Owner", "alice")
			writer.Header().Set("X-SVN-Creation-Date", "2026-01-02T03:04:05.000000Z")
			_, _ = io.WriteString(writer, `<D:prop xmlns:D="DAV:"><D:lockdiscovery><D:activelock><D:timeout>Infinite</D:timeout><D:locktoken><D:href>opaquelocktoken:one</D:href></D:locktoken><D:owner>comment</D:owner></D:activelock></D:lockdiscovery></D:prop>`)
		case "UNLOCK":
			if request.Header.Get("Lock-Token") != "<opaquelocktoken:one>" || request.Header.Get("X-SVN-Options") != "lock-break" {
				t.Errorf("UNLOCK headers=%v", request.Header)
			}
			writer.WriteHeader(http.StatusNoContent)
		case "PROPPATCH":
			if request.URL.Path != "/repo/!svn/rev/3" || !strings.Contains(string(body), `<V:old-value>old</V:old-value>`) {
				t.Errorf("PROPPATCH path=%s body=%s", request.URL.Path, body)
			}
			writer.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(writer, multistatusXML(propResponseXML(request.URL.Path, "")))
		}
	}))
	defer server.Close()
	session := openTestSession(t, server.URL+"/repo")

	var locked *svn.Lock
	if err := session.Lock(t.Context(), map[string]svn.Revnum{"file": 3}, "comment", false, func(path string, lock *svn.Lock, err error) error {
		if path != "file" || err != nil {
			t.Fatalf("lock callback path=%q error=%v", path, err)
		}
		locked = lock
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if locked == nil || locked.Token != "opaquelocktoken:one" || locked.Owner != "alice" || locked.Comment != "comment" {
		t.Fatalf("lock=%#v", locked)
	}
	if err := session.Unlock(t.Context(), map[string]string{"file": locked.Token}, true, nil); err != nil {
		t.Fatal(err)
	}
	if err := session.ChangeRevProp(t.Context(), 3, "custom:prop", []byte("new"), []byte("old"), false); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(methods[1:], ","); got != "LOCK /repo/file,UNLOCK /repo/file,PROPPATCH /repo/!svn/rev/3" {
		t.Fatalf("methods=%s", got)
	}
}

func TestLockCallbacksContinueAfterPathFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodOptions {
			writer.Header().Set("SVN-Repository-Root", "/repo")
			writer.Header().Set("SVN-Me-Resource", "/repo/!svn/me")
			writer.Header().Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
			return
		}
		writer.WriteHeader(http.StatusLocked)
	}))
	defer server.Close()
	session := openTestSession(t, server.URL+"/repo")
	var callbacks int
	err := session.Lock(t.Context(), map[string]svn.Revnum{"a": 1, "b": 1}, "", false, func(_ string, _ *svn.Lock, pathErr error) error {
		callbacks++
		if pathErr == nil {
			t.Fatal("missing per-path error")
		}
		return nil
	})
	if err != nil || callbacks != 2 {
		t.Fatalf("callbacks=%d error=%v", callbacks, err)
	}
}

func TestUnlockBreakMissingLockCallsBackWithoutUnlock(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodOptions:
			setHTTPv2Headers(w.Header(), true)
		case "REPORT":
			_, _ = io.WriteString(w, `<S:get-locks-report xmlns:S="svn:"/>`)
		default:
			t.Errorf("unexpected request: %s", r.Method)
		}
	}))
	defer server.Close()
	session := openTestSession(t, server.URL+"/repo")
	stop := errors.New("stop unlocking")
	err := session.Unlock(t.Context(), map[string]string{"file": ""}, true, func(path string, lock *svn.Lock, pathErr error) error {
		if path != "file" || lock != nil || !errors.Is(pathErr, svn.ErrRANotLocked) || pathErr.Error() != "file" {
			t.Fatalf("unlock callback: path=%q lock=%v error=%v", path, lock, pathErr)
		}
		return stop
	})
	if err != stop { //nolint:errorlint // The callback's sentinel must be returned by identity.
		t.Fatalf("Unlock returned %v, want unwrapped callback error", err)
	}
}

func testResponse(method string, status int, body string) http.Response {
	return http.Response{
		StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)), Header: http.Header{"Location": {"/new"}},
		Body: io.NopCloser(strings.NewReader(body)), Request: httptest.NewRequest(method, "/repo/a%20b", nil),
	}
}

func davError(code svn.Code) string {
	return fmt.Sprintf(`<D:error xmlns:D="DAV:" xmlns:m="http://apache.org/dav/xmlns"><m:human-readable errcode="%d">
from the server
</m:human-readable></D:error>`, code)
}

func TestLockStatusErrors(t *testing.T) {
	const html = "<html><body><h1>Error</h1></body></html>"
	for _, test := range []struct {
		status        int
		body, message string
		codes         []svn.Code
	}{
		{400, html, "No lock on path 'file' (400 Bad Request)", []svn.Code{svn.ErrFSNoSuchLock}},
		{403, html, "Not authorized to perform lock operation on 'file'", []svn.Code{svn.ErrFSLockOwnerMismatch}},
		{403, davError(svn.ErrReposHookFailure), "Not authorized to perform lock operation on 'file'", []svn.Code{svn.ErrFSLockOwnerMismatch, svn.ErrReposHookFailure}},
		{405, html, "Path 'file' doesn't exist in HEAD revision (405 Method Not Allowed)", []svn.Code{svn.ErrFSOutOfDate}},
		{423, html, "Path 'file' already locked (423 Locked)", []svn.Code{svn.ErrFSPathAlreadyLocked}},
		{423, davError(svn.ErrFSPathAlreadyLocked), "from the server", []svn.Code{svn.ErrFSPathAlreadyLocked}},
		{500, davError(svn.ErrReposHookFailure), "from the server", []svn.Code{svn.ErrReposHookFailure}},
		{404, html, "'/repo/a%20b' path not found", []svn.Code{svn.ErrFSNotFound}},
	} {
		response := testResponse("LOCK", test.status, test.body)
		err := lockStatusError(&response, "file")
		if top, _ := errors.AsType[*svn.Error](err); top.Message != test.message {
			t.Errorf("status %d: %q, want %q", test.status, top.Message, test.message)
		}
		for _, code := range test.codes {
			if !errors.Is(err, code) {
				t.Errorf("status %d: %v is not %v", test.status, err, code)
			}
		}
	}
	response := testResponse("LOCK", http.StatusBadRequest, "")
	if err := lockStatusError(&response, ""); !strings.Contains(err.Error(), "'a b'") {
		t.Errorf("locked file of the session: %v", err)
	}
}

func TestResponseErrorStatus(t *testing.T) {
	const html = "<!DOCTYPE HTML><html><body><p>no</p></body></html>"
	for _, test := range []struct {
		status  int
		body    string
		code    svn.Code
		message string
	}{
		{204, "", svn.ErrFSAlreadyExists, "Path '/repo/a%20b' already exists"},
		{301, html, svn.ErrRADAVRelocated, "Repository moved permanently to '/new'"},
		{302, html, svn.ErrRADAVRelocated, "Repository moved temporarily to '/new'"},
		{403, html, svn.ErrRADAVForbidden, "Access to '/repo/a%20b' forbidden"},
		{404, html, svn.ErrFSNotFound, "'/repo/a%20b' path not found"},
		{404, davError(svn.ErrFSNoSuchRevision), svn.ErrFSNoSuchRevision, "from the server"},
		{405, html, svn.ErrRADAVMethodNotAllowed, "The HTTP method 'PUT' is not allowed on '/repo/a%20b'"},
		{409, html, svn.ErrFSConflict, "'/repo/a%20b' conflicts"},
		{412, html, svn.ErrRADAVPreconditionFailed, "Precondition on '/repo/a%20b' failed"},
		{423, html, svn.ErrFSNoLockToken, "'/repo/a%20b': no lock token available"},
		{500, html, svn.ErrRADAVRequestFailed, "Unexpected server error 500 'Internal Server Error' on '/repo/a%20b'"},
		{501, html, svn.ErrUnsupportedFeature, "The requested feature is not supported by '/repo/a%20b'"},
		{503, html, svn.ErrRADAVRequestFailed, "Unexpected HTTP status 503 'Service Unavailable' on '/repo/a%20b'"},
	} {
		response := testResponse("PUT", test.status, test.body)
		err := responseError(&response)
		if code, _ := svn.ErrorCode(err); code != test.code || err.Error() != test.message {
			t.Errorf("status %d: E%06d %q, want E%06d %q", test.status, code, err, test.code, test.message)
		}
	}
}

var _ ra.LockCallback
