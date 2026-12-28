package svnproto

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/ra/ralocal"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/server/authz"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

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
	maxRequest           int64
	maxResponse, sent    int64
	session              *ralocal.Session
	repository           io.Closer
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

func nonNilContext(ctx context.Context) context.Context {
	if isNilInterface(ctx) {
		return context.Background()
	}
	return ctx
}

func sanitizeLogString(s string) string {
	if strings.IndexFunc(s, unicode.IsControl) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '?'
		}
		return r
	}, s)
}

func (c *connection) logEvent(ctx context.Context, level slog.Level, message string, code int) {
	if c.logger == nil {
		return
	}
	ctx = nonNilContext(ctx)
	if !c.logger.Enabled(ctx, level) {
		return
	}
	c.logger.LogAttrs(ctx, level, message,
		slog.String("host", sanitizeLogString(c.host)),
		slog.String("user", sanitizeLogString(c.user)),
		slog.String("repo", sanitizeLogString(c.logRepo)),
		slog.Int("apr_err", code),
	)
}

const (
	protocolVersion    = 2
	maxControlItems    = 4096
	maxControlBytes    = 64 << 10
	maxCommandItems    = 256 << 10
	maxCommandBytes    = 64 << 20
	maxErrorChainDepth = 64

	wireSuccess      = "success"
	wireFailure      = "failure"
	wireStep         = "step"
	wireDone         = "done"
	wireAbortEdit    = "abort-edit"
	wireFinishReplay = "finish-replay"
	wireRevProps     = "revprops"

	capEditPipeline    = "edit-pipeline"
	capSvndiff1        = "svndiff1"
	capAcceptsSvndiff2 = "accepts-svndiff2"
	capMergeinfo       = "mergeinfo"
	caseUpper          = "upper"
	caseLower          = "lower"
	cmdUpdate          = "update"
	cmdSwitch          = "switch"
	cmdStatus          = "status"
	cmdDiff            = "diff"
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
	code, _ := boundedSVNError(err)
	return code
}

// boundedSVNError walks up to maxErrorChainDepth unwrap hops in left-first
// depth-first order (matching errors.As), preferring *svn.Error over a bare
// svn.Code without risking an infinite loop on cyclic non-SVN wrappers or
// unbounded stack growth on wide multi-errors.
func boundedSVNError(err error) (svn.Code, *svn.Error) {
	code, detail, ok := lookupBoundedSVNError(err)
	if !ok {
		return svn.ErrFSGeneral, nil
	}
	return code, detail
}

// lookupBoundedSVNError extracts the first non-nil *svn.Error or bare svn.Code
// in bounded left-first DFS order without panicking on typed-nil errors or
// looping on cyclic wrappers.
func lookupBoundedSVNError(err error) (svn.Code, *svn.Error, bool) {
	if isNilInterface(err) {
		return 0, nil, false
	}
	var stackBuf [maxErrorChainDepth]error
	stack := append(stackBuf[:0], err)
	var firstCode svn.Code
	hasCode := false
	for steps := 0; len(stack) > 0 && steps < maxErrorChainDepth; steps++ {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if isNilInterface(cur) {
			continue
		}
		if e, ok := cur.(*svn.Error); ok { //nolint:errorlint // intentionally bounded non-recursive unwrap to guard against cyclic error chains
			if e == nil {
				continue
			}
			return e.Code, e, true
		}
		if code, ok := cur.(svn.Code); ok && !hasCode { //nolint:errorlint // intentionally bounded non-recursive unwrap to guard against cyclic error chains
			firstCode, hasCode = code, true
		}
		remaining := maxErrorChainDepth - steps - 1
		if remaining <= 0 {
			break
		}
		stack = pushBoundedUnwrap(stack, cur, remaining)
	}
	if hasCode {
		return firstCode, nil, true
	}
	return 0, nil, false
}

