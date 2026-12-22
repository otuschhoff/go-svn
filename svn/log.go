package svn

import "time"

// LogChangeAction is the single-letter change code in a Subversion log.
type LogChangeAction byte

// Actions reported for paths changed in a revision.
const (
	LogAdded    LogChangeAction = 'A'
	LogDeleted  LogChangeAction = 'D'
	LogModified LogChangeAction = 'M'
	LogReplaced LogChangeAction = 'R'
)

// ChangedPath records a path change and, for copies, its source path and revision.
type ChangedPath struct {
	Path          string
	Action        LogChangeAction
	CopyfromPath  string
	CopyfromRev   Revnum
	NodeKind      NodeKind
	TextModified  Tristate
	PropsModified Tristate
}

// LogEntry describes a revision, its properties and any reported path changes.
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
