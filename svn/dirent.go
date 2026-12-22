package svn

import "time"

// Dirent describes a repository directory entry and its last change.
type Dirent struct {
	Path       string
	Kind       NodeKind
	Size       int64
	HasProps   bool
	CreatedRev Revnum
	Time       time.Time
	LastAuthor string
}

// DirentFields is a bit mask selecting which directory entry fields to fetch.
type DirentFields uint32

// Combine field flags with bitwise OR, or use DirentAll for every field.
const (
	DirentKind DirentFields = 1 << iota
	DirentSize
	DirentHasProps
	DirentCreatedRev
	DirentTime
	DirentLastAuthor
	DirentAll = DirentKind | DirentSize | DirentHasProps | DirentCreatedRev | DirentTime | DirentLastAuthor
)
