package svn

import "time"

// Dirent describes one directory entry. Only the requested DirentFields are meaningful.
type Dirent struct {
	Path       string
	Kind       NodeKind
	Size       int64
	HasProps   bool
	CreatedRev Revnum
	Time       time.Time
	LastAuthor string
}

// DirentFields is a bit set selecting the Dirent fields a listing must fill in.
type DirentFields uint32

// Individual Dirent fields, and DirentAll for every one of them.
const (
	DirentKind DirentFields = 1 << iota
	DirentSize
	DirentHasProps
	DirentCreatedRev
	DirentTime
	DirentLastAuthor
	DirentAll = DirentKind | DirentSize | DirentHasProps | DirentCreatedRev | DirentTime | DirentLastAuthor
)
