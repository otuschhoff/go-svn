package dav

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSVNKitDAV(t *testing.T) {
	h := Handler{ParentPath: fixture(t)}
	do := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, "/basic"+path, strings.NewReader(body)))
		if w.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, status, w.Body)
		}
		return w
	}
	w := do("OPTIONS", "/", `<options xmlns="DAV:"><activity-collection-set/></options>`, 200)
	// Header.Get would hide changes in wire spelling.
	for _, key := range []string{"SVN-Youngest-Rev", "SVN-Repository-UUID", "SVN-Me-Resource"} {
		if len(w.Header()[key]) != 1 {
			t.Errorf("missing %s", key)
		}
	}
	do("PROPFIND", "/trunk/README.txt", `<propfind xmlns="DAV:"><prop><lockdiscovery/></prop></propfind>`, 207)
	do("PROPFIND", "/trunk", "", 403)
	do("REPORT", "/!svn/bc/4/trunk", `<mergeinfo-report xmlns="svn:"><revision>-1</revision><path/></mergeinfo-report>`, 200)

	h.DisableV2 = true
	// SVNAdvertiseV2Protocol Off suppresses HTTPv2 discovery headers on OPTIONS
	// while keeping direct HTTPv2 endpoints addressable (mod_dav_svn.c:98,
	// version.c:285, mod_dav_svn_tests.py #8).
	optV1 := do("OPTIONS", "/", `<options xmlns="DAV:"><activity-collection-set/></options>`, 200)
	meKey, youngestKey := "SVN-Me-Resource", "SVN-Youngest-Rev"
	if len(optV1.Header()[meKey]) != 0 {
		t.Fatalf("DisableV2 OPTIONS unexpectedly advertised SVN-Me-Resource: %v", optV1.Header())
	}
	if len(optV1.Header()[youngestKey]) != 1 {
		t.Fatalf("DisableV2 OPTIONS missing SVN-Youngest-Rev: %v", optV1.Header())
	}
	directV2Post := httptest.NewRequest("POST", "/basic/!svn/me", strings.NewReader("( create-txn )"))
	directV2Post.Header.Set("Content-Type", "application/vnd.svn-skel")
	directV2Rec := httptest.NewRecorder()
	h.ServeHTTP(directV2Rec, directV2Post)
	if directV2Rec.Code != 201 {
		t.Fatalf("DisableV2 direct POST /!svn/me: got %d, want 201: %s", directV2Rec.Code, directV2Rec.Body)
	}
	directTxn := directV2Rec.Header().Get("SVN-Txn-Name")
	do("MKCOL", "/!svn/txr/"+directTxn+"/tab%09name", "", 400)
	do("DELETE", "/!svn/txn/"+directTxn, "", 204)

	const act = "/!svn/act/test"
	const checkout = `<checkout xmlns="DAV:"><activity-set><href>/basic` + act + `</href></activity-set></checkout>`
	do("MKACTIVITY", act, "", 201)
	do("MKACTIVITY", act, "", 409)
	do("CHECKOUT", "/!svn/bln/1", checkout, 409)
	do("CHECKOUT", "/!svn/bln/4", checkout, 201)
	do("CHECKOUT", "/!svn/ver/1/trunk/README.txt", checkout, 409)
	w = do("CHECKOUT", "/!svn/ver/4/trunk", checkout, 201)
	if got := w.Header().Get("Location"); got != "http://example.com/basic/!svn/wrk/test/trunk" {
		t.Fatal(got)
	}
	do("PUT", "/!svn/wrk/test/trunk/new", "test", 201)
	do("MERGE", "/trunk", `<merge xmlns="DAV:"><source><href>/basic`+act+`</href></source></merge>`, 200)
	do("DELETE", act, "", 204)
	if got := do("GET", "/trunk/new", "", 200).Body.String(); got != "test" {
		t.Fatal(got)
	}

	// HTTPv1 CHECKOUT on /!svn/vcc/default with <D:apply-to-version/> checks out
	// the youngest baseline (used by ra_serf during `svn import` over HTTPv1).
	const actVCC = "/!svn/act/vcc-test"
	const checkoutNoApply = `<checkout xmlns="DAV:"><activity-set><href>/basic` + actVCC + `</href></activity-set></checkout>`
	const checkoutApply = `<checkout xmlns="DAV:"><activity-set><href>/basic` + actVCC + `</href></activity-set><apply-to-version/></checkout>`
	do("MKACTIVITY", actVCC, "", 201)
	do("CHECKOUT", "/!svn/vcc/default", checkoutNoApply, 405)
	w = do("CHECKOUT", "/!svn/vcc/default", checkoutApply, 201)
	if got := w.Header().Get("Location"); got != "http://example.com/basic/!svn/wbl/vcc-test/5" {
		t.Fatalf("CHECKOUT vcc Location = %q, want .../!svn/wbl/vcc-test/5", got)
	}
	do("DELETE", actVCC, "", 204)

	// Special path names with colons and backslashes (Apache basic_tests.py 38).
	h.DisableV2 = false
	postReq := httptest.NewRequest("POST", "/basic/!svn/me", strings.NewReader("( create-txn )"))
	postReq.Header.Set("Content-Type", "application/vnd.svn-skel")
	pw := httptest.NewRecorder()
	h.ServeHTTP(pw, postReq)
	if pw.Code != 201 {
		t.Fatalf("POST /!svn/me: got %d, want 201: %s", pw.Code, pw.Body)
	}
	txn := pw.Header().Get("SVN-Txn-Name")
	do("MKCOL", "/!svn/txr/"+txn+"/c:hi", "", 201)
	do("MKCOL", "/!svn/txr/"+txn+"/c%3A%5Chi", "", 201)
	do("DELETE", "/!svn/txn/"+txn, "", 204)
}
