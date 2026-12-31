package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/flightlru"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server/authz"
	"github.com/otuschhoff/go-svn/server/userdb"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// Access is the repository-wide access level before path authorization.
type Access uint8

// Access levels in increasing order. The zero value denies access.
const (
	NoAccess Access = iota
	ReadAccess
	WriteAccess
)

// RepoConfig holds the svnserve.conf settings for one repository. Treat the
// returned snapshot as read-only. Absent databases are nil.
type RepoConfig struct {
	AnonAccess, AuthAccess Access
	Realm                  string
	Users                  *userdb.DB
	Authz                  *authz.Authz
	ForceUsernameCase      string
	UseSASL                bool
	HooksEnv               string
}

const (
	maxConfigFileBytes     = 16 << 20
	maxConfigPoolEntries   = 64
	maxInRepoAuthzEntries  = 256
	maxConfigLeaderRetries = 2
	minPooledConfigBytes   = 8 << 10
	maxPooledConfigBytes   = 256 << 10
	maxEmptyConfigReads    = 100

	confDirName          = "conf"
	defaultSVNServeConf  = "svnserve.conf"
	repoRelativePrefix   = "^/"
	sectionGeneral       = "general"
	sectionSASL          = "sasl"
	optRealm             = "realm"
	optAnonAccess        = "anon-access"
	optAuthAccess        = "auth-access"
	optHooksEnv          = "hooks-env"
	optPasswordDB        = "password-db"
	optAuthzDB           = "authz-db"
	optGroupsDB          = "groups-db"
	optForceUsernameCase = "force-username-case"
	optUseSASL           = "use-sasl"
	accessModeWrite      = "write"
	accessModeRead       = "read"
	usernameCaseUpper    = "upper"
	usernameCaseLower    = "lower"
)

func access(value string) Access {
	switch value {
	case accessModeWrite:
		return WriteAccess
	case accessModeRead:
		return ReadAccess
	default:
		return NoAccess
	}
}

func configPath(base, name string) string {
	return svnpath.DirentLocalStyle(svnpath.DirentJoin(base, name))
}

// serve.c:238,3965 uses config_pool.c:108-129. Match config_file.c:192,226:
// validate content even when mtime and size are unchanged (including at HEAD).
type configStamp struct {
	modified int64
	digest   [sha256.Size]byte
}
type configData struct {
	buf   *[]byte
	data  []byte
	stamp configStamp
}

func (d *configData) release() {
	if d.buf != nil {
		releaseConfigBuf(d.buf)
		d.buf = nil
		d.data = nil
	}
}

//nolint:gochecknoglobals // process-wide sync.Pool for reading server config/authz files without heap churn
var configReadPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 0, minPooledConfigBytes)
		return &buf
	},
}

func acquireConfigBuf() *[]byte {
	if bufPtr, ok := configReadPool.Get().(*[]byte); ok && bufPtr != nil {
		*bufPtr = (*bufPtr)[:0]
		return bufPtr
	}
	buf := make([]byte, 0, minPooledConfigBytes)
	return &buf
}

func releaseConfigBuf(bufPtr *[]byte) {
	if bufPtr == nil || cap(*bufPtr) == 0 || cap(*bufPtr) > maxPooledConfigBytes {
		return
	}
	*bufPtr = (*bufPtr)[:0]
	configReadPool.Put(bufPtr)
}

func growConfigBuf(b []byte, limit int) []byte {
	if len(b) < cap(b) {
		return b
	}
	nextCap := min(max(2*cap(b), minPooledConfigBytes), limit)
	grown := make([]byte, len(b), nextCap)
	copy(grown, b)
	return grown
}

