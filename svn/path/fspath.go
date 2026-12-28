package path

// FspathCanonicalize normalizes a repository path with a single leading slash.
func FspathCanonicalize(value string) string {
	return canonicalComponents(value, true)
}

// FspathIsCanonical reports whether value is an absolute, normalized repository path.
func FspathIsCanonical(value string) bool {
	return isCanonicalComponents(value, true)
}

// FspathIsRoot reports whether value is the repository root "/".
func FspathIsRoot(value string) bool { return value == "/" }

// FspathJoin appends components to a repository path, ignoring leading slashes on components.
func FspathJoin(base string, components ...string) string {
	result := FspathCanonicalize(base)
	if len(components) == 0 {
		return result
	}
	if len(components) == 1 {
		return FspathCanonicalize(joinCanonical(result, RelpathCanonicalize(components[0])))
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
	return FspathCanonicalize(joinCanonical(result, clean...))
}

// FspathDirname returns the canonical parent repository path, or "/" for the root.
func FspathDirname(value string) string {
	directory, _ := splitPath(FspathCanonicalize(value), "/")
	return directory
}

// FspathBasename returns the last repository path component, or an empty string for the root.
func FspathBasename(value string) string {
	_, basename := splitPath(FspathCanonicalize(value), "/")
	return basename
}

// FspathSplit returns the canonical parent repository path and final component.
func FspathSplit(value string) (string, string) {
	return splitPath(FspathCanonicalize(value), "/")
}

// FspathSkipAncestor returns the path from parent to child if child is at or below parent.
func FspathSkipAncestor(parent, child string) (string, bool) {
	return skipAncestor(FspathCanonicalize(parent), FspathCanonicalize(child))
}

// FspathIsAncestor reports whether child equals parent or lies below it.
func FspathIsAncestor(parent, child string) bool {
	_, ok := FspathSkipAncestor(parent, child)
	return ok
}

// FspathIsChild returns the relative path only for strict descendants, at any depth.
func FspathIsChild(parent, child string) (string, bool) {
	remainder, ok := FspathSkipAncestor(parent, child)
	return remainder, ok && remainder != ""
}

// FspathLongestAncestor returns the deepest repository path shared by both paths.
func FspathLongestAncestor(first, second string) string {
	return longestAncestor(FspathCanonicalize(first), FspathCanonicalize(second), FspathDirname, func(string, string) bool { return true })
}

// FspathCondense returns the common repository path and targets relative to it.
// If removeRedundant is set, targets below another target are omitted.
func FspathCondense(targets []string, removeRedundant bool) (string, []string, error) {
	common, condensed := condense(targets, FspathCanonicalize, FspathLongestAncestor, FspathSkipAncestor, removeRedundant)
	return common, condensed, nil
}
