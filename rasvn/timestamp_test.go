package rasvn

import (
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/svn"
)

func TestParseWireTimestampVariantsAcrossDecoders(t *testing.T) {
	t.Parallel()
	wantLegacy := time.Date(2002, 5, 13, 19, 0, 50, 966679000, time.UTC)
	wantLegacyShort := time.Date(2002, 5, 13, 19, 0, 50, 5000, time.UTC)
	wantLeap := time.Date(2017, 1, 1, 0, 0, 0, 0, time.UTC)
	wantNewline := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
	wantSevenDigit := time.Date(2020, 1, 5, 0, 0, 0, 1000, time.UTC)
	wantRFC3339 := time.Date(2021, 6, 15, 10, 30, 0, 0, time.UTC)

	const (
		rawLegacy      = "Mon 13 May 2002 22:00:50.966679 (day 133, dst 1, gmt_off 010800)"
		rawLegacyShort = "Mon 13 May 2002 22:00:50.5 (day 133, dst 1, gmt_off 010800)"
		rawLeap        = "2016-12-31T23:59:60.000000Z"
		rawNewline     = "2020-01-02T00:00:00.000000Z\n"
		rawSevenDigit  = "2020-01-05T00:00:00.0000001Z"
		rawOffset      = "2021-06-15T12:30:00+02:00"
	)

	// 1. parseDirent (used by GetDir, which transmits raw cdate verbatim on svnserve, and Stat).
	for _, tc := range []struct {
		name string
		raw  string
		want time.Time
	}{
		{"legacy_cdate", rawLegacy, wantLegacy},
		{"legacy_short_5us_cdate", rawLegacyShort, wantLegacyShort},
		{"leap_second_cdate", rawLeap, wantLeap},
		{"trailing_newline_cdate", rawNewline, wantNewline},
		{"seven_digit_1us_cdate", rawSevenDigit, wantSevenDigit},
		{"rfc3339_offset_fallback", rawOffset, wantRFC3339},
	} {
		t.Run("dirent_"+tc.name, func(t *testing.T) {
			items := []Item{
				Word("file"),
				Number(42),
				Word("false"),
				Number(7),
				List(String([]byte(tc.raw))),
				List(String([]byte("alice"))),
			}
			d, err := parseDirent(items, "a.txt")
			if err != nil {
				t.Fatalf("parseDirent(%q): %v", tc.raw, err)
			}
			if !d.Time.Equal(tc.want) {
				t.Fatalf("parseDirent(%q).Time = %v, want %v", tc.raw, d.Time, tc.want)
			}
		})
	}

	// 2. parseListDirent (list command).
	listItem := List(
		String([]byte("/a.txt")),
		Word("file"),
		List(String([]byte(rawLeap))),
	)
	_, ld, err := parseListDirent(listItem, svn.DirentKind|svn.DirentTime)
	if err != nil {
		t.Fatalf("parseListDirent: %v", err)
	}
	if !ld.Time.Equal(wantLeap) {
		t.Fatalf("parseListDirent.Time = %v, want %v", ld.Time, wantLeap)
	}

	// 3. parseLogHeader (log command, which also transmits raw svn:date).
	logItem := List(
		List(),
		Number(3),
		List(String([]byte("alice"))),
		List(String([]byte(rawLegacy))),
		List(String([]byte("msg"))),
	)
	le, err := parseLogHeader(logItem)
	if err != nil {
		t.Fatalf("parseLogHeader: %v", err)
	}
	if !le.Date.Equal(wantLegacy) {
		t.Fatalf("parseLogHeader.Date = %v, want %v", le.Date, wantLegacy)
	}

	// 4. parseLock (CreationDate + ExpirationDate).
	lk, err := parseLock([]Item{
		String([]byte("/a.txt")),
		String([]byte("opaquelocktoken:1")),
		String([]byte("alice")),
		List(String([]byte("comment"))),
		String([]byte(rawNewline)),
		List(String([]byte(rawLeap))),
	})
	if err != nil {
		t.Fatalf("parseLock: %v", err)
	}
	if !lk.CreationDate.Equal(wantNewline) || !lk.ExpirationDate.Equal(wantLeap) {
		t.Fatalf("parseLock dates = (%v, %v), want (%v, %v)", lk.CreationDate, lk.ExpirationDate, wantNewline, wantLeap)
	}

	// 5. parseCommitInfo (commit response tuple).
	ci, err := parseCommitInfo(List(
		Number(9),
		List(String([]byte(rawLeap))),
		List(String([]byte("alice"))),
	), "svn://example.org/repo")
	if err != nil {
		t.Fatalf("parseCommitInfo: %v", err)
	}
	if !ci.Date.Equal(wantLeap) {
		t.Fatalf("parseCommitInfo.Date = %v, want %v", ci.Date, wantLeap)
	}

	// 6. Malformed timestamps are rejected cleanly.
	if _, err := parseWireTimestamp("not-a-timestamp", "invalid timestamp"); err == nil {
		t.Fatal("expected error for malformed timestamp")
	}
}