func readIntoPooledBuf(ctx context.Context, r io.Reader, sizeHint int64, maxBytes int) (*[]byte, error) {
	bufPtr := acquireConfigBuf()
	b := (*bufPtr)[:0]
	if sizeHint > 0 && sizeHint <= int64(maxBytes) {
		if want := int(sizeHint) + 1; cap(b) < want {
			b = make([]byte, 0, want)
		}
	}
	limit := maxBytes + 1
	emptyReads := 0
	for len(b) < limit {
		if err := ctx.Err(); err != nil {
			*bufPtr = b
			releaseConfigBuf(bufPtr)
			return nil, err
		}
		b = growConfigBuf(b, limit)
		n, err := r.Read(b[len(b):min(cap(b), limit)])
		b = b[:len(b)+n]
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			*bufPtr = b
			releaseConfigBuf(bufPtr)
			return nil, wrapConfigStreamErr(err)
		}
		if n == 0 {
			emptyReads++
			if emptyReads >= maxEmptyConfigReads {
				*bufPtr = b
				releaseConfigBuf(bufPtr)
				return nil, io.ErrNoProgress
			}
			continue
		}
		emptyReads = 0
	}
	*bufPtr = b
	return bufPtr, nil
}

func wrapConfigStreamErr(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("read config stream: %w", err)
}

func diskConfig(ctx context.Context, path string) (configData, error) {
	if err := ctx.Err(); err != nil {
		return configData{}, err
	}
	f, err := os.Open(path) //nolint:gosec // operator-configured server config path
	if err != nil {
		return configData{}, fmt.Errorf("open config %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return configData{}, fmt.Errorf("stat config %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return configData{}, svn.NewError(svn.ErrMalformedFile, fmt.Sprintf("config path %s is not a regular file", path))
	}
	bufPtr, err := readIntoPooledBuf(ctx, f, info.Size(), maxConfigFileBytes)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return configData{}, err
		}
		return configData{}, fmt.Errorf("read config %s: %w", path, err)
	}
	data := *bufPtr
	if len(data) > maxConfigFileBytes {
		releaseConfigBuf(bufPtr)
		return configData{}, svn.NewError(svn.ErrMalformedFile, fmt.Sprintf("config file exceeds %d bytes", maxConfigFileBytes))
	}
	return configData{buf: bufPtr, data: data, stamp: configStamp{info.ModTime().UnixNano(), sha256.Sum256(data)}}, nil
}

type pooledConfigWriter struct {
	ctxErr   func() error
	buf      *[]byte
	maxBytes int
}

var errConfigStreamTooLarge = errors.New("config stream exceeds maximum size")

func (w *pooledConfigWriter) Write(p []byte) (int, error) {
	if w.ctxErr != nil {
		if err := w.ctxErr(); err != nil {
			return 0, err
		}
	}
	b := *w.buf
	if len(p) > w.maxBytes-len(b) {
		return 0, errConfigStreamTooLarge
	}
	if len(p) > cap(b)-len(b) {
		nextCap := min(max(2*cap(b), len(b)+len(p), minPooledConfigBytes), w.maxBytes)
		grown := make([]byte, len(b), nextCap)
		copy(grown, b)
		b = grown
	}
	b = append(b, p...)
	*w.buf = b
	return len(p), nil
}

func repoConfigData(ctx context.Context, root fs.Root, fsPath string) (configData, error) {
	size, err := root.FileLength(ctx, fsPath)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return configData{}, err
		}
		return configData{}, fmt.Errorf("stat repository config %s: %w", fsPath, err)
	}
	if size < 0 || size > maxConfigFileBytes {
		return configData{}, svn.NewError(svn.ErrMalformedFile, fmt.Sprintf("config file size %d out of range", size))
	}
	bufPtr := acquireConfigBuf()
	if size > 0 && int(size) > cap(*bufPtr) {
		grown := make([]byte, 0, int(size))
		*bufPtr = grown
	}
	if err := root.FileContents(ctx, fsPath, &pooledConfigWriter{ctxErr: ctx.Err, buf: bufPtr, maxBytes: maxConfigFileBytes}); err != nil {
		releaseConfigBuf(bufPtr)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return configData{}, err
		}
		if errors.Is(err, errConfigStreamTooLarge) {
			return configData{}, svn.NewError(svn.ErrMalformedFile, fmt.Sprintf("config file exceeds %d bytes", maxConfigFileBytes))
		}
		return configData{}, fmt.Errorf("read repository config %s: %w", fsPath, err)
	}
	data := *bufPtr
	return configData{buf: bufPtr, data: data, stamp: configStamp{digest: sha256.Sum256(data)}}, nil
}

// Cache immutable parse results only; each connection gets its own access flags.
// Concurrent misses for the same stamp are coalesced so only one goroutine parses.
type configPool[T any] struct {
	shard flightlru.Shard[[2]configStamp, *T]
}

