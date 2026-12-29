package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// Locator finds repositories under Root like svnserve -r Root [--virtual-host].
type Locator struct {
	Root           string      // Local directory; required.
	VirtualHost    bool        // Include the URL authority as the first path component.
	Cache          *fsfs.Cache // Optional shared FSFS read cache for located repositories.
	RepCacheDriver string      // Optional database/sql driver name for FSFS rep-cache.db.
}

// Location is the result of Locate. Callers should call [Location.Close] when
// finished with the located repository.
type Location struct {
	Repository     *repos.Repository
	ReposRoot      string // Local repository directory.
	FSPath         string // Decoded path within the repository, starting with /.
	ReposURL       string // Canonical client URL with the FSPath components removed.
	AuthzReposName string // Name for [name:/path]; "" means only rules without a repository name apply.
	release        func() error
}

const (
	urlSchemeSep        = "://"
	redactedPassMask    = ":xxxxx@"
	urlAuthorityUserSep = '@'
	urlAuthorityEnd     = "/?#"
	schemeSVN           = "svn"
	schemeSVNPrefix     = "svn+"
	vhostPathPrefix     = "vhost/"
	repoFormatEntry     = "format"
	repoDBEntry         = "db"
	winErrInvalidName   = syscall.Errno(123) // ERROR_INVALID_NAME
	winErrDirectory     = syscall.Errno(267) // ERROR_DIRECTORY
)

func nonNilContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	switch rv := reflect.ValueOf(ctx); rv.Kind() { //nolint:exhaustive // only nillable reflect.Kind values can wrap a typed nil
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		if rv.IsNil() {
			return context.Background()
		}
	}
	return ctx
}

// RedactURLPassword masks any ":password@" userinfo component in raw per
// RFC 3986 §3.2 (authority delimited by "/", "?", or "#") so credentials are
// never echoed in server diagnostics, logs, or ReposURL, while preserving
// passwordless "svn+ssh://user@host" authorities, bracketed IPv6 hosts, and
// query/fragment suffixes with zero heap allocations when no password is present.
func RedactURLPassword(raw string) string {
	scheme, rest, hasScheme := strings.Cut(raw, urlSchemeSep)
	if !hasScheme {
		return raw
	}
	authority := rest
	tail := ""
	if sep := strings.IndexAny(rest, urlAuthorityEnd); sep >= 0 {
		authority, tail = rest[:sep], rest[sep:]
	}
	// Split on the LAST '@' (RFC 3986 §3.2) so passwords containing '@' are fully masked.
	at := strings.LastIndexByte(authority, urlAuthorityUserSep)
	if at < 0 {
		return raw
	}
	user, _, hasPass := strings.Cut(authority[:at], ":")
	if !hasPass {
		return raw
	}
	return scheme + urlSchemeSep + user + redactedPassMask + authority[at+1:] + tail
}

// HasAmbiguousUserinfo reports whether raw has both '@' and '?'/'#' before the
// first '/' after "://". Subversion's canonicalizer and Locator.requestPath
// delimit authority by '/' only, whereas RFC 3986 stops at '?'/'#'; rejecting
// or omitting such inputs from diagnostics prevents unencoded credential
// delimiters from leaking.
func HasAmbiguousUserinfo(raw string) bool {
	_, rest, ok := strings.Cut(raw, urlSchemeSep)
	if !ok {
		return false
	}
	beforeSlash, _, _ := strings.Cut(rest, "/")
	return strings.IndexByte(beforeSlash, urlAuthorityUserSep) >= 0 && strings.ContainsAny(beforeSlash, "?#")
}

