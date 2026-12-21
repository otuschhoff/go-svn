package radav

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/svn"
)

func TestUpdateAndReplayDriveEditors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == "OPTIONS" {
			writer.Header().Set("SVN-Repository-Root", "/repo")
			writer.Header().Set("SVN-Repository-UUID", "uuid")
			writer.Header().Set("SVN-Youngest-Rev", "3")
			writer.Header().Set("SVN-Me-Resource", "/repo/!svn/me")
			writer.Header().Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
			writer.Header().Set("SVN-Rev-Stub", "/repo/!svn/rev")
			writer.Header().Set("SVN-Allow-Bulk-Updates", "Prefer")
			return
		}
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Fatal(err)
		}
		writer.Header().Set("Content-Type", "application/xml")
		if strings.Contains(string(body), "update-report") {
			if request.URL.Path != "/repo/!svn/me" {
				t.Fatalf("update path=%q", request.URL.Path)
			}
			if !strings.Contains(string(body), `linkpath="/branch &amp; name"`) || !strings.Contains(string(body), `send-all="true"`) || !strings.Contains(string(body), `<S:src-path>/repo</S:src-path>`) {
				t.Fatalf("update body=%s", body)
			}
			_, _ = io.WriteString(writer, `<S:update-report xmlns:S="svn:" send-all="true"><S:target-revision rev="3"/><S:open-directory rev="1"><S:add-directory name="dir"><S:add-file name="file"><S:set-prop name="custom">value</S:set-prop></S:add-file></S:add-directory></S:open-directory></S:update-report>`)
			return
		}
		if strings.Contains(string(body), "replay-report") {
			if request.URL.Path != "/repo" {
				t.Fatalf("replay path=%q", request.URL.Path)
			}
			_, _ = io.WriteString(writer, `<S:editor-report xmlns:S="svn:"><S:target-revision rev="3"/><S:open-root rev="2"/><S:add-directory name="dir"/><S:add-file name="dir/file"/><S:change-file-prop name="custom">dmFsdWU=</S:change-file-prop><S:close-file/><S:close-directory/><S:close-directory/></S:editor-report>`)
			return
		}
		t.Fatalf("body=%s", body)
	}))
	defer server.Close()
	session := openTestSession(t, server.URL+"/repo")
	ctx := context.Background()

	updateEditor := &recordingDAVEditor{}
	reporter, err := session.DoUpdate(ctx, 3, "", svn.DepthInfinity, false, false, updateEditor)
	if err != nil {
		t.Fatal(err)
	}
	if err := reporter.SetPath(ctx, "", 1, svn.DepthInfinity, false, ""); err != nil {
		t.Fatal(err)
	}
	if err := reporter.LinkPath(ctx, "linked", server.URL+"/repo/branch%20%26%20name", 1, svn.DepthInfinity, false, ""); err != nil {
		t.Fatal(err)
	}
	if err := reporter.FinishReport(ctx); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(updateEditor.calls, ","); got != "target:3,root:1,add-dir:dir,add-file:dir/file,prop:custom=value,close-file,close-dir,close-dir,close-edit" {
		t.Fatalf("update calls=%s", got)
	}

	replayEditor := &recordingDAVEditor{}
	if err := session.Replay(ctx, 3, 0, false, replayEditor); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(replayEditor.calls, ","); got != "target:3,root:2,add-dir:dir,add-file:dir/file,prop:custom=value,close-file,close-dir,close-dir" {
		t.Fatalf("replay calls=%s", got)
	}
}

