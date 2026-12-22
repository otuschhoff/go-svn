package svnproto

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"sync"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/ra/ralocal"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/server/authz"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

func wireNumber(value int64) rasvn.Item {
	return rasvn.Number(uint64(value)) //nolint:gosec // protocol numbers are non-negative sizes and revisions
}

type connection struct {
	reader               *rasvn.Reader
	readers              sync.WaitGroup
	maxAuthAttempts      int
	commandCode          svn.Code
	writer               *rasvn.Writer
	tunnelUser           string
	svndiff, compression int
	logger               *slog.Logger
	host, logRepo        string
	output               io.Writer
	maxResponse, sent    int64
	session              *ralocal.Session
	root                 string
	cfg                  *server.RepoConfig
	repo, user           string
	allowed              ralocal.AuthzFunc
	ctx                  context.Context
}

func (c *connection) Write(p []byte) (int, error) {
	if c.maxResponse > 0 && int64(len(p)) > c.maxResponse-c.sent {
		return 0, svn.ErrRASvnResponseSize
	}
	n, err := c.output.Write(p)
	c.sent += int64(n)
	return n, err
}

func (c *connection) logEvent(ctx context.Context, level slog.Level, message string, code int) {
	if c.logger == nil {
		return
	}
	if ctx == nil {
		ctx = c.ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	c.logger.Log(ctx, level, message, "host", c.host, "user", c.user, "repo", c.logRepo, "apr_err", code)
}

const (
	maxControlItems = 4096
	maxControlBytes = 64 << 10
)

func (c *connection) read(pattern string, values ...any) error {
	// In addition to rasvn's 64 levels, 31-byte words and 64 MiB strings,
	// cap aggregate allocations for these small control messages.
	item, err := c.reader.DecodeLimited(maxControlItems, maxControlBytes)
	if err != nil {
		return err
	}
	if item.Kind != rasvn.ListKind {
		return svn.ErrRASvnMalformedData
	}
	return rasvn.ParseTuple(item.List, pattern, values...)
}

func (c *connection) reply(pattern string, values ...any) error {
	if err := c.writer.WriteTuple(pattern, values...); err != nil {
		return err
	}
	return c.writer.Flush()
}

func failureCode(err error) svn.Code {
	if code, ok := svn.ErrorCode(err); ok {
		return code
	}
	return svn.ErrFSGeneral
}

// libsvn_ra_svn/marshal.c: svn_ra_svn__write_cmd_failure. Release builds
// send an empty source file and line zero. Only explicit SVN errors carry text.
func (c *connection) failure(err error) error {
	var chain []rasvn.Item
	for err != nil {
		code := failureCode(err)
		if c.commandCode == 0 {
			c.commandCode = code
		}
		msg := code.DefaultMessage()
		c.logEvent(c.ctx, slog.LevelError, msg, int(code))
		// Svndiff writers may wrap a peer's failure with local I/O context.
		var e *svn.Error
		if errors.As(err, &e) && e.Code == code {
			msg = e.Error()
			err = e.Child
		} else {
			err = nil
		}
		chain = append(chain, rasvn.List(rasvn.Number(uint64(code)), rasvn.String([]byte(msg)), rasvn.String(nil), rasvn.Number(0)))
	}
	return c.reply("wl", "failure", chain)
}

func (c *connection) reject(err error) error {
	if writeErr := c.failure(err); writeErr != nil {
		return writeErr
	}
	return err
}

// serve.c (1.15.0): construct_server_baton, default compression enabled.
var capabilities = []rasvn.Item{
	rasvn.Word("edit-pipeline"), rasvn.Word("svndiff1"), rasvn.Word("accepts-svndiff2"),
	rasvn.Word("absent-entries"), rasvn.Word("commit-revprops"), rasvn.Word("depth"),
	rasvn.Word("log-revprops"), rasvn.Word("atomic-revprops"), rasvn.Word("partial-replay"),
	rasvn.Word("inherited-props"), rasvn.Word("ephemeral-txnprops"), rasvn.Word("file-revs-reverse"), rasvn.Word("list"),
}

func (c *connection) handshake(ctx context.Context, s *Server) error {
	greeting := capabilities
	if c.compression == 0 {
		greeting = append([]rasvn.Item{capabilities[0]}, capabilities[3:]...)
	}
	if err := c.reply("w(nn()l)", "success", uint64(2), uint64(2), greeting); err != nil {
		return err
	}
	var version uint64
	var caps []rasvn.Item
	var url, raClient, client string
	if err := c.read("nlc?c(?c)", &version, &caps, &url, &raClient, &client); err != nil {
		return err
	}
	if version != 2 {
		return svn.NewError(svn.ErrRASvnBadVersion, fmt.Sprintf("Unsupported ra_svn protocol version %d (supported versions: [2])", version))
	}
	url = svnpath.URICanonicalize(url)
	if !svnpath.URIIsCanonical(url) {
		return svn.ErrBadURL
	}
	var pipeline bool
	var hooks []string
	for _, cap := range caps {
		if cap.Kind != rasvn.WordKind {
			return svn.ErrRASvnMalformedData
		}
		switch cap.Word {
		case "edit-pipeline":
			pipeline = true
		case "svndiff1":
			c.svndiff = max(c.svndiff, 1)
		case "accepts-svndiff2":
			c.svndiff = 2
		case "mergeinfo":
			hooks = append(hooks, cap.Word)
		}
	}
	if c.compression == 0 {
		c.svndiff = 0
	}
	// svndiff1 is negotiated, not required.
	if !pipeline {
		return svn.NewError(svn.ErrRASvnBadVersion, "Missing edit-pipeline capability")
	}
	loc, err := s.Locator.Locate(ctx, url)
	if err != nil {
		if errors.Is(err, svn.ErrRASvnReposNotFound) {
			err = svn.NewError(svn.ErrRASvnReposNotFound, fmt.Sprintf("No repository found in '%s'", url))
		}
		return c.reject(err)
	}
	defer func() {
		if c.session == nil {
			_ = loc.Repository.Close()
		}
	}()
	cfg, err := server.LoadRepoConfig(ctx, loc, s.ConfigFile)
	if err != nil {
		// handle_config_error: never expose operator diagnostics or passwords.
		code, ok := svn.ErrorCode(err)
		// find_repos' non-SASL build error is a public, fixed diagnostic.
		if code == svn.ErrBadConfigValue {
			return c.reject(err)
		}
		if !ok {
			code = svn.ErrBadConfigValue
		}
		return c.reject(code)
	}
	// serve.c: get_access/set_access downgrade write before advertising mechanisms.
	if s.ReadOnly {
		cfg.AnonAccess = min(cfg.AnonAccess, server.ReadAccess)
		cfg.AuthAccess = min(cfg.AuthAccess, server.ReadAccess)
	}
	c.cfg, c.repo = cfg, loc.AuthzReposName
	c.logRepo = c.repo
	if c.logRepo == "" {
		c.logRepo = filepath.Base(loc.ReposRoot)
	}
	c.root = loc.ReposURL
	session, err := ralocal.NewSession(loc.Repository.WithClientCapabilities(hooks).WithHooksEnv(cfg.HooksEnv), c.root, url)
	if err != nil {
		return c.reject(err)
	}
	c.session = session
	if err = c.authRequest(server.ReadAccess, false); err != nil {
		return err
	}
	uuid, err := session.UUID(ctx)
	if err != nil {
		return err
	}
	mergeinfo, err := session.HasCapability(ctx, ra.CapabilityMergeinfo)
	if err != nil {
		return err
	}
	var repoCaps []rasvn.Item
	if mergeinfo {
		repoCaps = append(repoCaps, rasvn.Word("mergeinfo"))
	}
	c.logEvent(ctx, slog.LevelInfo, "open", 0)
	return c.reply("w(ccl)", "success", uuid, c.root, repoCaps)
}

// serve.c: current_access, lookup_access and authz_check_access. Only the
// authz identity is case-folded (convert_case uses byte-wise APR functions).
func permissions(cfg *server.RepoConfig, repo, user string) ralocal.AuthzFunc {
	access := cfg.AnonAccess
	if user != "" {
		access = cfg.AuthAccess
		if cfg.ForceUsernameCase != "" {
			b := []byte(user)
			for i, ch := range b {
				if cfg.ForceUsernameCase == "upper" && 'a' <= ch && ch <= 'z' {
					b[i] -= 'a' - 'A'
				} else if cfg.ForceUsernameCase == "lower" && 'A' <= ch && ch <= 'Z' {
					b[i] += 'a' - 'A'
				}
			}
			user = string(b)
		}
	}
	return func(ctx context.Context, path string, write, recursive bool) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		need, level := authz.Read, server.ReadAccess
		if write {
			need, level = authz.Write, server.WriteAccess
		}
		if recursive {
			// repos.commitDir.add checks root copy sources one subtree at a time.
			// No equivalent protection exists for a recursive root write.
			if path == "/" && write && cfg.Authz != nil {
				return false, nil
			}
			need |= authz.Recursive
		}
		return access >= level && (cfg.Authz == nil || cfg.Authz.Check(repo, path, user, need)), nil
	}
}

