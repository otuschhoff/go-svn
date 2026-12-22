package wc

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
)

func TestUpdateEditorAddDirectoryNestedWorkingCopy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	local := filepath.Join(db.RootPath(), "nested")
	admin := filepath.Join(local, ".svn")
	if err := os.MkdirAll(admin, workingDirectoryMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(admin, "wc.db"), nil, workingFileMode); err != nil {
		t.Fatal(err)
	}
	var events []notify.Notify
	editor := &updateEditor{database: db, target: 1, options: UpdateOptions{Force: true, Notify: func(n notify.Notify) { events = append(events, n) }}}
	root := &updateDirectory{editor: editor}
	dir, err := root.AddDirectory(ctx, "nested", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = dir.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Action != notify.ActionSkip || events[0].ContentState != 'W' || events[0].Path != local {
		t.Fatalf("nested working copy events = %+v", events)
	}
	row, err := db.readNode(ctx, "NODES_BASE", "nested")
	if err != nil || row.presence != string(PresenceNotPresent) {
		t.Fatalf("skipped marker = %+v, %v", row, err)
	}
	if _, err = db.sql.ExecContext(ctx, `CREATE TRIGGER reject_skip BEFORE INSERT ON NODES
 BEGIN SELECT RAISE(ABORT,'skip rejected'); END`); err != nil {
		t.Fatal(err)
	}
	_, err = root.AddDirectory(ctx, "nested", nil)
	if errors.Unwrap(err) == nil || !strings.Contains(err.Error(), `record skipped update add "nested"`) || len(events) != 1 {
		t.Fatalf("failed skip = %v, events = %+v", err, events)
	}
}

func TestUpdateEditorAddFileCopyMetadata(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	source := &delta.CopySource{Path: "/trunk/file", Rev: 1}
	key := copySourceKey(source.Path, source.Rev)
	editor := &updateEditor{database: db, copySources: map[string]nodeRow{key: {checksum: "bad"}}}
	root := &updateDirectory{editor: editor}
	if _, err := root.AddFile(t.Context(), "copy", source); !errors.Is(err, svn.ErrBadChecksumParse) {
		t.Fatalf("bad copy checksum = %v", err)
	}
	editor.copySources[key] = nodeRow{properties: string(propertyBytes(svn.Props{"p": []byte("base")}))}
	file, err := root.AddFile(t.Context(), "copy", source)
	if err != nil {
		t.Fatal(err)
	}
	if err = file.ChangeProp(t.Context(), "p", []byte("changed")); err != nil {
		t.Fatal(err)
	}
	f := file.(*updateFile)
	if f.baseChecksum != nil || f.baseRevision != source.Rev || string(f.baseProps["p"]) != "base" || string(f.workingProps["p"]) != "base" {
		t.Fatalf("copied file metadata = %+v", f)
	}
}
