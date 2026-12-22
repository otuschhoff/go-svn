package wc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
)

func TestStageCommitTextInconsistentEOLCleanup(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	info := &Info{
		Path: filepath.Join(db.wcRoot, "mixed"), Kind: svn.NodeFile, Schedule: ScheduleNormal,
		WorkingProperties: svn.Props{props.EOLStyle: []byte("LF")},
	}
	node := &commitNode{db: db, info: info, status: &Status{}, properties: info.WorkingProperties}
	err := node.stageCommitText(&Difference{Working: strings.NewReader("one\r\ntwo\n")})
	if !errors.Is(err, svn.ErrIOInconsistentEol) || !strings.Contains(err.Error(), info.Path) {
		t.Fatalf("mixed EOL diagnostic: %v", err)
	}
	files, err := os.ReadDir(filepath.Join(db.wcRoot, ".svn", "tmp"))
	if err != nil || len(files) != 0 || node.stagedPath != "" || node.status.TextStatus != StatusModified {
		t.Fatalf("failed staging left files %v, path %q, status %s: %v", files, node.stagedPath, node.status.TextStatus, err)
	}
}

type inheritedCommitDir struct {
	delta.DirEditor
	deleted []svn.Revnum
}

func (dir *inheritedCommitDir) DeleteEntry(_ context.Context, _ string, rev svn.Revnum) error {
	dir.deleted = append(dir.deleted, rev)
	return nil
}

func (*inheritedCommitDir) AddFile(context.Context, string, *delta.CopySource) (delta.FileEditor, error) {
	return canceledCommitFile{}, nil
}

type canceledCommitFile struct{ delta.FileEditor }

func (canceledCommitFile) ApplyTextDelta(context.Context, *svn.Checksum) (delta.WindowHandler, error) {
	return delta.WindowHandlerFunc(func(*delta.Window) error { return context.Canceled }), nil
}

func TestDriveCommitNodeInheritedReplacementDeltaError(t *testing.T) {
	t.Parallel()
	db := &Database{}
	parent := &inheritedCommitDir{}
	nodes := map[string]*commitNode{"child": {
		info: &Info{Kind: svn.NodeFile}, status: &Status{NodeStatus: StatusAdded, Revision: 3}, replaceInherited: true,
	}}
	var actions []notify.Action
	_, err := db.driveCommitNode(t.Context(), parent, "child", nodes, func(n notify.Notify) {
		actions = append(actions, n.Action)
	})
	if !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
		t.Fatalf("expected direct delta callback error, got %v", err)
	}
	if !slices.Equal(parent.deleted, []svn.Revnum{svn.InvalidRevnum}) || !slices.Equal(actions, []notify.Action{notify.ActionCommitReplaced, notify.ActionCommitPostfixTxdelta}) {
		t.Fatalf("deletes = %v, actions = %v", parent.deleted, actions)
	}
}