// serve.c: main_commands; libsvn_ra_svn/marshal.c: handle_command.
var commands = map[string]func(*connection, context.Context, []rasvn.Item) error{
	"commit":           (*connection).commit,
	"change-rev-prop":  changeRevProp(false),
	"change-rev-prop2": changeRevProp(true),
	"update":           reportCommand("update"),
	"switch":           reportCommand("switch"),
	"status":           reportCommand("status"),
	"diff":             reportCommand("diff"),
	"reparent":         (*connection).reparent,
	"get-latest-rev":   (*connection).latest,
	"get-dated-rev":    (*connection).dated,
	"rev-proplist":     (*connection).revProplist,
	"rev-prop":         (*connection).revProp,
	"check-path":       (*connection).checkPath,
	"stat":             (*connection).stat,
	"get-file": func(c *connection, ctx context.Context, p []rasvn.Item) error {
		return c.get(ctx, p, svn.NodeFile)
	},
	"get-dir": func(c *connection, ctx context.Context, p []rasvn.Item) error {
		return c.get(ctx, p, svn.NodeDir)
	},
	"log":                   (*connection).log,
	"get-locations":         (*connection).getLocations,
	"get-location-segments": (*connection).getLocationSegments,
	"get-file-revs":         (*connection).getFileRevs,
	"get-mergeinfo":         (*connection).getMergeinfo,
	"get-iprops":            (*connection).getInheritedProps,
	"list":                  (*connection).list,
	"get-deleted-rev":       (*connection).getDeletedRev,
	"lock":                  (*connection).lock,
	"lock-many":             lockMany(false),
	"unlock":                (*connection).unlock,
	"unlock-many":           lockMany(true),
	"replay":                replay(false),
	"replay-range":          replay(true),
	"get-lock":              (*connection).getLock,
	"get-locks":             (*connection).getLocks,
}

