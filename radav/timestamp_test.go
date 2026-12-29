package radav

import (
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/svn"
)

func TestParseDAVTimestampVariantsAcrossEndpoints(t *testing.T) {
	t.Parallel()
	wantLegacy := time.Date(2002, 5, 13, 19, 0, 50, 966679000, time.UTC)
	wantLegacyShort := time.Date(2002, 5, 13, 19, 0, 50, 5000, time.UTC)
	wantLeap := time.Date(2017, 1, 1, 0, 0, 0, 0, time.UTC)
	wantNewline := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
	wantSevenDigit := time.Date(2020, 1, 5, 0, 0, 0, 1000, time.UTC)
	wantOffset := time.Date(2021, 6, 15, 10, 30, 0, 0, time.UTC)

	const (
		rawLegacy      = "Mon 13 May 2002 22:00:50.966679 (day 133, dst 1, gmt_off 010800)"
		rawLegacyShort = "Mon 13 May 2002 22:00:50.5 (day 133, dst 1, gmt_off 010800)"
		rawLeap        = "2016-12-31T23:59:60.000000Z"
		rawNewline     = "2020-01-02T00:00:00.000000Z\n"
		rawSevenDigit  = "2020-01-05T00:00:00.0000001Z"
		rawOffset      = "2021-06-15T12:30:00+02:00"
	)

	// 1. direntFromProperties (PROPFIND D:creationdate).
	for _, tc := range []struct {
		name string
		raw  string
		want time.Time
	}{
		{"legacy", rawLegacy, wantLegacy},
		{"legacy_short_5us", rawLegacyShort, wantLegacyShort},
		{"leap_second", rawLeap, wantLeap},
		{"trailing_newline", rawNewline, wantNewline},
		{"seven_digit_1us", rawSevenDigit, wantSevenDigit},
		{"rfc3339_offset_fallback", rawOffset, wantOffset},
	} {
		t.Run("propfind_"+tc.name, func(t *testing.T) {
			props := []property{
				{XMLName: xml.Name{Space: nsDAV, Local: "resourcetype"}},
				{XMLName: xml.Name{Space: nsDAV, Local: "version-name"}, Text: "5"},
				{XMLName: xml.Name{Space: nsDAV, Local: "creationdate"}, Text: tc.raw},
			}
			d, err := direntFromProperties("file.txt", props)
			if err != nil {
				t.Fatalf("direntFromProperties(%q): %v", tc.raw, err)
			}
			if !d.Time.Equal(tc.want) {
				t.Fatalf("direntFromProperties(%q).Time = %v, want %v", tc.raw, d.Time, tc.want)
			}
		})
	}

	// 2. mergeProperties.commitInfo (MERGE D:creationdate).
	ci, err := (mergeProperties{Version: "7", Date: rawLeap, Author: "alice"}).commitInfo("https://example.org/repo")
	if err != nil {
		t.Fatalf("commitInfo: %v", err)
	}
	if !ci.Date.Equal(wantLeap) {
		t.Fatalf("commitInfo.Date = %v, want %v", ci.Date, wantLeap)
	}

	// 3. decodeLogItem (log-report S:date).
	rev := svn.Revnum(4)
	le, err := decodeLogItem(logItemXML{Revision: &rev, Date: rawLegacy})
	if err != nil {
		t.Fatalf("decodeLogItem: %v", err)
	}
	if !le.Date.Equal(wantLegacy) {
		t.Fatalf("decodeLogItem.Date = %v, want %v", le.Date, wantLegacy)
	}

	// 4. LOCK X-SVN-Creation-Date header + get-locks-report S:creationdate / S:expirationdate.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodOptions:
			w.Header().Set("SVN-Repository-Root", "/repo")
			w.Header().Set("SVN-Repository-UUID", "uuid")
			w.Header().Set("SVN-Youngest-Rev", "4")
			w.Header().Set("SVN-Me-Resource", "/repo/!svn/me")
			w.Header().Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
			w.Header().Set("SVN-Rev-Stub", "/repo/!svn/rev")
			w.Header().Set("SVN-Txn-Root-Stub", "/repo/!svn/txr")
			w.Header().Set("SVN-Txn-Stub", "/repo/!svn/txn")
		case "LOCK":
			w.Header().Set("X-SVN-Lock-Owner", "alice")
			w.Header().Set("X-SVN-Creation-Date", rawLeap)
			_, _ = io.WriteString(w, `<D:prop xmlns:D="DAV:"><D:lockdiscovery><D:activelock><D:timeout>Infinite</D:timeout><D:locktoken><D:href>opaquelocktoken:1</D:href></D:locktoken><D:owner>msg</D:owner></D:activelock></D:lockdiscovery></D:prop>`)
		case "REPORT":
			_, _ = io.WriteString(w, `<S:get-locks-report xmlns:S="svn:"><S:lock><S:path>/file.txt</S:path><S:token>opaquelocktoken:1</S:token><S:owner>alice</S:owner><S:creationdate>`+rawLegacy+`</S:creationdate><S:expirationdate>`+rawLeap+`</S:expirationdate></S:lock></S:get-locks-report>`)
		}
	}))
	defer srv.Close()

	sess := openTestSession(t, srv.URL+"/repo")
	var locked *svn.Lock
	if lockErr := sess.Lock(t.Context(), map[string]svn.Revnum{"file.txt": 4}, "msg", false, func(_ string, lk *svn.Lock, cbErr error) error {
		locked = lk
		return cbErr
	}); lockErr != nil {
		t.Fatalf("Lock: %v", lockErr)
	}
	if locked == nil || !locked.CreationDate.Equal(wantLeap) {
		t.Fatalf("Lock.CreationDate = %+v, want %v", locked, wantLeap)
	}

	locks, err := sess.GetLocks(t.Context(), "", svn.DepthInfinity)
	if err != nil {
		t.Fatalf("GetLocks: %v", err)
	}
	gotLock := locks["/file.txt"]
	if gotLock == nil || !gotLock.CreationDate.Equal(wantLegacy) || !gotLock.ExpirationDate.Equal(wantLeap) {
		t.Fatalf("GetLocks(/file.txt) = %+v, want (%v, %v)", gotLock, wantLegacy, wantLeap)
	}

	if _, ok := parseDAVTimestamp("not-a-timestamp"); ok {
		t.Fatal("expected false for malformed timestamp")
	}
}
