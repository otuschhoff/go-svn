package path

// FspathCanonicalize normalizes a repository path with a single leading slash.
func FspathCanonicalize(value string) string {
	return canonicalComponents(value, true)
}

// FspathIsCanonical reports whether value is an absolute, normalized repository path.
func FspathIsCanonical(value string) bool {
	return isCanonicalComponents(value, true)
}

// FspathJoin appends components to a repository path, ignoring leading slashes on components.
func FspathJoin(base string, components ...string) string {
	result := FspathCanonicalize(base)
	for _, component := range components {
		result = joinCanonical(result, RelpathCanonicalize(component))
	}
	return FspathCanonicalize(result)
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
