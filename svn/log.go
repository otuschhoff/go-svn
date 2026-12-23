package svn

import "time"

// LogChangeAction is the action letter of a changed path in a log entry.
type LogChangeAction byte

// Changed-path actions, using the letters of the Subversion wire protocols.
const (
	LogAdded    LogChangeAction = 'A'
	LogDeleted  LogChangeAction = 'D'
	LogModified LogChangeAction = 'M'
	LogReplaced LogChangeAction = 'R'
)

// ChangedPath describes how a revision changed one path. CopyfromPath and CopyfromRev give
// the copy source of an added or replaced node.
type ChangedPath struct {
	Path          string
	Action        LogChangeAction
	CopyfromPath  string
	CopyfromRev   Revnum
	NodeKind      NodeKind
	TextModified  Tristate
	PropsModified Tristate
}

// LogEntry is one revision reported by a log operation. HasChildren announces merged revisions
// that follow as nested entries.
type LogEntry struct {
	Revision         Revnum
	Author           string
	Date             time.Time
	Message          string
	ChangedPaths     []ChangedPath
	RevProps         Props
	HasChildren      bool
	SubtractiveMerge bool
	NonInheritable   bool // Set by client mergeinfo queries, not RA log.
}
