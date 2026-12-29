// Command gosvn-cmdline-runner executes Apache Subversion's official Python
// cmdline test suites against gosvn-httpd or gosvnserve with timing telemetry.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/otuschhoff/go-svn/internal/cmdlineharness"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := runCLI(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	if code != 0 {
		os.Exit(code)
	}
}

func runCLI(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("gosvn-cmdline-runner", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var cfg cmdlineharness.RunConfig
	var suitesRaw string
	fs.StringVar(&cfg.Mode, "mode", "httpd", "target daemon mode: httpd or svnserve")
	fs.StringVar(&cfg.ServerBin, "server-bin", "", "path to compiled gosvn-httpd or gosvnserve binary")
	fs.StringVar(&cfg.CmdlineDir, "cmdline-dir", "", "path to subversion/tests/cmdline directory")
	fs.StringVar(&cfg.WorkDir, "work-dir", "", "working directory for generated auth/locations files")
	fs.StringVar(&cfg.ListenAddr, "listen", "", "daemon host:port listen address")
	fs.BoolVar(&cfg.DisableV2, "disable-v2", false, "pass --disable-v2 to gosvn-httpd")
	fs.BoolVar(&cfg.Threaded, "threaded", false, "pass -T (threaded mode) to gosvnserve")
	fs.IntVar(&cfg.Compression, "compression", -1, "pass -c <0..9> compression level to gosvnserve (-1 uses default)")
	fs.StringVar(&cfg.HTTPDVersion, "httpd-version", cmdlineharness.DefaultHTTPDVersion, "Apache httpd version reported to svntest")
	fs.StringVar(&cfg.SVNBinDir, "svn-bin", "", "directory containing svn/svnadmin/svnsync/svnmucc/svnrdump")
	fs.StringVar(&cfg.PythonBin, "python", "python3", "Python 3 interpreter")
	fs.StringVar(&cfg.SVNTag, "svn-tag", "1.15.0", "Apache Subversion tag label for Markdown summaries")
	fs.StringVar(&cfg.Label, "label", "", "display label for logs and Markdown summaries")
	fs.StringVar(&cfg.SummaryFile, "summary-file", "", "optional path (e.g. $GITHUB_STEP_SUMMARY) to append Markdown telemetry")
	fs.StringVar(&suitesRaw, "suites", "", "space- or comma-separated *_tests.py list (empty selects mode defaults)")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg.Suites = cmdlineharness.ParseSuites(suitesRaw)
	if _, err := cmdlineharness.Execute(ctx, cfg, stdout, stderr); err != nil {
		fmt.Fprintf(stderr, "gosvn-cmdline-runner: %v\n", err)
		return 1
	}
	return 0
}
