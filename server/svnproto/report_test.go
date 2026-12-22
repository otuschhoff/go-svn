package svnproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
)

func TestReportParsing(t *testing.T) {
	yes, no := rasvn.Word("true"), rasvn.Word("false")
	head := rasvn.List()
	url := "svn://h/repo/other"
	for _, tc := range []struct {
		cmd  string
		args []rasvn.Item
		want reportRequest
	}{
		{"update", []rasvn.Item{head, str("./a//b"), no}, reportRequest{rev: -1, target: "a/b", depth: svn.DepthFiles}},
		{"update", []rasvn.Item{head, str(""), yes, rasvn.Word("empty"), yes, yes}, reportRequest{rev: -1, depth: svn.DepthEmpty, copyfrom: true, ignore: true}},
		{"switch", []rasvn.Item{head, str(""), yes, str(url)}, reportRequest{rev: -1, url: url, ignore: true, depth: svn.DepthInfinity}},
		{"status", []rasvn.Item{str(""), no}, reportRequest{rev: -1, depth: svn.DepthEmpty}},
		{"diff", []rasvn.Item{head, str(""), no, yes, str(url)}, reportRequest{rev: -1, depth: svn.DepthFiles, url: url, ignore: true, text: true}},
	} {
		if got, err := parseReport(tc.cmd, tc.args); err != nil || got != tc.want {
			t.Errorf("%s: %+v %v, want %+v", tc.cmd, got, err, tc.want)
		}
	}
	e, err := parseReportEntry("link-path", []rasvn.Item{str("a/./b"), str(url), rasvn.Number(2), yes, rasvn.List(str("token")), rasvn.Word("files")})
	if err != nil || e != (reportEntry{path: "a/b", url: url, rev: 2, empty: true, token: "token", depth: svn.DepthFiles}) {
		t.Fatal(e, err)
	}
	if e, err = parseReportEntry("set-path", []rasvn.Item{str(""), rasvn.Number(0), no}); err != nil || e.depth != svn.DepthInfinity {
		t.Fatal(e, err)
	}
	if _, err = parseReportEntry("delete-path", []rasvn.Item{str("../escape")}); err == nil {
		t.Fatal("accepted traversal")
	}
	if _, err = parseReportEntry("set-path", []rasvn.Item{str(""), no}); err == nil {
		t.Fatal("accepted invalid revision")
	}
}

type failedReporter struct {
	ra.Reporter
	calls   int
	aborted bool
}

func (r *failedReporter) DeletePath(context.Context, string) error {
	r.calls++
	return svn.ErrReposBadRevisionReport
}
func (r *failedReporter) AbortReport(context.Context) error { r.aborted = true; return nil }

func TestReportFailureAtEnd(t *testing.T) {
	for _, end := range []string{"finish-report", "abort-report"} {
		var out bytes.Buffer
		input := "( delete-path ( 1:a ) ) ( delete-path ( 1:b ) ) ( set-path ( 0: 1 false ) ) ( " + end + " ( ) ) ( next ( ) ) "
		c := connection{reader: rasvn.NewReader(strings.NewReader(input)), writer: rasvn.NewWriter(&out)}
		r := &failedReporter{}
		if err := c.acceptReport(t.Context(), r, nil); err != nil {
			t.Fatal(err)
		}
		var next string
		if err := c.read("w", &next); err != nil || next != "next" || r.calls != 1 || !r.aborted {
			t.Fatalf("%s: %s %v %+v", end, next, err, r)
		}
		prefix := ""
		if end == "finish-report" {
			prefix = "( success ( ( ) 0: ) ) "
		}
		if !strings.HasPrefix(out.String(), fmt.Sprintf("%s( failure ( ( %d ", prefix, svn.ErrReposBadRevisionReport)) || strings.Count(out.String(), "failure") != 1 {
			t.Fatal(out.String())
		}
	}
}

