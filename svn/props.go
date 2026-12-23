package svn

import (
	"bytes"
	"strings"
)

// Entry properties synthesized on directory and file metadata reads.
const (
	EntryUUID          = "svn:entry:uuid"
	EntryCommittedRev  = "svn:entry:committed-rev"
	EntryCommittedDate = "svn:entry:committed-date"
	EntryLastAuthor    = "svn:entry:last-author"
)

// Props maps property names to their raw values.
type Props map[string][]byte

// Clone returns a deep copy of props, preserving nil.
func (props Props) Clone() Props {
	if props == nil {
		return nil
	}
	clone := make(Props, len(props))
	for name, value := range props {
		clone[name] = bytes.Clone(value)
	}
	return clone
}

// IsSVNProp reports whether name is in the namespace reserved for Subversion.
func IsSVNProp(name string) bool { return strings.HasPrefix(name, "svn:") }

// IsRegularProp reports whether name is a versioned property, not entry or working-copy metadata.
func IsRegularProp(name string) bool {
	return !IsEntryProp(name) && !IsWCProp(name)
}

// IsEntryProp reports whether name is entry metadata synthesized by the repository.
func IsEntryProp(name string) bool { return strings.HasPrefix(name, "svn:entry:") }

// IsWCProp reports whether name is private to a working copy.
func IsWCProp(name string) bool { return strings.HasPrefix(name, "svn:wc:") }
