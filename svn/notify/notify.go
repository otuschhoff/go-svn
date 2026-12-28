// Package notify defines the progress events reported by working-copy and
// client operations (ported from Apache Subversion's svn_wc_notify_t and
// svn_wc_notify_action_t).
//
// Callers supply an optional [Func] callback in client or working-copy options
// structs. Each [Notify] value carries an [Action] identifying the event kind;
// fields irrelevant to that action remain at their Go zero values. When
// [Notify.ContentState] or [Notify.PropertyState] is populated, it holds the
// single-byte Subversion status column character (such as 'A', 'D', 'U', 'C',
// 'G', 'E', 'R', 'B', or 'W').
package notify

import (
	"github.com/otuschhoff/go-svn/svn"
)

// Action identifies the event that a Notify reports.
type Action uint16

// Notification events.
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

// Notify describes one event. Fields that do not apply to Action keep their zero value.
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

// Func receives notifications while an operation runs.
type Func func(Notify)
