package dav

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestDatedRevReportConformity verifies mod_dav_svn/reports/dated-rev.c:64-85
// semantics: DAV:creationdate elements are parsed via svn_time_from_cstring
// (svn.ParseDate), retaining the last valid element and returning 400 Bad
// Request when no valid DAV:creationdate is present or when RFC 3339 variants
// rejected by svn_time_from_cstring (non-UTC offsets, missing fractional
// seconds, >6 fractional digits, or wrong XML namespace) are supplied.
func TestDatedRevReportConformity(t *testing.T) {
	t.Parallel()
	h := Handler{
		ParentPath: fixture(t),
		User:       func(*http.Request) string { return "alice" },
	}

	validCases := []struct {
		name    string
		body    string
		wantRev string
	}{
		{
			name:    "canonical_utc_microseconds",
			body:    `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-03T12:00:00.000000Z</D:creationdate></S:dated-rev-report>`,
			wantRev: "<D:version-name>2</D:version-name>",
		},
		{
			name:    "surrounding_cdata_whitespace",
			body:    "<S:dated-rev-report xmlns:S=\"svn:\" xmlns:D=\"DAV:\"><D:creationdate>\n\t 2020-01-04T00:00:00.000000Z \r\n</D:creationdate></S:dated-rev-report>",
			wantRev: "<D:version-name>3</D:version-name>",
		},
		{
			name:    "trailing_chars_after_Z",
			body:    `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-05T00:00:00.000000Z trailing</D:creationdate></S:dated-rev-report>`,
			wantRev: "<D:version-name>4</D:version-name>",
		},
		{
			name:    "leap_second_60Z_rolls_into_r1",
			body:    `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-01T23:59:60.000000Z</D:creationdate></S:dated-rev-report>`,
			wantRev: "<D:version-name>1</D:version-name>",
		},
		{
			name:    "legacy_pre_0_14_gmt_offset",
			body:    `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>Fri 3 Jan 2020 03:00:00.000000 (day 003, dst 0, gmt_off 010800)</D:creationdate></S:dated-rev-report>`,
			wantRev: "<D:version-name>2</D:version-name>",
		},
		{
			name:    "multiple_creationdate_last_valid_wins",
			body:    `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-02T00:00:00.000000Z</D:creationdate><D:creationdate>2020-01-05T00:00:00.000000Z</D:creationdate></S:dated-rev-report>`,
			wantRev: "<D:version-name>4</D:version-name>",
		},
		{
			name:    "invalid_then_valid_creationdate",
			body:    `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>not-a-date</D:creationdate><D:creationdate>2020-01-04T00:00:00.000000Z</D:creationdate></S:dated-rev-report>`,
			wantRev: "<D:version-name>3</D:version-name>",
		},
		{
			name:    "valid_then_invalid_retains_last_valid",
			body:    `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-04T00:00:00.000000Z</D:creationdate><D:creationdate>not-a-date</D:creationdate></S:dated-rev-report>`,
			wantRev: "<D:version-name>3</D:version-name>",
		},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest("REPORT", "/basic/!svn/me", strings.NewReader(tc.body))
			h.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body=%s)", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), tc.wantRev) {
				t.Fatalf("body = %q, want substring %q", w.Body.String(), tc.wantRev)
			}
		})
	}

	invalidCases := []struct {
		name string
		body string
	}{
		{
			name: "missing_creationdate",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"/>`,
		},
		{
			name: "wrong_namespace_svn_creationdate",
			body: `<S:dated-rev-report xmlns:S="svn:"><S:creationdate>2020-01-05T00:00:00.000000Z</S:creationdate></S:dated-rev-report>`,
		},
		{
			name: "empty_creationdate",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate></D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "whitespace_only_creationdate",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>   </D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "non_utc_offset_rejected",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-05T02:00:00.000000+02:00</D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "missing_fractional_seconds_rejected",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-05T00:00:00Z</D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "nanosecond_9_digits_rejected",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-05T00:00:00.123456789Z</D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "lowercase_t_and_z_rejected",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-05t00:00:00.000000z</D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "invalid_calendar_feb_30",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-02-30T00:00:00.000000Z</D:creationdate></S:dated-rev-report>`,
		},
		{
			name: "invalid_second_61",
			body: `<S:dated-rev-report xmlns:S="svn:" xmlns:D="DAV:"><D:creationdate>2020-01-05T00:00:61.000000Z</D:creationdate></S:dated-rev-report>`,
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest("REPORT", "/basic/!svn/me", strings.NewReader(tc.body))
			h.ServeHTTP(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
			}
		})
	}
}
