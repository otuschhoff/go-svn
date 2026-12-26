package path

// RelpathCanonicalize removes leading slashes, empty components and single dots from a relative path.
func RelpathCanonicalize(value string) string {
	return canonicalComponents(value, false)
}

// RelpathIsCanonical reports whether value is a normalized relative path.
func RelpathIsCanonical(value string) bool {
	return isCanonicalComponents(value, false)
}

// RelpathJoin appends components as relative paths even if they start with a slash.
func RelpathJoin(base string, components ...string) string {
	result := RelpathCanonicalize(base)
	for _, component := range components {
		result = joinCanonical(result, RelpathCanonicalize(component))
	}
	return result
}

// RelpathDirname returns the canonical relative parent path, empty for a single component.
func RelpathDirname(value string) string {
	directory, _ := splitPath(RelpathCanonicalize(value), "")
	return directory
}

// RelpathBasename returns the last relative path component, or an empty string for the root.
func RelpathBasename(value string) string {
	_, basename := splitPath(RelpathCanonicalize(value), "")
	return basename
}

// RelpathSplit returns the canonical relative parent path and final component.
func RelpathSplit(value string) (string, string) {
	return splitPath(RelpathCanonicalize(value), "")
}

// RelpathSkipAncestor returns the path from parent to child if child is at or below parent.
func RelpathSkipAncestor(parent, child string) (string, bool) {
	return skipAncestor(RelpathCanonicalize(parent), RelpathCanonicalize(child))
}

// RelpathIsAncestor reports whether child equals parent or lies below it.
func RelpathIsAncestor(parent, child string) bool {
	_, ok := RelpathSkipAncestor(parent, child)
	return ok
}

// RelpathIsChild returns the relative path only for strict descendants, at any depth.
func RelpathIsChild(parent, child string) (string, bool) {
	remainder, ok := RelpathSkipAncestor(parent, child)
	return remainder, ok && remainder != ""
}