var errConfigParseAborted = flightlru.ErrAborted

func (p *configPool[T]) get(ctx context.Context, file, groups configData, parse func() (*T, error)) (*T, error) {
	key := [2]configStamp{file.stamp, groups.stamp}
	var val *T
	var err error
	for range maxConfigLeaderRetries + 1 {
		val, err = p.shard.DoContext(ctx, key, maxConfigPoolEntries, func() (*T, int, error) {
			parsed, parseErr := parse()
			if parseErr != nil || parsed == nil {
				return parsed, 0, parseErr
			}
			return parsed, 1, nil
		})
		if err == nil || ctx.Err() != nil || (!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)) {
			return val, err
		}
	}
	val, err = parse()
	if err == nil && val != nil {
		p.shard.Put(key, val, 1, maxConfigPoolEntries)
	}
	return val, err
}

type inRepoAuthzKey struct {
	repoPath   string
	uuid       string
	instanceID string
	rev        svn.Revnum
	relPath    string
}

//nolint:gochecknoglobals // process-wide parsed configuration, password, and authz LRU pools
var (
	configs        configPool[config.Document]
	passwords      configPool[userdb.DB]
	rulesets       configPool[authz.Authz]
	inRepoRulesets flightlru.Shard[inRepoAuthzKey, *authz.Authz]
)

// LoadRepoConfig loads configFile (--config-file) or the repository's optional
// conf/svnserve.conf. Relative database paths use the config file's directory.
// Errors include operator diagnostics. Protocol front-ends must send clients
// only the generic error, never the wrapped detail.
//
// Ported from subversion/svnserve/serve.c (1.15.0): find_repos, load_pwdb_config,
// load_authz_config, handle_config_error, set_access.
func LoadRepoConfig(ctx context.Context, loc *Location, configFile string) (*RepoConfig, error) {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if loc == nil || loc.Repository == nil {
		return nil, svn.ErrIncorrectParams
	}
	conf := filepath.Join(loc.ReposRoot, confDirName)
	local := configFile == ""
	if local {
		configFile = filepath.Join(conf, defaultSVNServeConf)
	}
	data, err := diskConfig(ctx, configFile)
	if err != nil && (!local || !errors.Is(err, os.ErrNotExist)) {
		return nil, err
	}
	defer data.release()
	doc, err := configs.get(ctx, data, configData{}, func() (*config.Document, error) { return config.Parse(bytes.NewReader(data.data)) })
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		// config.Parse can quote a whole line containing credentials.
		if reason, _, quoted := strings.Cut(err.Error(), ` "`); quoted {
			err = errors.New(reason)
		}
		return nil, svn.Wrap(svn.ErrMalformedFile, configFile+": "+err.Error(), err)
	}
	base := filepath.Dir(configFile)
	c := &RepoConfig{}
	if err = c.loadUsers(ctx, doc, base); err != nil {
		return nil, err
	}
	if err = c.loadAuthz(ctx, loc, doc, base); err != nil {
		return nil, err
	}
	if err = checkSASL(doc); err != nil {
		return nil, err
	}
	uuid, err := loc.Repository.UUID(ctx)
	if err != nil {
		return nil, err
	}
	c.Realm = doc.Get(sectionGeneral, optRealm, uuid)
	c.AnonAccess = access(doc.Get(sectionGeneral, optAnonAccess, accessModeRead))
	c.AuthAccess = access(doc.Get(sectionGeneral, optAuthAccess, accessModeWrite))
	if name, ok := doc.Lookup(sectionGeneral, optHooksEnv); ok {
		// svn_repos_hooks_setenv always uses the repository's conf directory.
		c.HooksEnv = configPath(conf, name)
	}
	return c, nil
}