func (c *connection) commands(ctx context.Context) error {
	for ctx.Err() == nil {
		c.sent = 0
		var name string
		var params []rasvn.Item
		// NewLimitedReader enforces MaxRequestSize per command.
		item, err := c.reader.Decode()
		if err == nil {
			if item.Kind != rasvn.ListKind {
				return svn.ErrRASvnMalformedData
			}
			err = rasvn.ParseTuple(item.List, "wl", &name, &params)
		}
		// A truncated command wraps EOF in a malformed-data error.
		if errors.Is(err, io.EOF) && !errors.Is(err, svn.ErrRASvnMalformedData) {
			return nil
		}
		if err != nil {
			return err
		}
		if handle := commands[name]; handle != nil {
			c.commandCode = 0
			err = handle(c, ctx, params)
			if err != nil && c.commandCode == 0 {
				c.commandCode = failureCode(err)
			}
			c.logEvent(ctx, slog.LevelInfo, name, int(c.commandCode))
			if errors.Is(err, svn.ErrRANotAuthorized) {
				err = c.failure(err)
			}
		} else {
			err = c.failure(svn.NewError(svn.ErrRASvnUnknownCmd, fmt.Sprintf("Unknown editor command '%s'", name)))
		}
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

// serve.c: get_latest_rev.
func (c *connection) latest(ctx context.Context, _ []rasvn.Item) error {
	if err := c.trivialAuthRequest(); err != nil {
		return err
	}
	rev, err := c.session.LatestRevision(ctx)
	if err != nil {
		return c.failure(err)
	}
	return c.reply("w(r)", "success", rev)
}

// serve.c: reparent, get_fs_path. Keep ralocal's component boundary and
// traversal checks rather than allowing a string prefix to escape the root.
func (c *connection) reparent(ctx context.Context, params []rasvn.Item) error {
	var url string
	if err := rasvn.ParseTuple(params, "c", &url); err != nil {
		return err
	}
	url = svnpath.URICanonicalize(url)
	if !svnpath.URIIsCanonical(url) {
		return svn.ErrBadURL
	}
	if err := c.trivialAuthRequest(); err != nil {
		return err
	}
	if err := c.session.Reparent(ctx, url); err != nil {
		if !errors.Is(err, svn.ErrRAIllegalURL) {
			return err
		}
		return c.failure(c.illegalURL(url))
	}
	return c.reply("w()", "success")
}
