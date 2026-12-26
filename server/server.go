// Package server implements a Subversion server core shared by protocol front-ends.
package server

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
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

// Location is the result of Locate.
type Location struct {
	Repository     *repos.Repository
	ReposRoot      string // Local repository directory.
	FSPath         string // Decoded path within the repository, starting with /.
	ReposURL       string // Canonical client URL with the FSPath components removed.
	AuthzReposName string // Name for [name:/path]; "" means only rules without a repository name apply.
}

const (
	urlSchemeSep        = "://"
	redactedPassMask    = ":xxxxx@"
	urlAuthorityUserSep = '@'
	urlAuthorityEnd     = "/?#"
)

func nonNilContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func isDecimalPort(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isSVNScheme(scheme string) bool {
	return strings.EqualFold(scheme, "svn") || (len(scheme) > 4 && strings.EqualFold(scheme[:4], "svn+"))
}

func isBracketedIPv6Host(authority string) bool {
	if !strings.HasPrefix(authority, "[") {
		return false
	}
	inner, rest, ok := strings.Cut(authority[1:], "]")
	if !ok || inner == "" {
		return false
	}
	if rest != "" && (!strings.HasPrefix(rest, ":") || !isDecimalPort(rest[1:])) {
		return false
	}
	addr, err := netip.ParseAddr(inner)
	return err == nil && addr.Is6()
}

// RedactURLPassword masks any ":password@" userinfo component in raw so
// credentials are never echoed in server diagnostics, logs, or ReposURL,
// while preserving passwordless "svn+ssh://user@host" authorities, bracketed
// IPv6 hosts, and RFC 3986 query/fragment suffixes without a path slash.
func RedactURLPassword(raw string) string {
	scheme, rest, hasScheme := strings.Cut(raw, urlSchemeSep)
	if !hasScheme {
		return raw
	}
	authority, tail := splitAuthority(rest)
	if isSVNScheme(scheme) {
		return redactSVNURL(scheme, rest, authority, tail, raw)
	}
	return redactGenericURL(scheme, rest, authority, tail, raw)
}

func splitAuthority(rest string) (string, string) {
	if sep := strings.IndexAny(rest, urlAuthorityEnd); sep >= 0 {
		return rest[:sep], rest[sep:]
	}
	return rest, ""
}

func redactSVNURL(scheme, rest, authority, tail, raw string) string {
	pathlessOrSlashed := strings.IndexByte(rest, '/') < 0 || (tail != "" && tail[0] == '/')
	if pathlessOrSlashed {
		if isBracketedIPv6Host(authority) {
			return raw
		}
		if at := strings.LastIndexByte(authority, urlAuthorityUserSep); at >= 0 &&
			strings.IndexByte(authority[:at], ':') < 0 &&
			isBracketedIPv6Host(authority[at+1:]) {
			return raw
		}
	}
	// Locator.requestPath delimits svn:// and svn+*:// authorities by '/' only.
	return redactSlashAuthority(scheme, rest, raw)
}

func redactGenericURL(scheme, rest, authority, tail, raw string) string {
	if isBracketedIPv6Host(authority) {
		return raw
	}
	if at := strings.LastIndexByte(authority, urlAuthorityUserSep); at >= 0 {
		user, _, hasPass := strings.Cut(authority[:at], ":")
		if !hasPass {
			return raw
		}
		if hasAtBeforeSlash(tail) {
			return redactSlashAuthority(scheme, rest, raw)
		}
		return scheme + urlSchemeSep + user + redactedPassMask + authority[at+1:] + tail
	}
	if tail == "" || tail[0] == '/' {
		return raw
	}
	if _, afterColon, hasColon := strings.Cut(authority, ":"); !hasColon || isDecimalPort(afterColon) {
		return raw
	}
	return redactSlashAuthority(scheme, rest, raw)
}

func hasAtBeforeSlash(tail string) bool {
	if tail == "" || tail[0] == '/' {
		return false
	}
	slash := strings.IndexByte(tail, '/')
	return slash >= 0 && strings.IndexByte(tail[:slash], urlAuthorityUserSep) >= 0
}

func redactSlashAuthority(scheme, rest, raw string) string {
	beforeSlash, slashTail := rest, ""
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		beforeSlash, slashTail = rest[:slash], rest[slash:]
	}
	at := strings.LastIndexByte(beforeSlash, urlAuthorityUserSep)
	if at < 0 {
		return raw
	}
	user, _, hasPass := strings.Cut(beforeSlash[:at], ":")
	if !hasPass {
		return raw
	}
	return scheme + urlSchemeSep + user + redactedPassMask + beforeSlash[at+1:] + slashTail
}

// Locate opens the nearest repository enclosing the requested svn:// path.
func (l Locator) Locate(ctx context.Context, rawURL string) (*Location, error) {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	url := RedactURLPassword(svnpath.URICanonicalize(rawURL))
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
	repo, err := repos.OpenWithOptions(ctx, local, repos.OpenOptions{
		Cache:          l.Cache,
		RepCacheDriver: l.RepCacheDriver,
	})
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
	return &Location{Repository: repo, ReposRoot: local, FSPath: fsPath, ReposURL: reposURL, AuthzReposName: name}, nil
}

// requestPath decodes the path that url names below Root. The result is not mappable to a local
// directory when it starts with a virtual host that Windows would read as a volume.
func (l Locator) requestPath(url string) (string, bool, error) {
	scheme, path, _ := strings.Cut(url, "://")
	if !svnpath.IsURL(url) || (scheme != "svn" && !strings.HasPrefix(scheme, "svn+")) {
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
		path = "vhost/" + path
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
	format, err := os.Lstat(filepath.Join(dir, "format"))
	if err != nil {
		return probeFailed(err)
	}
	if !format.Mode().IsRegular() && format.Mode()&os.ModeSymlink == 0 {
		return false
	}
	db, err := os.Stat(filepath.Join(dir, "db"))
	if err != nil {
		return probeFailed(err)
	}
	return db.IsDir()
}

// On unexpected probe errors, let repos.Open report the failure rather than
// silently falling back to an enclosing repository (check_repos_path).
func probeFailed(err error) bool {
	// svn_types.h:277-287, io.c:2154-2164: valid FS names may be invalid on disk.
	if os.PathSeparator == '\\' {
		const (
			errorInvalidName = syscall.Errno(123)
			errorDirectory   = syscall.Errno(267)
		)
		if errors.Is(err, errorInvalidName) || errors.Is(err, errorDirectory) {
			return false
		}
	}
	return !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR)
}
