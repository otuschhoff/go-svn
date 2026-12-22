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

// Props maps Subversion property names to arbitrary byte values.
type Props map[string][]byte

// Clone copies both the map and its values, preserving nil.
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

// IsSVNProp reports whether name is in the reserved svn: namespace.
func IsSVNProp(name string) bool { return strings.HasPrefix(name, "svn:") }

// IsRegularProp reports whether name is neither an entry nor a working-copy property.
func IsRegularProp(name string) bool {
	return !IsEntryProp(name) && !IsWCProp(name)
}

// IsEntryProp reports whether name has the svn:entry: prefix.
func IsEntryProp(name string) bool { return strings.HasPrefix(name, "svn:entry:") }

// IsWCProp reports whether name has the svn:wc: prefix.
func IsWCProp(name string) bool { return strings.HasPrefix(name, "svn:wc:") }
