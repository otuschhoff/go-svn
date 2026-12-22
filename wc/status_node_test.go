package wc

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

func TestStatusForInfoCopiedConflict(t *testing.T) {
	t.Parallel()
	db := Database{optional: true}
	file := filepath.Join(t.TempDir(), "copy")
	if err := os.WriteFile(file, []byte("base\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := svn.Sum(svn.ChecksumSHA1, []byte("base\n"))
	info := &Info{
		Path: file, RelativePath: "copy", Kind: svn.NodeFile, Presence: PresenceNormal, Schedule: ScheduleAdd, Copied: true, OperationDepth: 1,
		Revision: 2, Checksum: &sum, WorkingProperties: svn.Props{props.EOLStyle: []byte("CRLF")},
		Conflict: &Conflict{Text: true, OldPath: file + ".old", Property: true, PropertyPath: file + ".prej"},
	}
	status, err := db.statusForInfo(t.Context(), info)
	if err != nil || status.NodeStatus != StatusAdded || status.TextStatus != StatusAdded || status.Conflicted || info.Conflict != nil {
		t.Fatalf("after removing markers: %+v, %v", status, err)
	}
	info.Conflict = &Conflict{Property: true}
	status, err = db.statusForInfo(t.Context(), info)
	if err != nil || status.NodeStatus != StatusConflicted || status.TextStatus != StatusNormal || status.PropertyStatus != StatusConflicted || !status.Copied {
		t.Fatalf("property conflict on copy: %+v, %v", status, err)
	}
	if err = os.Remove(file); err != nil {
		t.Fatal(err)
	}
	status, err = db.statusForInfo(t.Context(), info)
	if err != nil || status.NodeStatus != StatusMissing || status.TextStatus != StatusMissing || status.PropertyStatus != StatusConflicted || status.Copied || status.Revision.IsValid() {
		t.Fatalf("missing copy: %+v, %v", status, err)
	}
}
