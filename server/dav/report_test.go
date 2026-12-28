package dav

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
)

type failedReportWriter struct{}

func (failedReportWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestApplyTextDeltaReturnsWriteError(t *testing.T) {
	// Force the opening tag through the buffer before returning a window handler.
	update := &updateEditor{
		q:    &request{r: httptest.NewRequest("REPORT", "/", nil)},
		b:    bufio.NewWriterSize(failedReportWriter{}, 1),
		bulk: true,
	}
	for name, editor := range map[string]delta.FileEditor{
		"replay": replayFile{replayEditor{b: bufio.NewWriterSize(failedReportWriter{}, 1)}},
		"update": file{&item{updateEditor: update}},
	} {
		handler, err := editor.ApplyTextDelta(t.Context(), nil)
		if handler != nil || !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("%s: got handler %T, error %v; want nil, closed pipe", name, handler, err)
		}
	}
}

func TestOversizedXMLControlRequestsReturn413(t *testing.T) {
	t.Parallel()
	h := Handler{
		ParentPath:        fixture(t),
		DenyRecursiveRoot: true,
		MaxRequestSize:    64,
		User:              func(*http.Request) string { return "alice" },
	}
	for _, tc := range []struct {
		method, target, body string
	}{
		{"REPORT", "/basic/!svn/bc/4/trunk", `<S:log-report xmlns:S="svn:"><S:path>` + strings.Repeat("a", 128) + `</S:path></S:log-report>`},
		{"LOCK", "/basic/trunk/README.txt", `<D:lockinfo xmlns:D="DAV:"><D:owner>` + strings.Repeat("a", 128) + `</D:owner></D:lockinfo>`},
		{"PROPFIND", "/basic/trunk/README.txt", `<D:propfind xmlns:D="DAV:"><D:prop><D:` + strings.Repeat("a", 128) + `/></D:prop></D:propfind>`},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body)))
		if w.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("%s oversized XML got %d, want 413", tc.method, w.Code)
		}
	}
}