func TestSkeltaUpdateFetchesFulltext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == "OPTIONS" {
			writer.Header().Set("SVN-Repository-Root", "/repo")
			writer.Header().Set("SVN-Repository-UUID", "uuid")
			writer.Header().Set("SVN-Youngest-Rev", "2")
			writer.Header().Set("SVN-Me-Resource", "/repo/!svn/me")
			writer.Header().Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
			writer.Header().Set("SVN-Allow-Bulk-Updates", "Off")
			return
		}
		if request.Method == "GET" {
			if request.URL.Path != "/repo/content" {
				t.Fatalf("GET path=%q", request.URL.Path)
			}
			_, _ = io.WriteString(writer, "fulltext")
			return
		}
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), "send-all") || !strings.Contains(string(body), `<S:include-props>yes</S:include-props>`) {
			t.Fatalf("skelta body=%s", body)
		}
		_, _ = io.WriteString(writer, `<S:update-report xmlns:S="svn:" xmlns:D="DAV:"><S:open-directory rev="1"><S:add-file name="file"><D:checked-in><D:href>/repo/content</D:href></D:checked-in></S:add-file><S:delete-entry name="old" rev="1"/></S:open-directory></S:update-report>`)
	}))
	defer server.Close()
	session := openTestSession(t, server.URL+"/repo")
	editor := &recordingDAVEditor{}
	reporter, err := session.DoUpdate(context.Background(), 2, "", svn.DepthInfinity, false, false, editor)
	if err != nil {
		t.Fatal(err)
	}
	if err := reporter.SetPath(context.Background(), "", 1, svn.DepthInfinity, false, ""); err != nil {
		t.Fatal(err)
	}
	if err := reporter.FinishReport(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(editor.calls, ","); got != "root:1,add-file:file,delta:8,delta-close,close-file,delete,close-dir,close-edit" {
		t.Fatalf("calls=%s", got)
	}
	editor.calls = nil
	reporter, err = session.DoDiff(t.Context(), 2, "", svn.DepthInfinity, true, true, server.URL+"/repo", editor)
	if err != nil {
		t.Fatal(err)
	}
	if err := reporter.SetPath(t.Context(), "", 1, svn.DepthInfinity, false, ""); err != nil {
		t.Fatal(err)
	}
	if err := reporter.FinishReport(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(editor.calls, ","); got != "root:1,add-file:file,delete,delta:8,delta-close,close-file,close-dir,close-edit" {
		t.Fatalf("diff calls=%s", got)
	}
}

type recordingDAVEditor struct{ calls []string }

func (editor *recordingDAVEditor) SetTargetRevision(_ context.Context, revision svn.Revnum) error {
	editor.calls = append(editor.calls, "target:"+strconv.FormatInt(int64(revision), 10))
	return nil
}
func (editor *recordingDAVEditor) OpenRoot(_ context.Context, revision svn.Revnum) (delta.DirEditor, error) {
	editor.calls = append(editor.calls, "root:"+strconv.FormatInt(int64(revision), 10))
	return &recordingDAVDir{editor: editor}, nil
}
func (editor *recordingDAVEditor) CloseEdit(context.Context) error {
	editor.calls = append(editor.calls, "close-edit")
	return nil
}
func (editor *recordingDAVEditor) AbortEdit(context.Context) error {
	editor.calls = append(editor.calls, "abort")
	return nil
}

type recordingDAVDir struct{ editor *recordingDAVEditor }

func (dir *recordingDAVDir) DeleteEntry(context.Context, string, svn.Revnum) error {
	dir.editor.calls = append(dir.editor.calls, "delete")
	return nil
}
func (dir *recordingDAVDir) AddDirectory(_ context.Context, name string, _ *delta.CopySource) (delta.DirEditor, error) {
	dir.editor.calls = append(dir.editor.calls, "add-dir:"+name)
	return &recordingDAVDir{editor: dir.editor}, nil
}
func (dir *recordingDAVDir) OpenDirectory(_ context.Context, name string, _ svn.Revnum) (delta.DirEditor, error) {
	dir.editor.calls = append(dir.editor.calls, "open-dir:"+name)
	return &recordingDAVDir{editor: dir.editor}, nil
}
func (dir *recordingDAVDir) ChangeProp(context.Context, string, []byte) error { return nil }
func (dir *recordingDAVDir) AbsentDirectory(context.Context, string) error    { return nil }
func (dir *recordingDAVDir) AddFile(_ context.Context, name string, _ *delta.CopySource) (delta.FileEditor, error) {
	dir.editor.calls = append(dir.editor.calls, "add-file:"+name)
	return &recordingDAVFile{editor: dir.editor}, nil
}
func (dir *recordingDAVDir) OpenFile(_ context.Context, name string, _ svn.Revnum) (delta.FileEditor, error) {
	dir.editor.calls = append(dir.editor.calls, "open-file:"+name)
	return &recordingDAVFile{editor: dir.editor}, nil
}
func (dir *recordingDAVDir) AbsentFile(context.Context, string) error { return nil }
func (dir *recordingDAVDir) Close(context.Context) error {
	dir.editor.calls = append(dir.editor.calls, "close-dir")
	return nil
}

type recordingDAVFile struct{ editor *recordingDAVEditor }

func (file *recordingDAVFile) ApplyTextDelta(context.Context, *svn.Checksum) (delta.WindowHandler, error) {
	return delta.WindowHandlerFunc(func(window *delta.Window) error {
		if window == nil {
			file.editor.calls = append(file.editor.calls, "delta-close")
		} else {
			file.editor.calls = append(file.editor.calls, "delta:"+strconv.Itoa(window.TargetLength))
		}
		return nil
	}), nil
}
func (file *recordingDAVFile) ChangeProp(_ context.Context, name string, value []byte) error {
	file.editor.calls = append(file.editor.calls, "prop:"+name+"="+string(value))
	return nil
}
func (file *recordingDAVFile) Close(context.Context, *svn.Checksum) error {
	file.editor.calls = append(file.editor.calls, "close-file")
	return nil
}

func TestUpdateEditorSecurityAndCancellation(t *testing.T) {
	foreignHit := false
	foreign := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		foreignHit = true
	}))
	defer foreign.Close()

	var reportXML string
	mode := "ssrf"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("SVN-Repository-Root", "/repo")
			w.Header().Set("SVN-Repository-UUID", "uuid")
			w.Header().Set("SVN-Youngest-Rev", "2")
			w.Header().Set("SVN-Me-Resource", "/repo/!svn/me")
			w.Header().Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
			w.Header().Set("SVN-Allow-Bulk-Updates", "Off")
			return
		}
		if r.Method == http.MethodGet {
			payloads := map[string]string{
				"/repo/one":    "content-1",
				"/repo/two2":   "content-22",
				"/repo/three3": "content-3333",
			}
			_, _ = io.WriteString(w, payloads[r.URL.Path])
			return
		}
		raw, _ := io.ReadAll(r.Body)
		reportXML = string(raw)
		w.Header().Set("Content-Type", "application/xml")
		switch mode {
		case "ssrf":
			_, _ = io.WriteString(w, `<S:update-report xmlns:S="svn:" xmlns:D="DAV:"><S:open-directory rev="1"><S:add-file name="f"><D:checked-in><D:href>`+foreign.URL+`/secret</D:href></D:checked-in></S:add-file></S:open-directory></S:update-report>`)
		case "traversal":
			_, _ = io.WriteString(w, `<S:update-report xmlns:S="svn:"><S:open-directory rev="1"><S:add-file name="../evil"/></S:open-directory></S:update-report>`)
		case "batch":
			_, _ = io.WriteString(w, `<S:update-report xmlns:S="svn:" xmlns:D="DAV:"><S:open-directory rev="1">`+
				`<S:add-file name="f1"><D:checked-in><D:href>/repo/one</D:href></D:checked-in></S:add-file>`+
				`<S:add-file name="f2"><D:checked-in><D:href>/repo/two2</D:href></D:checked-in></S:add-file>`+
				`<S:add-file name="f3"><D:checked-in><D:href>/repo/three3</D:href></D:checked-in></S:add-file>`+
				`<S:delete-entry name="gone" rev="1"/></S:open-directory></S:update-report>`)
		}
	}))
	defer server.Close()

	session := openTestSession(t, server.URL+"/repo")

	// 1. Reject cross-origin skelta <D:href> (SSRF guard) and verify single <S:depth>.
	ed := &recordingDAVEditor{}
	rep, err := session.DoUpdate(t.Context(), 2, "", svn.DepthInfinity, false, false, ed)
	if err != nil {
		t.Fatal(err)
	}
	if setErr := rep.SetPath(t.Context(), "", 1, svn.DepthInfinity, false, ""); setErr != nil {
		t.Fatal(setErr)
	}
	if finishErr := rep.FinishReport(t.Context()); !errors.Is(finishErr, svn.ErrRAIllegalURL) || foreignHit {
		t.Fatalf("cross-origin href err=%v foreignHit=%v", finishErr, foreignHit)
	}
	if strings.Count(reportXML, "<S:depth>") != 1 {
		t.Fatalf("expected exactly 1 <S:depth> tag, got %q", reportXML)
	}

	// 2. Reject path traversal in update-report entry name.
	mode = "traversal"
	rep, err = session.DoUpdate(t.Context(), 2, "", svn.DepthInfinity, false, false, &recordingDAVEditor{})
	if err != nil {
		t.Fatal(err)
	}
	_ = rep.SetPath(t.Context(), "", 1, svn.DepthInfinity, false, "")
	if finishErr := rep.FinishReport(t.Context()); finishErr == nil {
		t.Fatal("expected traversal entry name to fail")
	}

	// 3. Parent DoUpdate context cancellation and AbortReport cancel reporter methods.
	parentCtx, cancelParent := context.WithCancel(t.Context())
	rep, err = session.DoUpdate(parentCtx, 2, "", svn.DepthInfinity, false, false, &recordingDAVEditor{})
	if err != nil {
		t.Fatal(err)
	}
	cancelParent()
	if setErr := rep.SetPath(t.Context(), "", 1, svn.DepthInfinity, false, ""); !errors.Is(setErr, context.Canceled) {
		t.Fatalf("expected parent ctx cancellation in SetPath, got %v", setErr)
	}

	// 4. Batched concurrent skelta prefetch preserves deterministic editor ordering.
	mode = "batch"
	ed = &recordingDAVEditor{}
	rep, err = session.DoDiff(t.Context(), 2, "", svn.DepthInfinity, true, true, server.URL+"/repo", ed)
	if err != nil {
		t.Fatal(err)
	}
	_ = rep.SetPath(t.Context(), "", 1, svn.DepthInfinity, false, "")
	if finishErr := rep.FinishReport(t.Context()); finishErr != nil {
		t.Fatal(finishErr)
	}
	want := "root:1,add-file:f1,add-file:f2,add-file:f3,delete,delta:9,delta-close,close-file,delta:10,delta-close,close-file,delta:12,delta-close,close-file,close-dir,close-edit"
	if got := strings.Join(ed.calls, ","); got != want {
		t.Fatalf("batched diff calls = %s, want %s", got, want)
	}
}

