package path

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
)

var errDriveRelativePath = errors.New("drive-relative paths require operating-system drive state")

// DirentCanonicalize converts a local path to slash-separated internal form without resolving .. components.
func DirentCanonicalize(value string) string {
	return direntCanonicalize(value, runtime.GOOS == "windows")
}

func direntCanonicalize(value string, windows bool) string {
	if !windows {
		return canonicalComponents(value, strings.HasPrefix(value, "/"))
	}
	value = strings.ReplaceAll(value, `\`, "/")
	if isUNC(value) {
		return canonicalUNC(value)
	}
	if isDrive(value) {
		origPrefix := value[:2]
		prefix := origPrefix
		if origPrefix[0] >= 'a' && origPrefix[0] <= 'z' {
			prefix = string([]byte{origPrefix[0] - ('a' - 'A'), ':'})
		}
		rest := value[2:]
		canonRest := canonicalComponents(rest, strings.HasPrefix(rest, "/"))
		if prefix == origPrefix && canonRest == rest {
			return value
		}
		return prefix + canonRest
	}
	return canonicalComponents(value, strings.HasPrefix(value, "/"))
}

func isCanonicalUNC(value string) bool {
	host, rest, ok := strings.Cut(value[2:], "/")
	if !ok || host == "" {
		return false
	}
	for i := range len(host) {
		// Lowercase ASCII letters/digits/symbols stay unchanged; fall back to
		// canonicalUNC on uppercase ASCII or non-ASCII UTF-8 bytes.
		if (host[i] >= 'A' && host[i] <= 'Z') || host[i] >= 0x80 {
			return false
		}
	}
	share, tail, hasMore := strings.Cut(rest, "/")
	if share == "" {
		return false
	}
	if !hasMore {
		return true
	}
	return tail != "" && hasCleanSegments(tail)
}

func canonicalUNC(value string) string {
	if isCanonicalUNC(value) {
		return value
	}
	parts := make([]string, 0, strings.Count(value[2:], "/")+1)
	for part := range strings.SplitSeq(value[2:], "/") {
		if part == "" || (len(parts) >= 2 && part == ".") {
			continue
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return "/"
	}
	parts[0] = strings.ToLower(parts[0])
	return "//" + strings.Join(parts, "/")
}

// DirentIsCanonical reports whether value is already in canonical local path form.
func DirentIsCanonical(value string) bool {
	return direntIsCanonical(value, runtime.GOOS == "windows")
}

func direntIsCanonical(value string, windows bool) bool {
	return value == direntCanonicalize(value, windows)
}

// DirentIsAbsolute reports whether an internal-style local path is absolute on this platform.
func DirentIsAbsolute(value string) bool {
	return direntIsAbsolute(value, runtime.GOOS == "windows")
}

func direntIsAbsolute(value string, windows bool) bool {
	if windows {
		return strings.HasPrefix(value, "/") || (isDrive(value) && len(value) >= 3 && value[2] == '/')
	}
	return strings.HasPrefix(value, "/")
}

// DirentIsRoot recognizes the local root and, on Windows, drive and UNC share roots.
func DirentIsRoot(value string) bool {
	return direntIsRootForOS(value, runtime.GOOS == "windows")
}

func direntIsRootForOS(value string, windows bool) bool {
	value = direntCanonicalize(value, windows)
	if value == "/" {
		return true
	}
	if windows {
		if isDrive(value) && (len(value) == 2 || value[2:] == "/") {
			return true
		}
		if isUNC(value) {
			return strings.Count(value[2:], "/") == 1
		}
	}
	return false
}

// DirentJoin joins local paths, starting over at an absolute component or a Windows drive.
func DirentJoin(base string, components ...string) string {
	return direntJoinForOS(runtime.GOOS == "windows", base, components...)
}

func direntJoinForOS(windows bool, base string, components ...string) string {
	result := direntCanonicalize(base, windows)
	for _, component := range components {
		component = direntCanonicalize(component, windows)
		if component == "" {
			continue
		}
		if direntIsAbsolute(component, windows) || (windows && isDrive(component)) {
			result = component
			continue
		}
		if strings.HasPrefix(component, "/") {
			if windows && isDrive(result) {
				result = result[:2] + component
			} else {
				result = component
			}
			continue
		}
		result = joinDirentRelative(result, component, windows)
	}
	return direntCanonicalize(result, windows)
}

func joinDirentRelative(base, component string, windows bool) string {
	// On Windows, "X:" is drive-relative; joining "foo" must yield "X:foo"
	// rather than the absolute drive-root path "X:/foo" (dirent_uri.c).
	if windows && len(base) == 2 && isDrive(base) {
		return base + component
	}
	return joinCanonical(base, component)
}

// DirentDirname returns the canonical parent directory, leaving a root unchanged.
func DirentDirname(value string) string {
	directory, _ := direntSplitForOS(value, runtime.GOOS == "windows")
	return directory
}

// DirentBasename returns the last local path component, or an empty string for a root.
func DirentBasename(value string) string {
	_, basename := direntSplitForOS(value, runtime.GOOS == "windows")
	return basename
}

// DirentSplit returns the canonical local directory and final component.
func DirentSplit(value string) (string, string) {
	return direntSplitForOS(value, runtime.GOOS == "windows")
}

func direntSplitForOS(value string, windows bool) (string, string) {
	value = direntCanonicalize(value, windows)
	return splitPath(value, direntRootForOS(value, windows))
}

// DirentSkipAncestor returns the path from parent to child if child is at or below parent.
func DirentSkipAncestor(parent, child string) (string, bool) {
	return direntSkipAncestorForOS(parent, child, runtime.GOOS == "windows")
}

func direntSkipAncestorForOS(parent, child string, windows bool) (string, bool) {
	parent = direntCanonicalize(parent, windows)
	child = direntCanonicalize(child, windows)
	if !sameDirentRootForOS(parent, child, windows) {
		return "", false
	}
	if windows && len(parent) == 2 && isDrive(parent) {
		return child[2:], true
	}
	return skipAncestor(parent, child)
}

// DirentIsAncestor reports whether child equals parent or lies below it.
func DirentIsAncestor(parent, child string) bool {
	_, ok := DirentSkipAncestor(parent, child)
	return ok
}

// DirentIsChild returns the relative path only for strict descendants, at any depth.
func DirentIsChild(parent, child string) (string, bool) {
	remainder, ok := DirentSkipAncestor(parent, child)
	return remainder, ok && remainder != ""
}

// DirentLongestAncestor returns the deepest common directory or an empty string for different roots.
func DirentLongestAncestor(first, second string) string {
	return direntLongestAncestorForOS(first, second, runtime.GOOS == "windows")
}

func direntLongestAncestorForOS(first, second string, windows bool) string {
	first = direntCanonicalize(first, windows)
	second = direntCanonicalize(second, windows)
	if !sameDirentRootForOS(first, second, windows) {
		return ""
	}
	candidate := first
	for {
		if _, ok := direntSkipAncestorForOS(candidate, second, windows); ok {
			return candidate
		}
		parent, _ := direntSplitForOS(candidate, windows)
		if parent == candidate {
			return ""
		}
		candidate = parent
	}
}

// DirentCondense returns the common directory and targets relative to it when possible.
// If removeRedundant is set, targets below another target are omitted.
func DirentCondense(targets []string, removeRedundant bool) (string, []string, error) {
	common, condensed := condense(targets, DirentCanonicalize, DirentLongestAncestor, DirentSkipAncestor, removeRedundant)
	return common, condensed, nil
}

// DirentLocalStyle uses native separators and spells the empty path as ".".
func DirentLocalStyle(value string) string {
	value = DirentCanonicalize(value)
	if value == "" {
		return "."
	}
	if runtime.GOOS == "windows" {
		return strings.ReplaceAll(value, "/", `\`)
	}
	return value
}

// DirentInternalStyle converts a native path to canonical Subversion internal form.
func DirentInternalStyle(value string) string {
	if runtime.GOOS == "windows" {
		value = strings.ReplaceAll(value, `\`, "/")
	}
	return DirentCanonicalize(value)
}

// DirentIsUnderRoot resolves relative against base, rejecting absolute paths,
// Windows drive-prefixed paths, and .. steps above base. It does not check
// filesystem links.
func DirentIsUnderRoot(base, relative string) (string, bool) {
	return direntIsUnderRoot(base, relative, runtime.GOOS == "windows")
}

func direntIsUnderRoot(base, relative string, windows bool) (string, bool) {
	if relative == "" || relative == "." {
		return direntCanonicalize(base, windows), true
	}
	// Normalize Windows backslashes before checking absolute/drive prefixes so
	// inputs like `\evil`, `C:\evil`, `c:/evil`, and `C:evil` cannot bypass checks.
	if windows {
		relative = strings.ReplaceAll(relative, `\`, "/")
		if isDrive(relative) {
			return "", false
		}
	}
	if direntIsAbsolute(relative, windows) {
		return "", false
	}
	result := direntCanonicalize(base, windows)
	depth := 0
	for part := range strings.SplitSeq(relative, "/") {
		switch part {
		case ".", "":
		case "..":
			if depth == 0 {
				return "", false
			}
			result, _ = splitPath(result, direntRootForOS(result, windows))
			depth--
		default:
			if windows && isDrive(part) {
				return "", false
			}
			result = joinDirentRelative(result, part, windows)
			depth++
		}
	}
	return result, true
}

// DirentAbsolute resolves a local path against the working directory.
// Drive-relative Windows paths require drive state and are rejected.
func DirentAbsolute(value string) (string, error) {
	if DirentIsAbsolute(value) {
		return DirentCanonicalize(value), nil
	}
	if runtime.GOOS == "windows" && isDrive(value) {
		return "", errDriveRelativePath
	}
	workingDirectory, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("get current directory: %w", err)
	}
	return DirentJoin(DirentInternalStyle(workingDirectory), value), nil
}

func direntRootForOS(value string, windows bool) string {
	if windows && isUNC(value) {
		host, rest, _ := strings.Cut(value[2:], "/")
		share, _, _ := strings.Cut(rest, "/")
		return "//" + host + "/" + share
	}
	if windows && isDrive(value) {
		if len(value) >= 3 && value[2] == '/' {
			return value[:3]
		}
		return value[:2]
	}
	if strings.HasPrefix(value, "/") {
		return "/"
	}
	return ""
}

func sameDirentRootForOS(first, second string, windows bool) bool {
	return direntRootForOS(first, windows) == direntRootForOS(second, windows)
}

func isDrive(value string) bool {
	return len(value) >= 2 && ((value[0] >= 'A' && value[0] <= 'Z') || (value[0] >= 'a' && value[0] <= 'z')) && value[1] == ':'
}

func isUNC(value string) bool {
	if !strings.HasPrefix(value, "//") {
		return false
	}
	host, rest, ok := strings.Cut(value[2:], "/")
	if !ok || host == "" || host == "." || host == ".." {
		return false
	}
	share, _, _ := strings.Cut(rest, "/")
	return share != "" && share != "." && share != ".."
}
