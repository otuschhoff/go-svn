package radav

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestListCancellationInsideFilteredDirectory(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("SVN-Repository-Root", "/repo")
			w.Header().Set("SVN-Repository-UUID", "uuid")
			w.Header().Set("SVN-Youngest-Rev", "3")
			w.Header().Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
			return
		}
		const dir = `<D:resourcetype><D:collection/></D:resourcetype>`
		const file = `<D:resourcetype/><D:getcontentlength>9</D:getcontentlength>`
		p := r.URL.Path
		body := propResponseXML(p, dir)
		if p == "/repo/!svn/rvr/3/trunk" {
			body += propResponseXML(p+"/sub", dir)
		} else {
			body += propResponseXML(p+"/a.txt", file) + propResponseXML(p+"/b.txt", file)
		}
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, multistatusXML(body))
	}))
	defer server.Close()
	session := openTestSession(t, server.URL+"/repo")
	defer testutil.Close(t, session)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := session.List(ctx, "trunk", 3, []string{"*.txt"}, svn.DepthInfinity, svn.DirentKind, func(name string, entry *svn.Dirent) error {
		if name != "/trunk/sub/a.txt" || entry.Path != name || entry.Kind != svn.NodeFile || entry.Size != 0 {
			t.Fatalf("unexpected entry %q: %+v", name, entry)
		}
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("List returned %v, want cancellation", err)
	}
}

func TestReparentRejectsQueryAndFragment(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("SVN-Repository-Root", "/repo")
			w.Header().Set("SVN-Repository-UUID", "uuid")
			w.Header().Set("SVN-Youngest-Rev", "1")
			w.Header().Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	session := openTestSession(t, server.URL+"/repo")
	defer testutil.Close(t, session)
	for _, bad := range []string{server.URL + "/repo/trunk?p=1", server.URL + "/repo/trunk#frag"} {
		if err := session.Reparent(t.Context(), bad); !errors.Is(err, svn.ErrRAIllegalURL) {
			t.Fatalf("Reparent(%q) = %v, want ErrRAIllegalURL", bad, err)
		}
	}
	if err := session.Unlock(t.Context(), map[string]string{"file.txt": "tok>en"}, false, nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("Unlock with invalid token = %v, want ErrIncorrectParams", err)
	}
}
