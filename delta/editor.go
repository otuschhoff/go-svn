package delta

import (
	"context"

	"github.com/otuschhoff/go-svn/svn"
)

// Editor receives a tree delta, starting at the root and ending with CloseEdit or AbortEdit.
type Editor interface {
	SetTargetRevision(context.Context, svn.Revnum) error
	OpenRoot(context.Context, svn.Revnum) (DirEditor, error)
	CloseEdit(context.Context) error
	AbortEdit(context.Context) error
}

// DirEditor applies property changes to a directory and edits its immediate children.
type DirEditor interface { //nolint:interfacebloat // The public SVN directory editor must accept all child and property callbacks.
	DeleteEntry(context.Context, string, svn.Revnum) error
	AddDirectory(context.Context, string, *CopySource) (DirEditor, error)
	OpenDirectory(context.Context, string, svn.Revnum) (DirEditor, error)
	ChangeProp(context.Context, string, []byte) error
	AbsentDirectory(context.Context, string) error
	AddFile(context.Context, string, *CopySource) (FileEditor, error)
	OpenFile(context.Context, string, svn.Revnum) (FileEditor, error)
	AbsentFile(context.Context, string) error
	Close(context.Context) error
}

// FileEditor receives property and text changes for one file.
type FileEditor interface {
	ApplyTextDelta(context.Context, *svn.Checksum) (WindowHandler, error)
	ChangeProp(context.Context, string, []byte) error
	Close(context.Context, *svn.Checksum) error
}

// CopySource identifies the repository path and revision copied by an add operation.
type CopySource struct {
	Path string
	Rev  svn.Revnum
}