func (c *RepoConfig) loadUsers(ctx context.Context, doc *config.Document, base string) error {
	name, ok := doc.Lookup(sectionGeneral, optPasswordDB)
	if !ok {
		return nil
	}
	path := configPath(base, name)
	file, err := diskConfig(ctx, path)
	if err == nil {
		c.Users, err = passwords.get(ctx, file, configData{}, func() (*userdb.DB, error) { return userdb.Parse(bytes.NewReader(file.data)) })
		file.release()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	// Like load_pwdb_config, omit password authentication in these two cases.
	if err != nil && !errors.Is(err, os.ErrPermission) && !errors.Is(err, svn.ErrBadFilename) {
		return svn.Wrap(svn.ErrAuthnFailed, path+": "+err.Error(), err)
	}
	return nil
}

func (c *RepoConfig) loadAuthz(ctx context.Context, loc *Location, doc *config.Document, base string) error {
	name, ok := doc.Lookup(sectionGeneral, optAuthzDB)
	if !ok {
		return nil
	}
	path := accessPath(base, name)
	rules, err := readAccessFile(ctx, loc, path)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return svn.Wrap(svn.ErrAuthzInvalidConfig, path+": "+err.Error(), err)
	}
	defer rules.release()
	var groups configData
	groupsName, hasGroups := doc.Lookup(sectionGeneral, optGroupsDB)
	if hasGroups {
		groupPath := accessPath(base, groupsName)
		groups, err = readAccessFile(ctx, loc, groupPath)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			return svn.Wrap(svn.ErrAuthzInvalidConfig, groupPath+": "+err.Error(), err)
		}
		defer groups.release()
		path += " (groups: " + groupPath + ")"
	}
	c.Authz, err = rulesets.get(ctx, rules, groups, func() (*authz.Authz, error) {
		var g io.Reader
		if hasGroups {
			g = bytes.NewReader(groups.data)
		}
		return authz.Parse(bytes.NewReader(rules.data), g)
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return svn.Wrap(svn.ErrAuthzInvalidConfig, path+": "+err.Error(), err)
	}
	force := doc.Get(sectionGeneral, optForceUsernameCase, "")
	if force == usernameCaseUpper || force == usernameCaseLower {
		c.ForceUsernameCase = force
	}
	return nil
}

func checkSASL(doc *config.Document) error {
	switch strings.ToLower(doc.Get(sectionSASL, optUseSASL, "false")) {
	case "true", "yes", "on", "1":
		return svn.NewError(svn.ErrBadConfigValue, "SASL requested but not compiled in; set 'use-sasl' to 'false' or recompile svnserve with SASL support")
	case "false", "no", "off", "0":
		return nil
	default:
		return svn.ErrBadConfigValue
	}
}

func accessPath(base, name string) string {
	if strings.HasPrefix(name, repoRelativePrefix) || svnpath.IsURL(name) {
		return name
	}
	return configPath(base, name)
}

// canonicalize_access_file and get_repos_config: file URLs identify versioned
// files at HEAD, possibly in a different repository, never plain disk files.
func readAccessFile(ctx context.Context, loc *Location, name string) (configData, error) {
	if strings.HasPrefix(name, repoRelativePrefix) {
		name = loc.Repository.URL() + name[1:]
	} else if !svnpath.IsURL(name) {
		return diskConfig(ctx, name)
	}
	path, err := svnpath.URIToDirent(name)
	if err != nil {
		return configData{}, svn.Wrap(svn.ErrBadURL, "", err)
	}
	if !svnpath.DirentIsAbsolute(path) {
		return configData{}, svn.ErrBadURL
	}
	repo := loc.Repository
	root := filepath.ToSlash(loc.ReposRoot)
	if !svnpath.DirentIsAncestor(root, path) {
		root, err = findRoot(ctx, path)
		if err != nil {
			return configData{}, err
		}
		if root == "" {
			return configData{}, svn.ErrRASvnReposNotFound
		}
		repo, err = repos.Open(ctx, filepath.FromSlash(root))
		if err != nil {
			return configData{}, err
		}
		defer func() { _ = repo.Close() }()
	}
	rel, ok := svnpath.DirentIsChild(root, path)
	if !ok || !validPath(rel) {
		return configData{}, svn.ErrBadFilename
	}
	head, _, err := repo.Root(ctx, svn.InvalidRevnum)
	if err != nil {
		return configData{}, err
	}
	return repoConfigData(ctx, head, "/"+rel)
}

