package client

import (
	"errors"
	"runtime"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestResolveInvalidRevisionKind(t *testing.T) {
	revision := svn.Revision{Kind: 255}
	got, err := resolveRARevision(t.Context(), nil, revision)
	if got != svn.InvalidRevnum || !errors.Is(err, svn.ErrClientBadRevision) {
		t.Fatalf("resolveRARevision = %v, %v", got, err)
	}
	got, err = resolveWCRevision(t.Context(), nil, nil, revision)
	if got != svn.InvalidRevnum || !errors.Is(err, svn.ErrClientBadRevision) {
		t.Fatalf("resolveWCRevision = %v, %v", got, err)
	}
}

func TestExternalSiblingRepository(t *testing.T) {
	got, err := resolveExternalURL("svn://host/repos/main", "../other/a #b")
	if err != nil || got != "svn://host/repos/other/a%20%23b" {
		t.Fatalf("resolved %q: %v", got, err)
	}
}

func TestTargetIsURLRejectsWindowsDrivePaths(t *testing.T) {
	for _, value := range []string{`C:\working\file`, "C:/working/file", `c:working\file`} {
		if !hasDriveLetter(value) {
			t.Errorf("hasDriveLetter(%q) = false", value)
		}
		if runtime.GOOS == "windows" && targetIsURL(value) {
			t.Errorf("targetIsURL(%q) = true", value)
		}
	}
	for _, value := range []string{"file:///C:/working/file", "https://example.test/repository"} {
		if hasDriveLetter(value) || !targetIsURL(value) {
			t.Errorf("%q is not recognized as a URL", value)
		}
	}
}
