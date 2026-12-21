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
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server/authz"
	"github.com/otuschhoff/go-svn/server/userdb"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// Access is the repository-wide access level before path authorization.
type Access uint8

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
	data  []byte
	stamp configStamp
}

const (
	maxConfigFileBytes   = 16 << 20
	maxConfigPoolEntries = 64
)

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
	data, err := io.ReadAll(io.LimitReader(f, maxConfigFileBytes+1))
	if err != nil {
		return configData{}, fmt.Errorf("read config %s: %w", path, err)
	}
	if len(data) > maxConfigFileBytes {
		return configData{}, fmt.Errorf("%w: config file exceeds %d bytes", svn.ErrMalformedFile, maxConfigFileBytes)
	}
	return configData{data, configStamp{info.ModTime().UnixNano(), sha256.Sum256(data)}}, nil
}

type configCall[T any] struct {
	done chan struct{}
	val  *T
	err  error
}

type configEntry[T any] struct {
	prev, next *configEntry[T]
	key        [2]configStamp
	val        *T
}

// Cache immutable parse results only; each connection gets its own access flags.
// Concurrent misses for the same stamp are coalesced so only one goroutine parses.
type configPool[T any] struct {
	mu         sync.Mutex
	head, tail *configEntry[T]
	entries    map[[2]configStamp]*configEntry[T]
	inflight   map[[2]configStamp]*configCall[T]
}

var errConfigParseAborted = errors.New("config parse aborted")

func (p *configPool[T]) pushFront(e *configEntry[T]) {
	e.prev = nil
	e.next = p.head
	if p.head != nil {
		p.head.prev = e
	} else {
		p.tail = e
	}
	p.head = e
}

func (p *configPool[T]) unlink(e *configEntry[T]) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		p.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		p.tail = e.prev
	}
	e.prev, e.next = nil, nil
}

func (p *configPool[T]) get(file, groups configData, parse func() (*T, error)) (*T, error) {
	key := [2]configStamp{file.stamp, groups.stamp}
	p.mu.Lock()
	if e := p.entries[key]; e != nil {
		if e != p.head {
			p.unlink(e)
			p.pushFront(e)
		}
		val := e.val
		p.mu.Unlock()
		return val, nil
	}
	if call := p.inflight[key]; call != nil {
		p.mu.Unlock()
		<-call.done
		return call.val, call.err
	}
	if p.inflight == nil {
		p.inflight = make(map[[2]configStamp]*configCall[T])
	}
	call := &configCall[T]{done: make(chan struct{})}
	p.inflight[key] = call
	p.mu.Unlock()

	completed := false
	defer func() {
		p.mu.Lock()
		delete(p.inflight, key)
		if !completed {
			call.val = nil
			call.err = errConfigParseAborted
		} else if call.err == nil && call.val != nil {
			p.storeLocked(key, call.val)
		}
		p.mu.Unlock()
		close(call.done)
	}()

	call.val, call.err = parse()
	completed = true
	return call.val, call.err
}

func (p *configPool[T]) storeLocked(key [2]configStamp, val *T) {
	if p.entries == nil {
		p.entries = make(map[[2]configStamp]*configEntry[T])
	}
	if existing := p.entries[key]; existing != nil {
		p.unlink(existing)
	}
	for len(p.entries) >= maxConfigPoolEntries && p.tail != nil {
		old := p.tail
		p.unlink(old)
		delete(p.entries, old.key)
	}
	entry := &configEntry[T]{key: key, val: val}
	p.pushFront(entry)
	p.entries[key] = entry
}

var configs configPool[config.Document]
var passwords configPool[userdb.DB]
var rulesets configPool[authz.Authz]