func TestUnknownOversizedReportAndInvalidProppatchXML(t *testing.T) {
	t.Parallel()
	h := Handler{
		ParentPath: fixture(t),
		User:       func(*http.Request) string { return "alice" },
	}

	// Unknown REPORT tag exceeding the 32 KiB report writer buffer must still
	// return 501 Not Implemented without flushing 200 OK + tag bytes first.
	bigTag := "unknown-" + strings.Repeat("x", 40_000)
	repReq := httptest.NewRequest("REPORT", "/basic/!svn/bc/4/trunk", strings.NewReader(`<S:`+bigTag+` xmlns:S="svn:"/>`))
	repResp := httptest.NewRecorder()
	h.ServeHTTP(repResp, repReq)
	if repResp.Code != http.StatusNotImplemented {
		t.Fatalf("unknown oversized REPORT status = %d, want 501", repResp.Code)
	}

	// Create a v2 transaction and verify:
	// 1) Invalid multiply-qualified <C:svn:1bad> is rejected with 400 and valid XML.
	// 2) Literal marker names (<C:svn__svn_colon__1bad>, <C:svn__svn_esc_c__1bad>)
	//    are preserved as literal custom properties (never smuggled into <S:1bad/>)
	//    and produce valid 207 Multi-Status XML.
	postReq := httptest.NewRequest("POST", "/basic/!svn/me", strings.NewReader("( create-txn )"))
	postReq.Header.Set("Content-Type", "application/vnd.svn-skel")
	postResp := httptest.NewRecorder()
	h.ServeHTTP(postResp, postReq)
	txnName := postResp.Header().Get("SVN-Txn-Name")
	if postResp.Code != http.StatusCreated || txnName == "" {
		t.Fatalf("POST !svn/me status = %d, txn = %q", postResp.Code, txnName)
	}

	assertValidXML := func(label, body string, allowMultiplyQualified bool) {
		t.Helper()
		var dec *xml.Decoder
		if allowMultiplyQualified {
			dec = davxml.PropertyDecoder([]byte(body))
		} else {
			dec = xml.NewDecoder(strings.NewReader(body))
		}
		for {
			if _, err := dec.Token(); err != nil {
				if errors.Is(err, io.EOF) {
					return
				}
				t.Fatalf("%s response is invalid XML: %v\nbody: %s", label, err, body)
			}
		}
	}

	badPatchBody := `<?xml version="1.0" encoding="utf-8"?><D:propertyupdate xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/"><D:set><D:prop><C:svn:1bad>v</C:svn:1bad></D:prop></D:set></D:propertyupdate>`
	badPatchReq := httptest.NewRequest("PROPPATCH", "/basic/!svn/txn/"+txnName, strings.NewReader(badPatchBody))
	badPatchResp := httptest.NewRecorder()
	h.ServeHTTP(badPatchResp, badPatchReq)
	if badPatchResp.Code != http.StatusBadRequest {
		t.Fatalf("PROPPATCH invalid <C:svn:1bad> status = %d, want 400", badPatchResp.Code)
	}
	assertValidXML("PROPPATCH 400", badPatchResp.Body.String(), false)

	literalMarkerBody := `<?xml version="1.0" encoding="utf-8"?><D:propertyupdate xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/" xmlns:S="http://subversion.tigris.org/xmlns/svn/"><D:set><D:prop>` +
		`<C:svn__svn_colon__1bad>v</C:svn__svn_colon__1bad>` +
		`<C:svn__svn_esc_c__1bad>v2</C:svn__svn_esc_c__1bad>` +
		`<default__svn_esc_c__prop xmlns="http://subversion.tigris.org/xmlns/custom/">v3</default__svn_esc_c__prop>` +
		`<:lead__svn_esc_c__prop xmlns="http://subversion.tigris.org/xmlns/custom/">lead-lit</:lead__svn_esc_c__prop>` +
		`<:lead:prop xmlns="http://subversion.tigris.org/xmlns/custom/">lead-colon</:lead:prop>` +
		`<C:x::>orig-double-colon</C:x::>` +
		`<x__svn_esc_c__: xmlns="http://subversion.tigris.org/xmlns/custom/">orig-trail-lit</x__svn_esc_c__:>` +
		`<C:foo::bar>double-colon</C:foo::bar>` +
		`<C:foo:1bar>colon-digit</C:foo:1bar>` +
		`<S:foo__svn_esc_c__bar>svn-lit</S:foo__svn_esc_c__bar>` +
		`<S:foo:bar>svn-colon</S:foo:bar>` +
		`</D:prop></D:set></D:propertyupdate>`
	patchReq := httptest.NewRequest("PROPPATCH", "/basic/!svn/txn/"+txnName, strings.NewReader(literalMarkerBody))
	patchResp := httptest.NewRecorder()
	h.ServeHTTP(patchResp, patchReq)
	if patchResp.Code != http.StatusMultiStatus {
		t.Fatalf("PROPPATCH literal marker status = %d, want 207\nbody: %s", patchResp.Code, patchResp.Body.String())
	}
	if strings.Contains(patchResp.Body.String(), "<S:1bad") {
		t.Fatalf("literal marker smuggled into S: namespace: %s", patchResp.Body.String())
	}
	assertValidXML("PROPPATCH 207", patchResp.Body.String(), true)

	// Updating <x__svn_esc_c__: xmlns="http://subversion.tigris.org/xmlns/custom/">
	// must modify ONLY "x__svn_esc_c__:" and leave "x::" ("orig-double-colon") untouched.
	updateTrailLitBody := `<?xml version="1.0" encoding="utf-8"?><D:propertyupdate xmlns:D="DAV:"><D:set><D:prop>` +
		`<x__svn_esc_c__: xmlns="http://subversion.tigris.org/xmlns/custom/">updated-trail-lit</x__svn_esc_c__:>` +
		`</D:prop></D:set></D:propertyupdate>`
	trailPatchReq := httptest.NewRequest("PROPPATCH", "/basic/!svn/txn/"+txnName, strings.NewReader(updateTrailLitBody))
	trailPatchResp := httptest.NewRecorder()
	h.ServeHTTP(trailPatchResp, trailPatchReq)
	if trailPatchResp.Code != http.StatusMultiStatus {
		t.Fatalf("PROPPATCH trailing-colon literal marker status = %d, want 207", trailPatchResp.Code)
	}

	// 3) Explicit PROPFIND <D:prop> requesting <S:foo__svn_esc_c__bar/>, <S:foo:bar/>,
	//    <C:svn__svn_esc_c__1bad/>, and default-namespace <default__svn_esc_c__prop/>
	//    must restore escaped SVN and Custom names and return 200 OK values without
	//    collapsing or reporting 404.
	explicitPropfindBody := `<?xml version="1.0" encoding="utf-8"?><D:propfind xmlns:D="DAV:" xmlns:C="http://subversion.tigris.org/xmlns/custom/" xmlns:S="http://subversion.tigris.org/xmlns/svn/"><D:prop>` +
		`<S:foo__svn_esc_c__bar/>` +
		`<S:foo:bar/>` +
		`<C:svn__svn_esc_c__1bad/>` +
		`<default__svn_esc_c__prop xmlns="http://subversion.tigris.org/xmlns/custom/"/>` +
		`<C:x::/>` +
		`<x__svn_esc_c__: xmlns="http://subversion.tigris.org/xmlns/custom/"/>` +
		`</D:prop></D:propfind>`
	pfReq := httptest.NewRequest("PROPFIND", "/basic/!svn/txn/"+txnName, strings.NewReader(explicitPropfindBody))
	pfReq.Header.Set("Depth", "0")
	pfReq.Header.Set("Content-Type", "text/xml; charset=utf-8")
	pfResp := httptest.NewRecorder()
	h.ServeHTTP(pfResp, pfReq)
	if pfResp.Code != http.StatusMultiStatus {
		t.Fatalf("explicit PROPFIND status = %d, want 207", pfResp.Code)
	}
	pfText := pfResp.Body.String()
	assertValidXML("explicit PROPFIND 207", pfText, true)
	if strings.Contains(pfText, "404 Not Found") {
		t.Fatalf("explicit PROPFIND reported 404 for existing escaped property:\n%s", pfText)
	}
	var pfDoc struct {
		Prop struct {
			Items []struct {
				XMLName xml.Name
				Text    string `xml:",chardata"`
			} `xml:",any"`
		} `xml:"response>propstat>prop"`
	}
	if err := davxml.PropertyDecoder(pfResp.Body.Bytes()).Decode(&pfDoc); err != nil {
		t.Fatalf("decode explicit PROPFIND response: %v", err)
	}
	gotProps := make(map[string]string, len(pfDoc.Prop.Items))
	for _, item := range pfDoc.Prop.Items {
		gotProps[davxml.PropertyName(item.XMLName)] = item.Text
	}
	wantProps := map[string]string{
		"svn:foo__svn_esc_c__bar":  "svn-lit",
		"svn:foo:bar":              "svn-colon",
		"svn__svn_esc_c__1bad":     "v2",
		"default__svn_esc_c__prop": "v3",
		"x::":                      "orig-double-colon",
		"x__svn_esc_c__:":          "updated-trail-lit",
	}
	for k, wantVal := range wantProps {
		if gotProps[k] != wantVal {
			t.Fatalf("explicit PROPFIND prop[%q] = %q, want %q (all=%v)", k, gotProps[k], wantVal, gotProps)
		}
	}

	// Verify allprop PROPFIND also preserves stored Subversion property names
	// such as "foo::bar" and "foo:1bar" without dropping them.
	allpropReq := httptest.NewRequest("PROPFIND", "/basic/!svn/txn/"+txnName, strings.NewReader(`<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`))
	allpropReq.Header.Set("Depth", "0")
	allpropReq.Header.Set("Content-Type", "text/xml; charset=utf-8")
	allpropResp := httptest.NewRecorder()
	h.ServeHTTP(allpropResp, allpropReq)
	if allpropResp.Code != http.StatusMultiStatus {
		t.Fatalf("allprop PROPFIND status = %d, want 207", allpropResp.Code)
	}
	var allpropDoc struct {
		Prop struct {
			Items []struct {
				XMLName xml.Name
				Text    string `xml:",chardata"`
			} `xml:",any"`
		} `xml:"response>propstat>prop"`
	}
	if err := davxml.PropertyDecoder(allpropResp.Body.Bytes()).Decode(&allpropDoc); err != nil {
		t.Fatalf("decode allprop PROPFIND response: %v\nbody:\n%s", err, allpropResp.Body.String())
	}
	allpropMap := make(map[string]string, len(allpropDoc.Prop.Items))
	for _, item := range allpropDoc.Prop.Items {
		if name := davxml.PropertyName(item.XMLName); name != "" {
			allpropMap[name] = item.Text
		}
	}
	if allpropMap["foo::bar"] != "double-colon" || allpropMap["foo:1bar"] != "colon-digit" ||
		allpropMap[":lead__svn_esc_c__prop"] != "lead-lit" || allpropMap[":lead:prop"] != "lead-colon" ||
		allpropMap["x::"] != "orig-double-colon" || allpropMap["x__svn_esc_c__:"] != "updated-trail-lit" {
		t.Fatalf("allprop PROPFIND omitted or collided multi-colon/leading-colon/trailing-colon properties: %v", allpropMap)
	}

	// 4) Explicit PROPFIND requesting missing properties in non-SVN/non-Custom
	//    namespaces (arbitrary URI "urn:example", "DAV:", and unqualified "")
	//    with literal marker substrings or extra colons must echo the original
	//    unescaped local names in the 404 propstat (never "__svn_esc_e__").
	missingPropfindBody := `<?xml version="1.0" encoding="utf-8"?><D:propfind xmlns:D="DAV:" xmlns:X="urn:example"><D:prop>` +
		`<X:foo__svn_esc_c__bar/>` +
		`<X:foo:bar/>` +
		`<D:dav__svn_esc_c__missing/>` +
		`<unqual__svn_esc_c__missing xmlns=""/>` +
		`</D:prop></D:propfind>`
	missReq := httptest.NewRequest("PROPFIND", "/basic/!svn/txn/"+txnName, strings.NewReader(missingPropfindBody))
	missReq.Header.Set("Depth", "0")
	missReq.Header.Set("Content-Type", "text/xml; charset=utf-8")
	missResp := httptest.NewRecorder()
	h.ServeHTTP(missResp, missReq)
	if missResp.Code != http.StatusMultiStatus {
		t.Fatalf("missing-ns PROPFIND status = %d, want 207", missResp.Code)
	}
	missText := missResp.Body.String()
	assertValidXML("missing-ns PROPFIND 207", missText, true)
	if strings.Contains(missText, "__svn_esc_e__") {
		t.Fatalf("missing-ns PROPFIND leaked internal escape marker in 404 propstat:\n%s", missText)
	}
	var missDoc struct {
		Propstats []struct {
			Status string `xml:"status"`
			Prop   struct {
				Items []struct {
					XMLName xml.Name
				} `xml:",any"`
			} `xml:"prop"`
		} `xml:"response>propstat"`
	}
	if err := davxml.PropertyDecoder(missResp.Body.Bytes()).Decode(&missDoc); err != nil {
		t.Fatalf("decode missing-ns PROPFIND response: %v", err)
	}
	missingSet := make(map[xml.Name]bool)
	for _, ps := range missDoc.Propstats {
		if strings.Contains(ps.Status, "404") {
			for _, item := range ps.Prop.Items {
				missingSet[xml.Name{Space: item.XMLName.Space, Local: davxml.UnescapeLocal(item.XMLName.Local)}] = true
			}
		}
	}
	for _, wantMissing := range []xml.Name{
		{Space: "urn:example", Local: "foo__svn_esc_c__bar"},
		{Space: "urn:example", Local: "foo:bar"},
		{Space: davxml.DAV, Local: "dav__svn_esc_c__missing"},
		{Space: "", Local: "unqual__svn_esc_c__missing"},
	} {
		if !missingSet[wantMissing] {
			t.Fatalf("404 propstat missing %+v (got %+v)\nbody:\n%s", wantMissing, missingSet, missText)
		}
	}
}