type abortCtxEditor struct {
	recordingDAVEditor
	abortCtxErr error
}

func (e *abortCtxEditor) AbortEdit(ctx context.Context) error {
	e.abortCtxErr = ctx.Err()
	return e.recordingDAVEditor.AbortEdit(ctx)
}

func TestCheckedInHrefScopingSpillAndAbortCleanup(t *testing.T) {
	if got := revisionAttribute(xml.StartElement{Attr: []xml.Attr{{Name: xml.Name{Local: "rev"}, Value: "-5"}}}, "rev"); got != svn.InvalidRevnum {
		t.Fatalf("negative rev attribute = %d, want InvalidRevnum", got)
	}

	largePayload := strings.Repeat("x", maxPrefetchMemBytes+4096)
	cancelDuringReport := false
	reqCtx, cancelReq := context.WithCancel(t.Context())
	defer cancelReq()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("SVN-Repository-Root", "/repo")
			w.Header().Set("SVN-Repository-UUID", "uuid")
			w.Header().Set("SVN-Youngest-Rev", "2")
			w.Header().Set("SVN-Me-Resource", "/repo/!svn/me")
			w.Header().Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
			w.Header().Set("SVN-Allow-Bulk-Updates", "Off")
			return
		}
		if r.Method == http.MethodGet {
			switch r.URL.Path {
			case "/repo/good":
				_, _ = io.WriteString(w, "ok")
			case "/repo/large":
				_, _ = io.WriteString(w, largePayload)
			default:
				t.Errorf("unexpected GET %s", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
			return
		}
		if cancelDuringReport {
			cancelReq()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		// Stray <D:href> outside <D:checked-in> must be ignored; large file exercises temp spill.
		_, _ = io.WriteString(w, `<S:update-report xmlns:S="svn:" xmlns:D="DAV:"><S:open-directory rev="1">`+
			`<S:add-file name="a"><D:checked-in><D:href>/repo/good</D:href></D:checked-in><D:other><D:href>/repo/wrong</D:href></D:other></S:add-file>`+
			`<S:add-file name="b"><D:checked-in><D:href>/repo/large</D:href></D:checked-in></S:add-file>`+
			`</S:open-directory></S:update-report>`)
	}))
	defer server.Close()

	session := openTestSession(t, server.URL+"/repo")
	ed := &abortCtxEditor{}
	rep, err := session.DoDiff(t.Context(), 2, "", svn.DepthInfinity, true, true, server.URL+"/repo", ed)
	if err != nil {
		t.Fatal(err)
	}
	_ = rep.SetPath(t.Context(), "", 1, svn.DepthInfinity, false, "")
	if finishErr := rep.FinishReport(t.Context()); finishErr != nil {
		t.Fatal(finishErr)
	}

	// Verify AbortEdit receives a live cleanup context even when FinishReport's ctx was canceled.
	cancelDuringReport = true
	ed = &abortCtxEditor{}
	rep, err = session.DoUpdate(t.Context(), 2, "", svn.DepthInfinity, false, false, ed)
	if err != nil {
		t.Fatal(err)
	}
	_ = rep.SetPath(t.Context(), "", 1, svn.DepthInfinity, false, "")
	if finishErr := rep.FinishReport(reqCtx); finishErr == nil {
		t.Fatal("expected canceled FinishReport to fail")
	}
	if ed.abortCtxErr != nil {
		t.Fatalf("AbortEdit received canceled context: %v", ed.abortCtxErr)
	}
}

