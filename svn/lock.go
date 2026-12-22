package svn

import "time"

// Lock records the token, owner and lifetime of a lock on a repository path.
type Lock struct {
	Path           string
	Token          string
	Owner          string
	Comment        string
	IsDAVComment   bool
	CreationDate   time.Time
	ExpirationDate time.Time
}
