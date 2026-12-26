package wc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
)

func TestAddChildrenDepthAndProperties(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	dir := filepath.Join(db.RootPath(), "parent", "dir")
	nested := filepath.Join(dir, "nested")
	if err := os.MkdirAll(filepath.Join(nested, ".svn"), workingDirectoryMode); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(dir, "child")
	if err := os.Mkdir(child, workingDirectoryMode); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "data.BIN")
	if err := os.WriteFile(file, []byte{0}, workingFileMode); err != nil {
		t.Fatal(err)
	}
	var events []notify.Notify
	opts := AddOptions{Parents: true, Depth: svn.DepthFiles, DetectMIMEType: true, AutoProps: map[string]svn.Props{"*.bin": {"custom": []byte("value")}}, Notify: func(n notify.Notify) { events = append(events, n) }}
	if err := db.Add(t.Context(), dir, opts); err != nil {
		t.Fatal(err)
	}
	want := []notify.Notify{
		{Action: notify.ActionCommitAdded, Kind: svn.NodeDir, Path: filepath.Dir(dir)},
		{Action: notify.ActionCommitAdded, Kind: svn.NodeDir, Path: dir},
		{Action: notify.ActionCommitAdded, Kind: svn.NodeFile, Path: file, MimeType: "application/octet-stream"},
	}
	if !slices.Equal(events, want) {
		t.Fatalf("notifications: %+v", events)
	}
	info, err := db.Info(t.Context(), file)
	if err != nil || string(info.WorkingProperties[props.MIMEType]) != want[2].MimeType || string(info.WorkingProperties["custom"]) != "value" {
		t.Fatalf("file properties: %+v, %v", info, err)
	}
	events = nil
	opts.Depth, opts.Force = svn.DepthImmediates, true
	if err = db.Add(t.Context(), dir, opts); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Path != child {
		t.Fatalf("forced add notifications: %+v", events)
	}
}

func TestAddParentCancellationAndMkdirError(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	name := filepath.Join(db.RootPath(), "dir")
	if err := os.Mkdir(name, workingDirectoryMode); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := db.Add(ctx, name, AddOptions{}); !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
		t.Fatalf("canceled add: %v", err)
	}
	if err := db.Mkdir(t.Context(), name, false); !errors.Is(err, os.ErrExist) || !strings.HasPrefix(err.Error(), "Can't create directory '"+name+"': ") {
		t.Fatalf("existing directory: %v", err)
	}
}
