package svn

import "time"

// Lock is a repository lock on Path. A zero ExpirationDate means that it never expires.
type Lock struct {
	Path           string
	Token          string
	Owner          string
	Comment        string
	IsDAVComment   bool
	CreationDate   time.Time
	ExpirationDate time.Time
}