// LoadAuthzFile loads and parses an authz file from disk or a repository-relative
// "^/" path at revision, reusing a two-level cache:
//  1. For "^/" paths, a (repoPath, UUID, rev, relPath) flightlru shard skips
//     FSFS root opens, decompression, and SHA-256 hashing on unchanged revisions
//     (matching libsvn_repos/authz.c).
//  2. On revision advances or disk files, the SHA-256-keyed rulesets cache
//     avoids re-parsing unchanged authz content.
func LoadAuthzFile(ctx context.Context, repo *repos.Repository, revision svn.Revnum, file string) (*authz.Authz, error) {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if name, ok := strings.CutPrefix(file, repoRelativePrefix); ok {
		return loadInRepoAuthzFile(ctx, repo, revision, name)
	}
	rules, err := diskConfig(ctx, file)
	if err != nil {
		return nil, err
	}
	defer rules.release()
	return rulesets.get(ctx, rules, configData{}, func() (*authz.Authz, error) {
		return authz.Parse(bytes.NewReader(rules.data), nil)
	})
}

func parseInRepoAuthz(ctx context.Context, repo *repos.Repository, rev svn.Revnum, name string) (*authz.Authz, error) {
	rules, rErr := readInRepoAuthzData(ctx, repo, rev, name)
	if rErr != nil {
		return nil, rErr
	}
	defer rules.release()
	return rulesets.get(ctx, rules, configData{}, func() (*authz.Authz, error) {
		return authz.Parse(bytes.NewReader(rules.data), nil)
	})
}

func loadInRepoAuthzFile(ctx context.Context, repo *repos.Repository, revision svn.Revnum, name string) (*authz.Authz, error) {
	if repo == nil {
		return nil, svn.ErrIncorrectParams
	}
	if !validRepoRelpath(name) {
		return nil, svn.ErrBadFilename
	}
	rev := revision
	if !rev.IsValid() {
		var err error
		rev, err = repo.Youngest(ctx)
		if err != nil {
			return nil, err
		}
	}
	instanceID := repo.InstanceID()
	if instanceID == "" {
		// Pre-format-7 repositories lack a per-instance identifier; bypass the
		// process-wide revision key so same-path, same-UUID dump/load
		// replacements can never observe stale rules, while still reusing the
		// content-SHA-256 rulesets cache.
		return parseInRepoAuthz(ctx, repo, rev, name)
	}
	uuid, err := repo.UUID(ctx)
	if err != nil {
		return nil, err
	}
	key := inRepoAuthzKey{
		repoPath:   repo.Path(),
		uuid:       uuid,
		instanceID: instanceID,
		rev:        rev,
		relPath:    name,
	}
	if cached, ok := inRepoRulesets.Get(key); ok {
		return cached, nil
	}
	for range maxConfigLeaderRetries + 1 {
		val, doErr := inRepoRulesets.DoContext(ctx, key, maxInRepoAuthzEntries, func() (*authz.Authz, int, error) {
			parsed, pErr := parseInRepoAuthz(ctx, repo, rev, name)
			if pErr != nil || parsed == nil {
				return parsed, 0, pErr
			}
			return parsed, 1, nil
		})
		if doErr == nil || ctx.Err() != nil || (!errors.Is(doErr, context.Canceled) && !errors.Is(doErr, context.DeadlineExceeded)) {
			return val, doErr
		}
	}
	val, err := parseInRepoAuthz(ctx, repo, rev, name)
	if err == nil && val != nil {
		inRepoRulesets.Put(key, val, 1, maxInRepoAuthzEntries)
	}
	return val, err
}

// validRepoRelpath validates an FSFS repository-relative path (after "^/").
// FSFS uses '/' separators exclusively and treats backslashes and drive-like
// prefixes (e.g. "C:policy", `policy\..\rules`) as literal filename characters.
// Leading, trailing, and empty '/' segments yield part == "" in SplitSeq and
// are rejected alongside "." and "..".
func validRepoRelpath(name string) bool {
	if name == "" || !utf8.ValidString(name) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func readInRepoAuthzData(ctx context.Context, repo *repos.Repository, revision svn.Revnum, name string) (configData, error) {
	root, _, err := repo.Root(ctx, revision)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return configData{}, err
		}
		return configData{}, fmt.Errorf("open authz revision %d: %w", revision, err)
	}
	return repoConfigData(ctx, root, "/"+name)
}
