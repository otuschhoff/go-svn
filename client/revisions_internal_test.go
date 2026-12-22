package client

import (
	"errors"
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
	if !targetIsURL("c:relative", "linux") {
		t.Error("a single-letter URI scheme should be accepted on Unix")
	}
	for _, value := range []string{`C:\working\file`, "C:/working/file", `c:working\file`} {
		if targetIsURL(value, "windows") {
			t.Errorf("targetIsURL(%q, windows) = true", value)
		}
	}
	for _, value := range []string{"file:///C:/working/file", "https://example.test/repository"} {
		if !targetIsURL(value, "windows") {
			t.Errorf("targetIsURL(%q, windows) = false", value)
		}
	}
}