func TestPrefetchBufferCapAndPoolReuse(t *testing.T) {
	exact256K := strings.Repeat("a", maxPrefetchMemBytes)
	spillInput := strings.Repeat("b", maxPrefetchMemBytes+4096)

	for _, tc := range []struct {
		name    string
		payload string
		cl      int64
		wantLen int
	}{
		{"chunked-exact-256k", exact256K, -1, maxPrefetchMemBytes},
		{"known-len-exact-256k", exact256K, int64(len(exact256K)), maxPrefetchMemBytes},
		{"chunked-spill-head", spillInput, -1, maxPrefetchCap},
	} {
		buf := make([]byte, 0, minPrefetchCap)
		if err := readPrefetchHead(strings.NewReader(tc.payload), tc.cl, &buf); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(buf) != tc.wantLen || cap(buf) > maxPrefetchCap {
			t.Fatalf("%s: len=%d cap=%d (maxCap=%d)", tc.name, len(buf), cap(buf), maxPrefetchCap)
		}
		releasePrefetchBuf(&buf)
	}

	// Verify releasePrefetchBuf retains maxPrefetchCap buffers and warm reads make 0 heap allocations.
	warm := make([]byte, 0, maxPrefetchCap)
	var reader strings.Reader
	allocs := testing.AllocsPerRun(50, func() {
		reader.Reset(spillInput)
		if err := readPrefetchHead(&reader, -1, &warm); err != nil {
			t.Fatal(err)
		}
		if cap(warm) != maxPrefetchCap {
			t.Fatalf("cap=%d, want %d", cap(warm), maxPrefetchCap)
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op on warm 256 KiB+1 prefetch head, got %v", allocs)
	}

	// Verify releasePrefetchBuf resets and retains maxPrefetchCap buffers.
	releasePrefetchBuf(&warm)
	if len(warm) != 0 || cap(warm) != maxPrefetchCap {
		t.Fatalf("after releasePrefetchBuf: len=%d cap=%d", len(warm), cap(warm))
	}
}
