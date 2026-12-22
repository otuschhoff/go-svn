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

	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/internal/flightlru"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server/authz"
	"github.com/otuschhoff/go-svn/server/userdb"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// Access is the repository-wide access level before path authorization.
type Access uint8

// Repository access levels are ordered from no access through read/write.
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

func access(value string) Access {
	switch value {
	case "write":
		return WriteAccess
	case "read":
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

const (
	maxConfigFileBytes   = 16 << 20
	maxConfigPoolEntries = 64
	minPooledConfigBytes = 8 << 10
	maxPooledConfigBytes = 256 << 10
)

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

func readIntoPooledBuf(r io.Reader, sizeHint int64, maxBytes int) (*[]byte, error) {
	bufPtr := acquireConfigBuf()
	b := (*bufPtr)[:0]
	if sizeHint > 0 && sizeHint <= int64(maxBytes) {
		if want := int(sizeHint) + 1; cap(b) < want {
			b = make([]byte, 0, want)
		}
	}
	limit := maxBytes + 1
	for len(b) < limit {
		if len(b) == cap(b) {
			nextCap := min(max(2*cap(b), minPooledConfigBytes), limit)
			grown := make([]byte, len(b), nextCap)
			copy(grown, b)
			b = grown
		}
		n, err := r.Read(b[len(b):min(cap(b), limit)])
		b = b[:len(b)+n]
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			*bufPtr = b
			releaseConfigBuf(bufPtr)
			return nil, fmt.Errorf("read config stream: %w", err)
		}
	}
	*bufPtr = b
	return bufPtr, nil
}

func diskConfig(path string) (configData, error) {
	f, err := os.Open(path) //nolint:gosec // operator-configured server config path
	if err != nil {
		return configData{}, fmt.Errorf("open config %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return configData{}, fmt.Errorf("stat config %s: %w", path, err)
	}
	bufPtr, err := readIntoPooledBuf(f, info.Size(), maxConfigFileBytes)
	if err != nil {
		return configData{}, fmt.Errorf("read config %s: %w", path, err)
	}
	data := *bufPtr
	if len(data) > maxConfigFileBytes {
		releaseConfigBuf(bufPtr)
		return configData{}, fmt.Errorf("%w: config file exceeds %d bytes", svn.ErrMalformedFile, maxConfigFileBytes)
	}
	return configData{buf: bufPtr, data: data, stamp: configStamp{info.ModTime().UnixNano(), sha256.Sum256(data)}}, nil
}

// Cache immutable parse results only; each connection gets its own access flags.
// Concurrent misses for the same stamp are coalesced so only one goroutine parses.
type configPool[T any] struct {
	shard flightlru.Shard[[2]configStamp, *T]
}

var errConfigParseAborted = flightlru.ErrAborted

func (p *configPool[T]) get(file, groups configData, parse func() (*T, error)) (*T, error) {
	key := [2]configStamp{file.stamp, groups.stamp}
	val, err := p.shard.Do(key, maxConfigPoolEntries, func() (*T, int, error) {
		parsed, parseErr := parse()
		if parseErr != nil || parsed == nil {
			return parsed, 0, parseErr
		}
		return parsed, 1, nil
	})
	if err != nil {
		return nil, fmt.Errorf("config pool load: %w", err)
	}
	return val, nil
}

//nolint:gochecknoglobals // process-wide parsed configuration, password, and authz LRU pools
var (
	configs   configPool[config.Document]
	passwords configPool[userdb.DB]
	rulesets  configPool[authz.Authz]
)

// LoadRepoConfig loads configFile (--config-file) or the repository's optional
// conf/svnserve.conf. Relative database paths use the config file's directory.
// Errors include operator diagnostics. Protocol front-ends must send clients
// only the generic error, never the wrapped detail.
//
// Ported from subversion/svnserve/serve.c (1.15.0): find_repos, load_pwdb_config,
// load_authz_config, handle_config_error, set_access.
func LoadRepoConfig(ctx context.Context, loc *Location, configFile string) (*RepoConfig, error) {
	if err := ctx.Err(); err != nil {
		return nil, errctx.Wrap("load repository config", err)
	}
	conf := filepath.Join(loc.ReposRoot, "conf")
	local := configFile == ""
	if local {
		configFile = filepath.Join(conf, "svnserve.conf")
	}
	doc, err := loadServerConfig(configFile, local)
	if err != nil {
		return nil, err
	}
	base := filepath.Dir(configFile)
	c := &RepoConfig{}
	c.Users, err = loadPasswordDB(doc, base)
	if err != nil {
		return nil, err
	}
	if name, ok := doc.Lookup("general", "authz-db"); ok {
		c.Authz, err = loadAuthzDB(ctx, loc, doc, base, name)
		if err != nil {
			return nil, err
		}
		force := doc.Get("general", "force-username-case", "")
		if force == "upper" || force == "lower" {
			c.ForceUsernameCase = force
		}
	}
	switch strings.ToLower(doc.Get("sasl", "use-sasl", "false")) {
	case "true", "yes", "on", "1":
		saslErr := svn.NewError(svn.ErrBadConfigValue, "SASL requested but not compiled in; set 'use-sasl' to 'false' or recompile svnserve with SASL support")
		return nil, errctx.Wrap("check svnserve SASL setting", saslErr)
	case "false", "no", "off", "0":
	default:
		return nil, svn.ErrBadConfigValue
	}
	uuid, err := loc.Repository.UUID(ctx)
	if err != nil {
		return nil, errctx.Wrap("get repository UUID for realm", err)
	}
	c.Realm = doc.Get("general", "realm", uuid)
	c.AnonAccess = access(doc.Get("general", "anon-access", "read"))
	c.AuthAccess = access(doc.Get("general", "auth-access", "write"))
	if name, ok := doc.Lookup("general", "hooks-env"); ok {
		// svn_repos_hooks_setenv always uses the repository's conf directory.
		c.HooksEnv = configPath(conf, name)
	}
	return c, nil
}

func loadServerConfig(configFile string, local bool) (*config.Document, error) {
	data, err := diskConfig(configFile)
	if err != nil && (!local || !errors.Is(err, os.ErrNotExist)) {
		return nil, err
	}
	defer data.release()
	doc, err := configs.get(data, configData{}, func() (*config.Document, error) { return config.Parse(bytes.NewReader(data.data)) })
	if err != nil {
		// config.Parse can quote a whole line containing credentials.
		if reason, _, quoted := strings.Cut(err.Error(), ` "`); quoted {
			err = errors.New(reason)
		}
		return nil, fmt.Errorf("%w: %s: %w", svn.ErrMalformedFile, configFile, err)
	}
	return doc, nil
}

func loadPasswordDB(doc *config.Document, base string) (*userdb.DB, error) {
	name, ok := doc.Lookup("general", "password-db")
	if !ok {
		return nil, nil
	}
	path := configPath(base, name)
	file, err := diskConfig(path)
	var users *userdb.DB
	if err == nil {
		defer file.release()
		users, err = passwords.get(file, configData{}, func() (*userdb.DB, error) { return userdb.Parse(bytes.NewReader(file.data)) })
	}
	// Like load_pwdb_config, omit password authentication in these two cases.
	if err != nil && !errors.Is(err, os.ErrPermission) && !errors.Is(err, svn.ErrBadFilename) {
		return nil, fmt.Errorf("%w: %s: %w", svn.ErrAuthnFailed, path, err)
	}
	return users, nil
}

func loadAuthzDB(ctx context.Context, loc *Location, doc *config.Document, base, name string) (*authz.Authz, error) {
	path := accessPath(base, name)
	rules, err := readAccessFile(ctx, loc, path)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", svn.ErrAuthzInvalidConfig, path, err)
	}
	var groups configData
	if groupName, ok := doc.Lookup("general", "groups-db"); ok {
		groupPath := accessPath(base, groupName)
		groups, err = readAccessFile(ctx, loc, groupPath)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", svn.ErrAuthzInvalidConfig, groupPath, err)
		}
		path += " (groups: " + groupPath + ")"
	}
	policy, err := rulesets.get(rules, groups, func() (*authz.Authz, error) {
		var g io.Reader
		if groups.stamp != (configStamp{}) {
			g = bytes.NewReader(groups.data)
		}
		return authz.Parse(bytes.NewReader(rules.data), g)
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", svn.ErrAuthzInvalidConfig, path, err)
	}
	return policy, nil
}

func accessPath(base, name string) string {
	if strings.HasPrefix(name, "^/") || svnpath.IsURL(name) {
		return name
	}
	return configPath(base, name)
}

// canonicalize_access_file and get_repos_config: file URLs identify versioned
// files at HEAD, possibly in a different repository, never plain disk files.
func readAccessFile(ctx context.Context, loc *Location, name string) (configData, error) {
	if strings.HasPrefix(name, "^/") {
		name = loc.Repository.URL() + name[1:]
	} else if !svnpath.IsURL(name) {
		return diskConfig(name)
	}
	path, err := svnpath.URIToDirent(name)
	if err != nil {
		return configData{}, fmt.Errorf("%w: %w", svn.ErrBadURL, err)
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
			return configData{}, errctx.Wrap("open access file repository", err)
		}
		defer func() { _ = repo.Close() }()
	}
	rel, ok := svnpath.DirentIsChild(root, path)
	if !ok || !validPath(rel) {
		return configData{}, svn.ErrBadFilename
	}
	head, _, err := repo.Root(ctx, svn.InvalidRevnum)
	if err != nil {
		return configData{}, errctx.Wrap("open HEAD for access file", err)
	}
	data, err := repos.ReadFile(ctx, head, "/"+rel)
	return configData{
		data:  data,
		stamp: configStamp{digest: sha256.Sum256(data)},
	}, errctx.Wrap("read versioned access file", err)
}

