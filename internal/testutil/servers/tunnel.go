package servers

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
)

func TunnelScript(t testing.TB, repositoryRoot string) string {
	t.Helper()
	svnserve := testutil.RequireTool(t, "svnserve", "GOSVN_SVNSERVE")
	repositoryRoot = absoluteDirectory(t, repositoryRoot)

	path := filepath.Join(t.TempDir(), "svn-tunnel")
	var content string
	if runtime.GOOS == "windows" {
		path += ".cmd"
		content = fmt.Sprintf("@echo off\r\n\"%s\" -t -r \"%s\"\r\n", escapeBatch(svnserve), escapeBatch(repositoryRoot))
	} else {
		content = fmt.Sprintf("#!/bin/sh\nexec %s -t -r %s\n", shellQuote(svnserve), shellQuote(repositoryRoot))
	}
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil { //nolint:gosec // SVN_SSH must be able to execute this private tunnel script
		t.Fatalf("write tunnel script: %v", err)
	}
	return path
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func escapeBatch(value string) string {
	return strings.ReplaceAll(value, "%", "%%")
}
