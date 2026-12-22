// Package notify defines progress events and callbacks for Subversion operations.
package notify

import (
	"github.com/otuschhoff/go-svn/svn"
)

// Action identifies the event reported by a notification.
type Action uint16

// Events emitted during client operations, including progress and failures.
const (
	ActionSkip Action = iota
	ActionUpdateDelete
	ActionUpdateAdd
	ActionUpdateUpdate
	ActionUpdateCompleted
	ActionStatusCompleted
	ActionCommitModified
	ActionCommitAdded
	ActionCommitDeleted
	ActionCommitReplaced
	ActionCommitPostfixTxdelta
	ActionBlameRevision
	ActionLocked
	ActionUnlocked
	ActionFailedLock
	ActionFailedUnlock
	ActionChangelistSet
	ActionChangelistClear
	ActionMergeBegin
	ActionForeignMergeBegin
	ActionUpdateReplace
	ActionPropertyAdded
	ActionPropertyModified
	ActionPropertyDeleted
	ActionPropertyDeletedNonexistent
	ActionRevisionPropertySet
	ActionRevisionPropertyDeleted
	ActionCommitFinalizing
	ActionCommitCompleted
	ActionMergeRecordBegin
	ActionMergeElide
	ActionTreeConflict
	ActionExternalBegin
	ActionExternalEnd
	ActionExternalRemoved
	ActionRestore
	ActionCommitCopied
	ActionUpdateShadowed
	ActionPatchHunk
	ActionFailedExternal
	ActionResolved
	ActionForeignCopyBegin
	ActionResolvedText
	ActionResolvedTree
	ActionMoveBroken
	ActionURLRedirect
	ActionUpdateBrokenLock
)

// Notify describes one event. Action determines which detail fields apply.
type Notify struct {
	Action                      Action
	MergeRange                  *svn.RevisionRange
	ContentState, PropertyState byte
	Path                        string
	Kind                        svn.NodeKind
	Revision                    svn.Revnum
	Error                       error
	PropertyName                string
	Changelist                  string
	HunkHeader                  string
	HunkOffset, HunkFuzz        int
	SkipReason                  string
	MimeType                    string
	Copied                      bool
	Lock                        *svn.Lock
}

// Func receives a notification as an operation progresses.
type Func func(Notify)