// LoadAuthzFile loads and parses an authz file from disk or a repository-relative
// "^/" path at revision, reusing the shared SHA-256-keyed parse cache.
func LoadAuthzFile(ctx context.Context, repo *repos.Repository, revision svn.Revnum, file string) (*authz.Authz, error) {
	rules, err := readAuthzSource(ctx, repo, revision, file)
	if err != nil {
		return nil, err
	}
	defer rules.release()
	return rulesets.get(rules, configData{}, func() (*authz.Authz, error) {
		return authz.Parse(bytes.NewReader(rules.data), nil)
	})
}

func readAuthzSource(ctx context.Context, repo *repos.Repository, revision svn.Revnum, file string) (configData, error) {
	name, ok := strings.CutPrefix(file, "^/")
	if !ok {
		return diskConfig(file)
	}
	root, _, err := repo.Root(ctx, revision)
	if err != nil {
		return configData{}, fmt.Errorf("open authz revision %d: %w", revision, err)
	}
	var data bytes.Buffer
	if err = root.FileContents(ctx, "/"+name, &data); err != nil {
		return configData{}, fmt.Errorf("read authz %s: %w", file, err)
	}
	raw := data.Bytes()
	return configData{data: raw, stamp: configStamp{digest: sha256.Sum256(raw)}}, nil
}
