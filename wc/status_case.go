package wc

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// missingByCase returns the relpaths that are missing on disk although Lstat finds a file:
// a case-insensitive file system returns "readme" for "README". Like libsvn_wc/status.c, which
// compares the names of directory entries. On other file systems it costs one Lstat.
func (database *Database) missingByCase(ctx context.Context, relpaths []string) map[string]bool {
	admin, err := os.Lstat(filepath.Join(database.wcRoot, adminDirName))
	if err != nil {
		return nil
	}
	upper, err := os.Lstat(filepath.Join(database.wcRoot, strings.ToUpper(adminDirName)))
	if err != nil || !os.SameFile(admin, upper) {
		return nil
	}
	children := make(map[string][]string)
	for _, relpath := range relpaths {
		if relpath != "" {
			parent := svnpath.RelpathDirname(relpath)
			children[parent] = append(children[parent], relpath)
		}
	}
	parents := slices.Sorted(maps.Keys(children))
	found := make([][]string, len(parents))
	runParallel(ctx, len(parents), func(i int) {
		found[i] = otherCaseOnly(filepath.Join(database.wcRoot, filepath.FromSlash(parents[i])), children[parents[i]])
	})
	missing := make(map[string]bool)
	for i, parent := range parents { // A parent sorts before the directories below it.
		if missing[parent] {
			found[i] = children[parent]
		}
		for _, relpath := range found[i] {
			missing[relpath] = true
		}
	}
	return missing
}

// otherCaseOnly returns the relpaths whose name in dir is only spelled in another case.
// Names that differ in another way, such as Unicode normalization, are left alone.
func otherCaseOnly(dir string, relpaths []string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil // The caller's Lstat reports it.
	}
	var result []string
	for _, relpath := range relpaths {
		name := svnpath.RelpathBasename(relpath)
		if _, ok := slices.BinarySearchFunc(entries, name, func(e os.DirEntry, name string) int { return strings.Compare(e.Name(), name) }); ok {
			continue
		}
		if slices.ContainsFunc(entries, func(e os.DirEntry) bool { return strings.EqualFold(e.Name(), name) }) {
			result = append(result, relpath)
		}
	}
	return result
}
