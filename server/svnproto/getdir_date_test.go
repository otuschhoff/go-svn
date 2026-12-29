package svnproto

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server"
)

// TestGetDirPreservesRawCDateVsStatAndListCanonicalDate verifies upstream
// Apache Subversion 1.15.0 serve.c and marshal.c wire behavior:
//   - get-dir calls svn_repos_get_committed_info and transmits the raw svn:date
//     revprop string (cdate) verbatim whenever created-rev, time, or last-author
//     is requested, falling back to "1970-01-01T00:00:00.000000Z" when svn:date
//     is absent or when dirent-fields is empty ().
//   - stat (serve.c:stat_cmd) and list (marshal.c:svn_ra_svn__write_dirent)
//     format apr_time_t via svn_time_to_cstring ("YYYY-MM-DDTHH:MM:SS.ffffffZ"),
//     yielding "1970-01-01T00:00:00.000000Z" when svn:date is absent
//     (apr_time_t(0)) rather than empty () or Go's year-0001 zero time.Time.
func TestGetDirPreservesRawCDateVsStatAndListCanonicalDate(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	parentDir := t.TempDir()
	repoDir := parentDir + "/repo"

	repo, err := repos.Create(ctx, repoDir, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	commitFileWithRawDate := func(relPath, rawDate string, deleteDate bool) {
		t.Helper()
		txn, cErr := repo.BeginTxnForCommit(ctx, repos.CommitOptions{})
		if cErr != nil {
			t.Fatal(cErr)
		}
		root, cErr := txn.Root(ctx)
		if cErr != nil {
			t.Fatal(cErr)
		}
		if cErr = root.MakeFile(ctx, "/"+relPath); cErr != nil {
			t.Fatal(cErr)
		}
		if cErr = root.ApplyText(ctx, "/"+relPath, strings.NewReader("body\n")); cErr != nil {
			t.Fatal(cErr)
		}
		info, cErr := repo.CommitTxn(ctx, txn, repos.CommitOptions{})
		if cErr != nil {
			t.Fatal(cErr)
		}
		var newVal []byte
		if !deleteDate {
			newVal = []byte(rawDate)
		}
		if cErr = repo.WithRevpropHooks(false, false).ChangeRevisionProp(ctx, info.Revision, props.Date, newVal, nil, true); cErr != nil {
			t.Fatal(cErr)
		}
	}

	// r1: trailing newline after Z (like basic.dump).
	commitFileWithRawDate("newline.txt", "2020-01-02T00:00:00.000000Z\n", false)
	// r2: NUL byte + trailing suffix after Z (marshal.c write_tuple_cstring_opt stops at NUL).
	commitFileWithRawDate("nulsuffix.txt", "2020-01-03T12:34:56.789000Z\x00suffix", false)
	// r3: pre-0.14 legacy Subversion date format.
	commitFileWithRawDate("legacy.txt", "Mon 13 May 2002 22:00:50.966679 (day 133, dst 1, gmt_off 000000)", false)
	// r4: leap-second :60Z timestamp rolled forward by svn_time_from_cstring.
	commitFileWithRawDate("leap.txt", "2016-12-31T23:59:60.000000Z", false)
	// r5: explicit year-0001 timestamp (equals Go zero time.Time, must NOT map to 1970 epoch).
	commitFileWithRawDate("year0001.txt", "0001-01-01T00:00:00.000000Z", false)
	// r6: missing svn:date (cdate == NULL -> epoch fallback in get-dir, stat, and list).
	commitFileWithRawDate("nodate.txt", "", true)

	srv := &Server{Locator: server.Locator{Root: parentDir}}
	runWire := func(cmds string) []rasvn.Item {
		t.Helper()
		const hello = "( 2 ( edit-pipeline svndiff1 absent-entries depth mergeinfo log-revprops ) 20:svn://localhost/repo 4:test ( ) ) ( EXTERNAL ( 0: ) ) "
		rw := &duplexBuffer{Reader: strings.NewReader(hello + cmds)}
		runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_ = srv.ServeConn(runCtx, rw, "alice")
		dec := rasvn.NewReader(bytes.NewReader(rw.out.Bytes()))
		var items []rasvn.Item
		for {
			it, dErr := dec.Decode()
			if dErr != nil {
				break
			}
			items = append(items, it)
		}
		return items
	}

	// 1. get-dir with committed fields preserves raw cdate verbatim (truncated at
	// NUL per ?c C-string serialization) and uses epoch for nodate.txt.
	items := runWire("( get-dir ( 0: ( 6 ) false true ( kind size has-props created-rev time last-author ) ) ) ")
	// Greeting(0), AuthChallenge(1), AuthSuccess(2), ReposInfo(3), CmdAuth(4), GetDirResp(5).
	if len(items) < 6 {
		t.Fatalf("expected >= 6 wire tuples, got %d", len(items))
	}
	entriesList := items[5].List[1].List[2].List
	gotDates := make(map[string]string, len(entriesList))
	for _, e := range entriesList {
		name := string(e.List[0].String)
		gotDates[name] = string(e.List[5].List[0].String)
	}
	wantGetDirDates := map[string]string{
		"newline.txt":   "2020-01-02T00:00:00.000000Z\n",
		"nulsuffix.txt": "2020-01-03T12:34:56.789000Z",
		"legacy.txt":    "Mon 13 May 2002 22:00:50.966679 (day 133, dst 1, gmt_off 000000)",
		"leap.txt":      "2016-12-31T23:59:60.000000Z",
		"year0001.txt":  "0001-01-01T00:00:00.000000Z",
		"nodate.txt":    epochDateString,
	}
	for name, want := range wantGetDirDates {
		if got := gotDates[name]; got != want {
			t.Errorf("get-dir(%s) cdate = %q, want %q", name, got, want)
		}
	}

	// 2. get-dir with empty dirent-fields () emits epoch placeholder on every entry.
	emptyFieldItems := runWire("( get-dir ( 0: ( 6 ) false true ( ) ) ) ")
	for _, e := range emptyFieldItems[5].List[1].List[2].List {
		if got := string(e.List[5].List[0].String); got != epochDateString {
			t.Fatalf("get-dir(fields=()) date = %q, want %q", got, epochDateString)
		}
	}

	// 3. stat (serve.c:stat_cmd) normalizes parsed dates via svn.FormatDate,
	// preserves explicit 0001-01-01T00:00:00.000000Z, and formats missing
	// svn:date (apr_time_t(0)) as epochDateString.
	for _, tc := range []struct {
		file string
		want string
	}{
		{"newline.txt", "2020-01-02T00:00:00.000000Z"},
		{"nulsuffix.txt", "2020-01-03T12:34:56.789000Z"},
		{"legacy.txt", "2002-05-13T22:00:50.966679Z"},
		{"leap.txt", "2017-01-01T00:00:00.000000Z"},
		{"year0001.txt", "0001-01-01T00:00:00.000000Z"},
		{"nodate.txt", epochDateString},
	} {
		stItems := runWire(fmt.Sprintf("( stat ( %d:%s ( 6 ) ) ) ", len(tc.file), tc.file))
		dateList := stItems[5].List[1].List[0].List[0].List[4].List
		var got string
		if len(dateList) > 0 {
			got = string(dateList[0].String)
		}
		if got != tc.want {
			t.Errorf("stat(%s) date = %q, want %q", tc.file, got, tc.want)
		}
	}

	// 4. list (marshal.c:svn_ra_svn__write_dirent) formats apr_time_t via
	// svn_time_to_cstring, preserving explicit year-0001 while yielding
	// epochDateString when svn:date is absent.
	listItems := runWire("( list ( 0: ( 6 ) immediates ( kind time ) ) ) ")
	gotListDates := make(map[string]string, 7)
	for i := 5; i < len(listItems); i++ {
		if listItems[i].Kind == rasvn.WordKind && listItems[i].Word == "done" {
			break
		}
		tup := listItems[i].List
		if len(tup) == 7 && len(tup[5].List) == 1 {
			name := strings.TrimPrefix(string(tup[0].String), "/")
			gotListDates[name] = string(tup[5].List[0].String)
		}
	}
	for name, want := range map[string]string{
		"newline.txt":   "2020-01-02T00:00:00.000000Z",
		"nulsuffix.txt": "2020-01-03T12:34:56.789000Z",
		"legacy.txt":    "2002-05-13T22:00:50.966679Z",
		"leap.txt":      "2017-01-01T00:00:00.000000Z",
		"year0001.txt":  "0001-01-01T00:00:00.000000Z",
		"nodate.txt":    epochDateString,
	} {
		if got := gotListDates[name]; got != want {
			t.Errorf("list(%s) date = %q, want %q", name, got, want)
		}
	}
}