func TestActivitySweepGateCoalescesConcurrentCallers(t *testing.T) {
	t.Parallel()
	var gate activitySweepGate
	nowNs := time.Now().UnixNano()
	var winners atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if gate.tryAcquire("activities.d", nowNs) {
				winners.Add(1)
			}
		})
	}
	wg.Wait()
	if got := winners.Load(); got != 1 {
		t.Fatalf("expected exactly 1 sweep winner, got %d", got)
	}
}

func TestReportEdgeCases(t *testing.T) {
	t.Run("update-report without entry returns 400 with no partial header", func(t *testing.T) {
		h := Handler{ParentPath: fixture(t)}
		body := `<S:update-report xmlns:S="svn:"><S:src-path>/basic/trunk</S:src-path></S:update-report>`
		req := httptest.NewRequest("REPORT", "/basic/!svn/me", strings.NewReader(body))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("update-report without entry status = %d, want 400\nbody: %s", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "<S:update-report") {
			t.Fatalf("unexpected partial update-report header in error response:\n%s", w.Body.String())
		}
	})

	t.Run("a missing revision is named in the error", func(t *testing.T) {
		h := Handler{ParentPath: fixture(t)}
		for _, tt := range [][3]string{
			{"REPORT", "/basic/!svn/me", `<S:update-report xmlns:S="svn:"><S:src-path>/basic/trunk</S:src-path><S:target-revision>99</S:target-revision><S:entry rev="1"/></S:update-report>`},
			{"REPORT", "/basic/!svn/me", `<S:log-report xmlns:S="svn:"><S:start-revision>99</S:start-revision><S:end-revision>99</S:end-revision><S:path></S:path></S:log-report>`},
			{"GET", "/basic/!svn/rvr/99/trunk", ""},
		} {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(tt[0], tt[1], strings.NewReader(tt[2])))
			if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "\nNo such revision 99\n") {
				t.Errorf("%s %s %s: %d %s", tt[0], tt[1], tt[2], w.Code, w.Body)
			}
		}
	})

	t.Run("list-report with creator-displayname caches authors and emits valid XML", func(t *testing.T) {
		h := Handler{ParentPath: fixture(t)}
		body := `<S:list-report xmlns:S="svn:" xmlns:D="DAV:">` +
			`<S:path></S:path><S:depth>infinity</S:depth>` +
			`<S:prop>DAV:creator-displayname</S:prop><S:prop>DAV:version-name</S:prop>` +
			`</S:list-report>`
		req := httptest.NewRequest("REPORT", "/basic/!svn/bc/4/trunk", strings.NewReader(body))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("list-report status = %d, want 200\nbody: %s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "<D:creator-displayname>") {
			t.Fatalf("expected creator-displayname in list-report:\n%s", w.Body.String())
		}
		dec := xml.NewDecoder(strings.NewReader(w.Body.String()))
		for {
			if _, err := dec.Token(); err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				t.Fatalf("list-report response is invalid XML: %v\nbody: %s", err, w.Body.String())
			}
		}
	})

	t.Run("streaming report writers handle nil pointers safely", func(t *testing.T) {
		var buf bytes.Buffer
		bw := bufio.NewWriter(&buf)
		q := &request{ctx: t.Context()}
		if err := writeReportLock(bw, nil); err != nil {
			t.Fatalf("writeReportLock(nil): %v", err)
		}
		if err := writeLogEntry(t.Context(), bw, nil); err != nil {
			t.Fatalf("writeLogEntry(nil): %v", err)
		}
		if err := q.writeListItem(bw, svn.DirentAll, nil, "a", nil); err != nil {
			t.Fatalf("writeListItem(nil): %v", err)
		}
		if err := writeListItemOpenTag(bw, svn.DirentAll, nil); err != nil {
			t.Fatalf("writeListItemOpenTag(nil): %v", err)
		}
		if h := textDelta(t.Context(), nil, 0, "</S:txdelta>"); h != nil {
			t.Fatalf("textDelta(nil) = %v, want nil", h)
		}
		if err := bw.Flush(); err != nil || buf.Len() != 0 {
			t.Fatalf("expected empty buffer after nil writes, got %q (err=%v)", buf.String(), err)
		}
	})

	t.Run("replay ChangeProp and update readReport honor canceled context", func(t *testing.T) {
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		var buf bytes.Buffer
		ed := replayEditor{b: bufio.NewWriter(&buf)}
		if err := ed.ChangeProp(canceled, "svn:mergeinfo", bytes.Repeat([]byte("a"), 256)); !errors.Is(err, context.Canceled) {
			t.Fatalf("replay ChangeProp canceled = %v, want context.Canceled", err)
		}
		upd := &updateEditor{}
		items := []element{{XMLName: xml.Name{Space: "svn:", Local: reportElemMissing}, Text: "a"}}
		if err := upd.readReport(canceled, nil, "", items); !errors.Is(err, context.Canceled) {
			t.Fatalf("update readReport canceled = %v, want context.Canceled", err)
		}
	})

	t.Run("historyReportHandler matches exactly the supported history reports", func(t *testing.T) {
		for _, name := range []string{
			reportDatedRev, reportDeletedRev, reportLocations, reportLocationSegments,
			reportMergeinfo, reportInheritedProps, reportLocks, reportLog, reportList, reportFileRevs,
		} {
			if historyReportHandler(name) == nil {
				t.Errorf("historyReportHandler(%q) = nil, want handler", name)
			}
		}
		for _, name := range []string{"", reportUpdate, reportReplay, "unknown-report"} {
			if historyReportHandler(name) != nil {
				t.Errorf("historyReportHandler(%q) != nil, want nil", name)
			}
		}
	})
}