// LoadRepoConfig loads configFile (--config-file) or the repository's optional
// conf/svnserve.conf. Relative database paths use the config file's directory.
// Errors include operator diagnostics. Protocol front-ends must send clients
// only the generic error, never the wrapped detail.
//
// Ported from subversion/svnserve/serve.c (1.15.0): find_repos, load_pwdb_config,
// load_authz_config, handle_config_error, set_access.
func LoadRepoConfig(ctx context.Context, loc *Location, configFile string) (*RepoConfig, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conf := filepath.Join(loc.ReposRoot, "conf")
	local := configFile == ""
	if local {
		configFile = filepath.Join(conf, "svnserve.conf")
	}
	data, err := diskConfig(configFile)
	if err != nil && !(local && errors.Is(err, os.ErrNotExist)) {
		return nil, err
	}
	doc, err := configs.get(data, configData{}, func() (*config.Document, error) { return config.Parse(bytes.NewReader(data.data)) })
	if err != nil {
		// config.Parse can quote a whole line containing credentials.
		if reason, _, quoted := strings.Cut(err.Error(), ` "`); quoted {
			err = errors.New(reason)
		}
		return nil, fmt.Errorf("%w: %s: %w", svn.ErrMalformedFile, configFile, err)
	}
	base := filepath.Dir(configFile)
	c := &RepoConfig{}
	if name, ok := doc.Lookup("general", "password-db"); ok {
		path := configPath(base, name)
		file, err := diskConfig(path)
		if err == nil {
			c.Users, err = passwords.get(file, configData{}, func() (*userdb.DB, error) { return userdb.Parse(bytes.NewReader(file.data)) })
		}
		// Like load_pwdb_config, omit password authentication in these two cases.
		if err != nil && !errors.Is(err, os.ErrPermission) && !errors.Is(err, svn.ErrBadFilename) {
			return nil, fmt.Errorf("%w: %s: %w", svn.ErrAuthnFailed, path, err)
		}
	}
	if name, ok := doc.Lookup("general", "authz-db"); ok {
		path := accessPath(base, name)
		rules, err := readAccessFile(ctx, loc, path)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", svn.ErrAuthzInvalidConfig, path, err)
		}
		var groups configData
		if name, ok := doc.Lookup("general", "groups-db"); ok {
			groupPath := accessPath(base, name)
			groups, err = readAccessFile(ctx, loc, groupPath)
			if err != nil {
				return nil, fmt.Errorf("%w: %s: %w", svn.ErrAuthzInvalidConfig, groupPath, err)
			}
			path += " (groups: " + groupPath + ")"
		}
		c.Authz, err = rulesets.get(rules, groups, func() (*authz.Authz, error) {
			var g io.Reader
			if groups.stamp != (configStamp{}) {
				g = bytes.NewReader(groups.data)
			}
			return authz.Parse(bytes.NewReader(rules.data), g)
		})
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", svn.ErrAuthzInvalidConfig, path, err)
		}
		force := doc.Get("general", "force-username-case", "")
		if force == "upper" || force == "lower" {
			c.ForceUsernameCase = force
		}
	}
	switch strings.ToLower(doc.Get("sasl", "use-sasl", "false")) {
	case "true", "yes", "on", "1":
		return nil, svn.NewError(svn.ErrBadConfigValue, "SASL requested but not compiled in; set 'use-sasl' to 'false' or recompile svnserve with SASL support")
	case "false", "no", "off", "0":
	default:
		return nil, svn.ErrBadConfigValue
	}
	uuid, err := loc.Repository.UUID(ctx)
	if err != nil {
		return nil, err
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
	data, err := repos.ReadFile(ctx, head, "/"+rel)
	return configData{data, configStamp{digest: sha256.Sum256(data)}}, err
}

// LoadAuthzFile loads and parses an authz file from disk or a repository-relative
// "^/" path at revision, reusing the shared SHA-256-keyed parse cache.
func LoadAuthzFile(ctx context.Context, repo *repos.Repository, revision svn.Revnum, file string) (*authz.Authz, error) {
	rules, err := readAuthzSource(ctx, repo, revision, file)
	if err != nil {
		return nil, err
	}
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
	return configData{raw, configStamp{digest: sha256.Sum256(raw)}}, nil
}