func startUpdate(t *testing.T) (net.Conn, <-chan error, func(string), func() rasvn.Item, func(string)) {
	t.Helper()
	s := newServer(t)
	s.MaxRequestSize = 4096
	client, peer := net.Pipe()
	t.Cleanup(func() { testutil.Close(t, client) })
	if err := client.SetDeadline(time.Now().Add(2 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.ServeConn(t.Context(), peer, "") }()
	r := rasvn.NewReader(client)
	read := func() rasvn.Item {
		t.Helper()
		item, err := r.Decode()
		if err != nil {
			t.Fatal(err)
		}
		return item
	}
	send := func(cmd string) {
		t.Helper()
		if _, err := io.WriteString(client, cmd); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(word string) {
		t.Helper()
		if v := read(); v.List[0].Word != word {
			t.Fatalf("expected %s, got %v", word, v)
		}
	}
	expect("success")
	send(hello)
	expect("success")
	send("( ANONYMOUS ( ) ) ")
	expect("success")
	expect("success")
	send("( update ( ( ) 0: true ) ) ")
	expect("success")

	return client, done, send, read, expect
}

func TestLargeReport(t *testing.T) {
	for _, end := range []string{"finish", "disconnect", "abort", "malformed"} {
		t.Run(end, func(t *testing.T) {
			client, done, send, read, expect := startUpdate(t)
			dir := t.TempDir()
			for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
				t.Setenv(key, dir)
			}
			files := func(want int) {
				t.Helper()
				entries, err := os.ReadDir(dir)
				if err != nil || len(entries) != want {
					t.Fatalf("spill files: %v, %v; want %d", entries, err, want)
				}
			}
			heap := func() uint64 {
				runtime.GC()
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				return m.HeapAlloc
			}
			before := heap()
			send("( set-path ( 0: 0 false ) ) ")
			n := 100_000
			if end == "finish" {
				n = 1_000_000
			}
			var batch strings.Builder
			for i := 1; i < n; i++ {
				fmt.Fprintf(&batch, "( set-path ( 6:%06d 0 false ( ) exclude ) ) ", i)
				if i%1000 == 0 {
					send(batch.String())
					batch.Reset()
				}
			}
			send(batch.String())
			files(1)
			after := heap()
			t.Logf("heap before: %d, after %d set-paths: %d", before, n, after)
			if after > before+(32<<20) {
				t.Fatalf("heap grew from %d to %d", before, after)
			}
			var want error
			switch end {
			case "finish":
				send("( finish-report ( ) ) ")
				expect("success")
				expect("target-rev")
				expect("open-root")
				for item := read(); item.List[0].Word != "close-edit"; item = read() {
					if item.List[0].Word == "abort-edit" {
						t.Fatal(item)
					}
				}
				send("( success ( ) ) ")
				expect("success")
			case "abort":
				send("( abort-report ( ) ) ")
				expect("success")
			case "disconnect":
				want = io.EOF
			case "malformed":
				want = svn.ErrRASvnMalformedData
				send("( set-path ( ) ) ")
			}
			testutil.Close(t, client)
			select {
			case err := <-done:
				if !errors.Is(err, want) {
					t.Fatalf("ServeConn: got %v, want %v", err, want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("server blocked")
			}
			files(0)
		})
	}
}

func TestReportClientAbort(t *testing.T) {
	for _, response := range []string{"abort-edit", "failure", "disconnect"} {
		t.Run(response, func(t *testing.T) {
			client, done, send, read, expect := startUpdate(t)
			send("( set-path ( 0: 0 true ) ) ( finish-report ( ) ) ")
			expect("success")
			expect("target-rev")
			switch response {
			case "disconnect":
				testutil.Close(t, client)
				select {
				case err := <-done:
					if !errors.Is(err, io.ErrClosedPipe) {
						t.Fatalf("ServeConn: got %v, want closed pipe", err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("server blocked after disconnect")
				}
				return
			case "failure":
				send("( failure ( ( 200015 4:stop 0: 0 ) ) ) ")
			default:
				send("( abort-edit ( ) ) ")
			}
			for item := read(); item.List[0].Word != "abort-edit"; item = read() {
				if item.List[0].Word == "failure" {
					t.Fatal("failure before abort-edit", item)
				}
			}
			expect("failure")
			if response == "failure" {
				send("( success ( ) ) ")
				expect("failure") // A stray acknowledgement is an unknown command.
			}
			send("( get-latest-rev ( ) ) ")
			expect("success")
			expect("success")
			testutil.Close(t, client)
			if err := <-done; err != nil && !errors.Is(err, io.EOF) {
				t.Fatal(err)
			}
		})
	}
}