// pushBoundedUnwrap pushes err's unwrapped child(ren) in left-first DFS order,
// capping both inspected children and total pending stack depth to remaining.
func pushBoundedUnwrap(stack []error, err error, remaining int) []error {
	if isNilInterface(err) {
		return stack
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		children := multi.Unwrap()
		if len(children) > remaining {
			children = children[:remaining]
		}
		if keep := remaining - len(children); len(stack) > keep {
			copy(stack, stack[len(stack)-keep:])
			stack = stack[:keep]
		}
		for _, child := range slices.Backward(children) {
			if child != nil {
				stack = append(stack, child)
			}
		}
		return stack
	}
	next := errors.Unwrap(err)
	if next == nil {
		return stack
	}
	if keep := remaining - 1; len(stack) > keep {
		copy(stack, stack[len(stack)-keep:])
		stack = stack[:keep]
	}
	return append(stack, next)
}

// libsvn_ra_svn/marshal.c: svn_ra_svn__write_cmd_failure. Release builds
// send an empty source file and line zero. Only explicit SVN errors carry text.
func (c *connection) failure(err error) error {
	var chain []rasvn.Item
	for depth := 0; err != nil && depth < maxErrorChainDepth; depth++ {
		rawCode, e := boundedSVNError(err)
		emitCode := rawCode
		if emitCode <= 0 {
			emitCode = svn.ErrFSGeneral
		}
		if c.commandCode == 0 {
			c.commandCode = emitCode
		}
		msg := emitCode.DefaultMessage()
		c.logEvent(c.ctx, slog.LevelError, msg, int(emitCode))
		// Svndiff writers may wrap a peer's failure with local I/O context.
		// Match against the unnormalized code so code-0 peer errors keep their
		// message and child chain.
		if e != nil && e.Code == rawCode {
			msg = e.Error()
			err = e.Child
		} else {
			err = nil
		}
		chain = append(chain, rasvn.List(
			rasvn.Number(uint64(emitCode)),
			rasvn.String([]byte(msg)), rasvn.String(nil), rasvn.Number(0),
		))
	}
	return c.reply("wl", wireFailure, chain)
}

func (c *connection) reject(err error) error {
	if writeErr := c.failure(err); writeErr != nil {
		return writeErr
	}
	return err
}

// serve.c (1.15.0): construct_server_baton, default compression enabled.
//
//nolint:gochecknoglobals // Read-only tables.
var (
	capabilities = []rasvn.Item{
		rasvn.Word("edit-pipeline"), rasvn.Word("svndiff1"), rasvn.Word("accepts-svndiff2"),
		rasvn.Word("absent-entries"), rasvn.Word("commit-revprops"), rasvn.Word("depth"),
		rasvn.Word("log-revprops"), rasvn.Word("atomic-revprops"), rasvn.Word("partial-replay"),
		rasvn.Word("inherited-props"), rasvn.Word("ephemeral-txnprops"), rasvn.Word("file-revs-reverse"), rasvn.Word("list"),
	}
	uncompressedCapabilities = []rasvn.Item{
		rasvn.Word("edit-pipeline"),
		rasvn.Word("absent-entries"), rasvn.Word("commit-revprops"), rasvn.Word("depth"),
		rasvn.Word("log-revprops"), rasvn.Word("atomic-revprops"), rasvn.Word("partial-replay"),
		rasvn.Word("inherited-props"), rasvn.Word("ephemeral-txnprops"), rasvn.Word("file-revs-reverse"), rasvn.Word("list"),
	}
)

func (c *connection) handshake(ctx context.Context, s *Server) error {
	greeting := capabilities
	if c.compression == 0 {
		greeting = uncompressedCapabilities
	}
	if err := c.reply("w(nn()l)", wireSuccess, uint64(protocolVersion), uint64(protocolVersion), greeting); err != nil {
		return err
	}
	var version uint64
	var caps []rasvn.Item
	var url, raClient, client string
	if err := c.read("nlc?c(?c)", &version, &caps, &url, &raClient, &client); err != nil {
		return err
	}
	if version != protocolVersion {
		return svn.NewError(svn.ErrRASvnBadVersion, fmt.Sprintf("Unsupported ra_svn protocol version %d (supported versions: [%d])", version, protocolVersion))
	}
	url = svnpath.URICanonicalize(url)
	if !svnpath.URIIsCanonical(url) {
		return svn.ErrBadURL
	}
	hooks, err := c.negotiate(caps)
	if err != nil {
		return err
	}
	if err = c.open(ctx, s, url, hooks); err != nil {
		return err
	}
	if err = c.authRequest(ctx, server.ReadAccess, false); err != nil {
		return err
	}
	uuid, err := c.session.UUID(ctx)
	if err != nil {
		return err
	}
	mergeinfo, err := c.session.HasCapability(ctx, ra.CapabilityMergeinfo)
	if err != nil {
		return err
	}
	var repoCaps []rasvn.Item
	if mergeinfo {
		repoCaps = append(repoCaps, rasvn.Word(capMergeinfo))
	}
	c.logEvent(ctx, slog.LevelInfo, "open", 0)
	return c.reply("w(ccl)", wireSuccess, uuid, c.root, repoCaps)
}

