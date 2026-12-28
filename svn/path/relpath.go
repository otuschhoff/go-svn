package path

// RelpathCanonicalize removes leading slashes, empty components and single dots from a relative path.
func RelpathCanonicalize(value string) string {
	return canonicalComponents(value, false)
}

// RelpathIsCanonical reports whether value is a normalized relative path.
func RelpathIsCanonical(value string) bool {
	return isCanonicalComponents(value, false)
}

// RelpathIsRoot reports whether value is the empty relative path.
func RelpathIsRoot(value string) bool { return value == "" }

const stackJoinSlots = 8

// RelpathJoin appends components as relative paths even if they start with a slash.
func RelpathJoin(base string, components ...string) string {
	result := RelpathCanonicalize(base)
	if len(components) == 0 {
		return result
	}
	if len(components) == 1 {
		return joinCanonical(result, RelpathCanonicalize(components[0]))
	}
	var scratch [stackJoinSlots]string
	var clean []string
	if len(components) <= len(scratch) {
		clean = scratch[:len(components)]
	} else {
		clean = make([]string, len(components))
	}
	for i, component := range components {
		clean[i] = RelpathCanonicalize(component)
	}
	return joinCanonical(result, clean...)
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

// RelpathLongestAncestor returns the longest common sequence of initial path components.
func RelpathLongestAncestor(first, second string) string {
	return longestAncestor(RelpathCanonicalize(first), RelpathCanonicalize(second), RelpathDirname, func(string, string) bool { return true })
}

// RelpathCondense returns the shared relative path and the remaining suffixes.
// If removeRedundant is set, targets below another target are omitted.
func RelpathCondense(targets []string, removeRedundant bool) (string, []string, error) {
	common, condensed := condense(targets, RelpathCanonicalize, RelpathLongestAncestor, RelpathSkipAncestor, removeRedundant)
	return common, condensed, nil
}
