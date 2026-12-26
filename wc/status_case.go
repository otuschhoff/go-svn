package wc

import (
	"context"
	"iter"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// ignoresFileCase reports whether the file system of the working copy finds "readme" for "README".
func (database *Database) ignoresFileCase() bool {
	database.caseOnce.Do(func() {
		upper, err := os.Lstat(filepath.Join(database.wcRoot, strings.ToUpper(adminDirName)))
		if err != nil {
			return
		}
		admin, err := os.Lstat(filepath.Join(database.wcRoot, adminDirName))
		database.ignoresCase = err == nil && os.SameFile(admin, upper)
	})
	return database.ignoresCase
}

// missingByCase returns the relpaths that are missing on disk although Lstat finds a file with a
// name in other case. Like libsvn_wc/status.c, which compares the names of directory entries.
func (database *Database) missingByCase(ctx context.Context, relpaths iter.Seq[string]) (map[string]bool, error) {
	if !database.ignoresFileCase() {
		return nil, nil
	}
	children := make(map[string][]string)
	for relpath := range relpaths {
		if relpath != "" {
			parent := svnpath.RelpathDirname(relpath)
			children[parent] = append(children[parent], relpath)
		}
	}
	parents := slices.Collect(maps.Keys(children))
	found := make([][]string, len(parents))
	runParallel(ctx, len(parents), func(i int) {
		found[i] = otherCaseOnly(filepath.Join(database.wcRoot, filepath.FromSlash(parents[i])), children[parents[i]])
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	missing := make(map[string]bool)
	for _, relpath := range slices.Concat(found...) {
		missing[relpath] = true
	}
	return missing, nil
}

// otherCaseOnly returns the relpaths whose name in dir is only spelled in another case.
// Names that differ in another way, such as Unicode normalization, are left alone.
func otherCaseOnly(dir string, relpaths []string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil // The caller's Lstat reports it.
	}
	var result []string
	var folded map[string]bool
	for _, relpath := range relpaths {
		name := svnpath.RelpathBasename(relpath)
		if _, ok := slices.BinarySearchFunc(entries, name, func(e os.DirEntry, name string) int { return strings.Compare(e.Name(), name) }); ok {
			continue
		}
		if folded == nil {
			folded = make(map[string]bool, len(entries))
			for _, e := range entries {
				folded[foldName(e.Name())] = true
			}
		}
		if folded[foldName(name)] {
			result = append(result, relpath)
		}
	}
	return result
}

// foldName returns the same string for all names that strings.EqualFold treats as equal.
func foldName(name string) string {
	return strings.Map(func(r rune) rune {
		lowest := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			lowest = min(lowest, next)
		}
		return lowest
	}, name)
}