// Locate opens the nearest repository enclosing the requested svn:// path.
func (l Locator) Locate(ctx context.Context, rawURL string) (*Location, error) {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	canonical := svnpath.URICanonicalize(rawURL)
	if HasAmbiguousUserinfo(rawURL) || HasAmbiguousUserinfo(canonical) {
		return nil, svn.NewError(svn.ErrBadURL, "Illegal repository URL")
	}
	url := RedactURLPassword(canonical)
	path, mappable, err := l.requestPath(url)
	if err != nil {
		return nil, err
	}
	if l.Root == "" {
		return nil, svn.NewError(svn.ErrBadFilename, fmt.Sprintf("server root is required for '%s'", url))
	}
	root, err := svnpath.DirentAbsolute(filepath.ToSlash(l.Root))
	if err != nil {
		return nil, err
	}
	// Like svnserve, follow symlinks placed under Root by the administrator.
	var full, candidate, suffix string
	if mappable {
		// serve.c:3924-3949 splits on '/' only. A literal backslash belongs
		// to the FS suffix, not to a Windows directory separator.
		if i := strings.IndexByte(path, '\\'); os.PathSeparator == '\\' && i >= 0 {
			cut := strings.LastIndexByte(path[:i], '/') + 1
			path, suffix = path[:cut], path[cut:]
		}
		full = svnpath.DirentJoin(root, path)
		candidate, err = findRoot(ctx, full)
		if err != nil {
			return nil, err
		}
	}
	if candidate == "" || !svnpath.DirentIsAncestor(root, candidate) {
		return nil, svn.NewError(svn.ErrRASvnReposNotFound, fmt.Sprintf("No repository found in '%s'", url))
	}
	local := svnpath.DirentLocalStyle(candidate)
	repo, releaseRepo, err := OpenPooledRepository(ctx, local, l.Cache, l.RepCacheDriver)
	if err != nil {
		return nil, err
	}
	name, _ := svnpath.DirentIsChild(root, candidate)
	fsPath := svnpath.FspathJoin(strings.TrimPrefix(full, candidate), suffix)
	reposURL := url
	// Like svn_path_remove_components, cut the canonical URL once per nonempty FS component.
	for part := range strings.SplitSeq(fsPath, "/") {
		if part != "" {
			reposURL = reposURL[:max(0, strings.LastIndexByte(reposURL, '/'))]
		}
	}
	return &Location{Repository: repo, ReposRoot: local, FSPath: fsPath, ReposURL: reposURL, AuthzReposName: name, release: releaseRepo}, nil
}

// requestPath decodes the path that url names below Root. The result is not mappable to a local
// directory when it starts with a virtual host that Windows would read as a volume.
func (l Locator) requestPath(url string) (string, bool, error) {
	scheme, path, _ := strings.Cut(url, urlSchemeSep)
	if !svnpath.IsURL(url) || (scheme != schemeSVN && !strings.HasPrefix(scheme, schemeSVNPrefix)) {
		return "", false, svn.NewError(svn.ErrBadURL, fmt.Sprintf("Non-svn URL passed to svn server: '%s'", url))
	}
	authority, rest, _ := strings.Cut(path, "/")
	// Match apr_uri_parse in serve.c:find_repos by using only the hostname
	// (never userinfo@) when VirtualHost maps the authority to a subdirectory.
	host := authority
	hasUser := false
	if at := strings.LastIndexByte(authority, urlAuthorityUserSep); at >= 0 {
		host = authority[at+1:]
		hasUser = true
	}
	if !l.VirtualHost {
		path = rest
	} else if hasUser {
		if rest != "" {
			path = host + "/" + rest
		} else {
			path = host
		}
	}
	path, err := svnpath.URIDecode(svnpath.RelpathCanonicalize(path))
	// A vhost authority with a port cannot name a Windows directory.
	// Never pass e.g. "a:1234" to DirentJoin as a drive-relative path.
	mappable := os.PathSeparator != '\\' || !l.VirtualHost || !strings.Contains(host, ":")
	if !mappable {
		// Validate the entire decoded path without interpreting the host as a volume.
		path = vhostPathPrefix + path
	}
	if err != nil || !validPath(path) {
		return "", false, svn.NewError(svn.ErrBadFilename, fmt.Sprintf("Couldn't determine repository path for '%s'", url))
	}
	return path, mappable, nil
}

func validPath(path string) bool {
	if !utf8.ValidString(path) || strings.IndexFunc(path, unicode.IsControl) >= 0 {
		return false
	}
	path = filepath.ToSlash(path)
	if filepath.VolumeName(path) != "" || strings.HasPrefix(path, "/") {
		return false
	}
	for part := range strings.SplitSeq(path, "/") {
		if part == ".." || (os.PathSeparator == '\\' && len(part) >= 2 && strings.Trim(part, ". ") == "") {
			return false
		}
	}
	return true
}

func findRoot(ctx context.Context, candidate string) (string, error) {
	for !isRepository(candidate) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if svnpath.DirentIsRoot(candidate) {
			return "", nil
		}
		candidate = svnpath.DirentDirname(candidate)
	}
	return candidate, nil
}

func isRepository(dir string) bool {
	format, err := os.Lstat(filepath.Join(dir, repoFormatEntry))
	if err != nil {
		return probeFailed(err)
	}
	if !format.Mode().IsRegular() && format.Mode()&os.ModeSymlink == 0 {
		return false
	}
	db, err := os.Stat(filepath.Join(dir, repoDBEntry))
	if err != nil {
		return probeFailed(err)
	}
	return db.IsDir()
}

// On unexpected probe errors, let repos.Open report the failure rather than
// silently falling back to an enclosing repository (check_repos_path).
func probeFailed(err error) bool {
	// svn_types.h:277-287, io.c:2154-2164: valid FS names may be invalid on disk.
	if os.PathSeparator == '\\' && (errors.Is(err, winErrInvalidName) || errors.Is(err, winErrDirectory)) {
		return false
	}
	return !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR)
}