// negotiate selects the svndiff version and returns the client capabilities passed to hooks.
func (c *connection) negotiate(caps []rasvn.Item) ([]string, error) {
	var pipeline bool
	var hooks []string
	for _, item := range caps {
		if item.Kind != rasvn.WordKind {
			return nil, svn.ErrRASvnMalformedData
		}
		switch item.Word {
		case capEditPipeline:
			pipeline = true
		case capSvndiff1:
			c.svndiff = max(c.svndiff, 1)
		case capAcceptsSvndiff2:
			c.svndiff = 2
		case capMergeinfo:
			hooks = append(hooks, item.Word)
		}
	}
	if c.compression == 0 {
		c.svndiff = 0
	}
	// svndiff1 is negotiated, not required.
	if !pipeline {
		return nil, svn.NewError(svn.ErrRASvnBadVersion, "Missing edit-pipeline capability")
	}
	return hooks, nil
}

// open starts a session on the repository containing url. It has reported any error it returns
// to the client.
func (c *connection) open(ctx context.Context, s *Server, url string, hooks []string) error {
	redactedURL := server.RedactURLPassword(url)
	loc, err := s.Locator.Locate(ctx, url)
	if err != nil {
		if errors.Is(err, svn.ErrRASvnReposNotFound) {
			err = svn.NewError(svn.ErrRASvnReposNotFound, fmt.Sprintf("No repository found in '%s'", redactedURL))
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
		return c.reject(configFailure(err))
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
	session, err := ralocal.NewSession(loc.Repository.WithClientCapabilities(hooks).WithHooksEnv(cfg.HooksEnv), c.root, redactedURL)
	if err != nil {
		return c.reject(err)
	}
	c.session = session.WithPassthroughTxnProps()
	c.repository = loc.Repository
	return nil
}

// handle_config_error: never expose operator diagnostics or passwords.
func configFailure(err error) error {
	code, ok := svn.ErrorCode(err)
	// find_repos' non-SASL build error is a public, fixed diagnostic.
	if code == svn.ErrBadConfigValue {
		return err
	}
	if !ok {
		return svn.ErrBadConfigValue
	}
	return code
}

// convert_case uses byte-wise APR ASCII case folding. Returns user unchanged
// without allocating when no byte requires conversion.
func foldUsername(user, mode string) string {
	const asciiCaseBit = 'a' - 'A'
	var lo, hi byte
	switch mode {
	case caseUpper:
		lo, hi = 'a', 'z'
	case caseLower:
		lo, hi = 'A', 'Z'
	default:
		return user
	}
	for i := range len(user) {
		if user[i] < lo || user[i] > hi {
			continue
		}
		folded := []byte(user)
		for j := i; j < len(folded); j++ {
			if folded[j] >= lo && folded[j] <= hi {
				folded[j] ^= asciiCaseBit
			}
		}
		return string(folded)
	}
	return user
}

// serve.c: current_access, lookup_access and authz_check_access. Only the
// authz identity is case-folded.
func permissions(cfg *server.RepoConfig, repo, user string) ralocal.AuthzFunc {
	access := cfg.AnonAccess
	if user != "" {
		access = cfg.AuthAccess
		user = foldUsername(user, cfg.ForceUsernameCase)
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
//
//nolint:gochecknoglobals // Read-only dispatch table.
var commands = map[string]func(*connection, context.Context, []rasvn.Item) error{
	"commit": (*connection).commit,
	"change-rev-prop": func(c *connection, ctx context.Context, p []rasvn.Item) error {
		return c.changeRevProp(ctx, p, false)
	},
	"change-rev-prop2": func(c *connection, ctx context.Context, p []rasvn.Item) error {
		return c.changeRevProp(ctx, p, true)
	},
	cmdUpdate: func(c *connection, ctx context.Context, p []rasvn.Item) error {
		return c.report(ctx, cmdUpdate, p)
	},
	cmdSwitch: func(c *connection, ctx context.Context, p []rasvn.Item) error {
		return c.report(ctx, cmdSwitch, p)
	},
	cmdStatus: func(c *connection, ctx context.Context, p []rasvn.Item) error {
		return c.report(ctx, cmdStatus, p)
	},
	cmdDiff: func(c *connection, ctx context.Context, p []rasvn.Item) error {
		return c.report(ctx, cmdDiff, p)
	},
	"reparent":       (*connection).reparent,
	"get-latest-rev": (*connection).latest,
	"get-dated-rev":  (*connection).dated,
	"rev-proplist":   (*connection).revProplist,
	"rev-prop":       (*connection).revProp,
	"check-path":     (*connection).checkPath,
	"stat":           (*connection).stat,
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
	"lock-many": func(c *connection, ctx context.Context, p []rasvn.Item) error {
		return c.lockMany(ctx, p, false)
	},
	"unlock": (*connection).unlock,
	"unlock-many": func(c *connection, ctx context.Context, p []rasvn.Item) error {
		return c.lockMany(ctx, p, true)
	},
	"replay": func(c *connection, ctx context.Context, p []rasvn.Item) error {
		return c.replay(ctx, p, false)
	},
	"replay-range": func(c *connection, ctx context.Context, p []rasvn.Item) error {
		return c.replay(ctx, p, true)
	},
	"get-lock":  (*connection).getLock,
	"get-locks": (*connection).getLocks,
}

func (c *connection) commands(ctx context.Context) error {
	for ctx.Err() == nil {
		c.sent = 0
		name, params, err := c.readCommand()
		// A truncated command wraps EOF in a malformed-data error.
		if errors.Is(err, io.EOF) && !errors.Is(err, svn.ErrRASvnMalformedData) {
			return nil
		}
		if err != nil {
			return err
		}
		if err = c.execute(ctx, name, params); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (c *connection) readCommand() (string, []rasvn.Item, error) {
	// Cap command-header item count and aggregate string bytes even when
	// Server.MaxRequestSize is zero (unlimited), while scaling the budgets
	// when a larger MaxRequestSize is explicitly configured so valid large
	// commands (e.g. 20k revision-bearing lock targets) are never rejected.
	itemLimit := maxCommandItems
	byteLimit := maxCommandBytes
	if c.maxRequest > 0 {
		// Every ra_svn wire item requires at least 2 bytes (token + separator).
		if derived := c.maxRequest / 2; derived > int64(itemLimit) {
			itemLimit = int(min(derived, math.MaxInt))
		}
		if c.maxRequest > int64(byteLimit) {
			byteLimit = int(min(c.maxRequest, math.MaxInt))
		}
	}
	item, err := c.reader.DecodeLimited(itemLimit, byteLimit)
	if err != nil {
		return "", nil, err
	}
	if item.Kind != rasvn.ListKind {
		return "", nil, svn.ErrRASvnMalformedData
	}
	var name string
	var params []rasvn.Item
	err = rasvn.ParseTuple(item.List, "wl", &name, &params)
	return name, params, err
}

func (c *connection) execute(ctx context.Context, name string, params []rasvn.Item) error {
	handle := commands[name]
	if handle == nil {
		return c.failure(svn.NewError(svn.ErrRASvnUnknownCmd, fmt.Sprintf("Unknown editor command '%s'", name)))
	}
	c.commandCode = 0
	err := handle(c, ctx, params)
	if err != nil && c.commandCode == 0 {
		c.commandCode = failureCode(err)
	}
	c.logEvent(ctx, slog.LevelInfo, name, int(c.commandCode))
	if errors.Is(err, svn.ErrRANotAuthorized) {
		return c.failure(err)
	}
	return err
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
	return c.reply("w(r)", wireSuccess, rev)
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
	return c.reply("w()", wireSuccess)
}
