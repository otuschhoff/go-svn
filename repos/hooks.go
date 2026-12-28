package repos

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/otuschhoff/go-svn/internal/flightlru"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	osWindows                = "windows"
	hooksDirName             = "hooks"
	hooksConfDirName         = "conf"
	hooksEnvFileName         = "hooks-env"
	hooksDefaultSection      = "default"
	hookNameStartCommit      = "start-commit"
	hookNamePreCommit        = "pre-commit"
	hookNamePostCommit       = "post-commit"
	hookNamePreRevprop       = "pre-revprop-change"
	hookNamePostRevprop      = "post-revprop-change"
	hookNamePreLock          = "pre-lock"
	hookNamePostLock         = "post-lock"
	hookNamePreUnlock        = "pre-unlock"
	hookNamePostUnlock       = "post-unlock"
	hookWaitDelay            = time.Second
	maxHooksEnvPoolEntries   = 64
	maxHooksEnvLeaderRetries = 2
	minHooksEnvBufBytes      = 4 << 10
	maxHooksEnvPooledBytes   = 64 << 10
	stackHooksEnvKeySlots    = 16
)

//nolint:gochecknoglobals // immutable OS hook extension lists
var (
	posixHookExts   = []string{""}
	windowsHookExts = []string{".exe", ".cmd", ".bat", ".wsf"}
)

// Ported from subversion/libsvn_repos/hooks.c (1.15.0): check_hook_cmd
func hookExtensions(goos string) []string {
	if goos == osWindows {
		return windowsHookExts
	}
	return posixHookExts
}

// Ported from subversion/libsvn_repos/hooks.c (1.15.0): check_hook_cmd, hook_symlink_error
func checkHookCmd(path string) (string, error) {
	for _, ext := range hookExtensions(runtime.GOOS) {
		candidate := path + ext
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate, nil
		}
		if info, err := os.Lstat(candidate); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", svn.NewError(svn.ErrReposHookFailure, fmt.Sprintf("Failed to run '%s' hook; broken symlink", candidate))
		}
	}
	return "", nil
}

// WithHooksEnv selects the resolved hooks environment file for this view.
// An empty path selects the repository's conf/hooks-env.
func (repository Repository) WithHooksEnv(path string) *Repository {
	repository.hooksEnv = path
	return &repository
}

// Apache reads to EOF (hooks.c:74,269). Drain excess output without retaining
// it; never silently use a truncated pre-lock token.
type hookOutput struct {
	buf      bytes.Buffer
	overflow bool
}

const (
	maxHookOutputBytes     = 16 << 20
	maxHooksEnvBytes       = 1 << 20
	hookExecFailedExitCode = 255
	postHookTimeout        = 5 * time.Minute
)

func (out *hookOutput) Write(p []byte) (int, error) {
	n := min(len(p), maxHookOutputBytes-out.buf.Len())
	out.buf.Write(p[:n])
	if n < len(p) {
		out.overflow = true
	}
	return len(p), nil
}

func withoutCancel(ctx context.Context) context.Context {
	return context.WithoutCancel(nonNilContext(ctx))
}

func postHookContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(withoutCancel(ctx), postHookTimeout)
}

// RunHook invokes the configured runner or repository script. A missing script
// succeeds unless it is pre-revprop-change, which must explicitly allow edits.
// Ported from subversion/libsvn_repos/hooks.c (1.15.0): run_hook_cmd, svn_repos__hooks_pre_revprop_change
func (repository *Repository) RunHook(ctx context.Context, name string, arguments []string, stdin []byte) (string, error) {
	if repository == nil {
		return "", svn.ErrIncorrectParams
	}
	switch name {
	case hookNameStartCommit, hookNamePreCommit, hookNamePostCommit,
		hookNamePreRevprop, hookNamePostRevprop,
		hookNamePreLock, hookNamePostLock, hookNamePreUnlock, hookNamePostUnlock:
	default:
		return "", svn.NewError(svn.ErrReposBadArgs, "Invalid hook name")
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if repository.hookRunner != nil {
		return repository.hookRunner(ctx, name, arguments, stdin)
	}
	hookPath, err := checkHookCmd(filepath.Join(repository.path, hooksDirName, name))
	if err != nil {
		return "", err
	}
	if hookPath == "" {
		if name == hookNamePreRevprop {
			return "", svn.NewError(svn.ErrReposDisabledFeature, "Repository has not been enabled to accept revision propchanges;\n"+
				"ask the administrator to create a pre-revprop-change hook")
		}
		return "", nil
	}
	command := hookCommand(ctx, hookPath, arguments)
	command.Env, err = repository.hookEnvironment(ctx, name)
	if err != nil {
		return "", err
	}
	return runHookCommand(command, name, hookPath, stdin)
}

func runHookCommand(command *exec.Cmd, name, hookPath string, stdin []byte) (string, error) {
	command.Stdin = bytes.NewReader(stdin)
	command.WaitDelay = hookWaitDelay
	var stdout, stderr hookOutput
	// hooks.c:228 only collects stdout for pre-lock.
	if name == hookNamePreLock {
		command.Stdout = &stdout
	}
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		// APR reports a failed Unix exec in the child as exit status 255.
		if runtime.GOOS != osWindows && (errors.Is(err, os.ErrPermission) || errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOEXEC)) {
			return "", hookFailure(name, hookExecFailedExitCode, "")
		}
		return "", svn.Wrap(svn.ErrReposBadArgs, fmt.Sprintf("Failed to start '%s' hook", hookPath), err)
	}
	if err := command.Wait(); err != nil {
		// A background child can keep stderr open after the hook exits.
		var exit *exec.ExitError
		if !errors.As(err, &exit) && !errors.Is(err, exec.ErrWaitDelay) {
			return "", svn.Wrap(svn.ErrReposHookFailure, fmt.Sprintf("Failed to collect result of '%s' hook", name), err)
		}
		if command.ProcessState != nil && !command.ProcessState.Success() {
			return "", hookFailure(name, command.ProcessState.ExitCode(), stderr.buf.String())
		}
	}
	if stdout.overflow {
		return "", svn.NewError(svn.ErrReposHookFailure, "Hook output exceeds size limit")
	}
	return stdout.buf.String(), nil
}

// Ported from subversion/libsvn_repos/hooks.c (1.15.0): check_hook_result
func hookFailure(name string, code int, stderr string) error {
	var action string
	switch name {
	case hookNameStartCommit, hookNamePreCommit:
		action = "Commit"
	case hookNamePreRevprop:
		action = "Revprop change"
	case hookNamePreLock:
		action = "Lock"
	case hookNamePreUnlock:
		action = "Unlock"
	}
	var message string
	switch {
	case code < 0:
		message = fmt.Sprintf("'%s' hook failed (did not exit cleanly)", name)
	case action != "":
		message = fmt.Sprintf("%s blocked by %s hook (exit code %d)", action, name, code)
	default:
		message = fmt.Sprintf("%s hook failed (exit code %d)", name, code)
	}
	if stderr == "" {
		message += " with no output."
	} else {
		message += " with output:\n" + stderr
	}
	return svn.NewError(svn.ErrReposHookFailure, message)
}

type hooksEnvStamp struct {
	modified int64
	digest   [sha256.Size]byte
}

type hooksEnvDoc struct {
	sections map[string][]string
}

//nolint:gochecknoglobals // process-wide sync.Pool for reading hooks-env files without per-hook heap churn
var hooksEnvReadPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 0, minHooksEnvBufBytes)
		return &buf
	},
}

//nolint:gochecknoglobals // process-wide SHA-256-keyed flightlru cache coalescing hooks-env parses
var hooksEnvCache flightlru.Shard[hooksEnvStamp, *hooksEnvDoc]

func acquireHooksEnvBuf(sizeHint int64) *[]byte {
	if bufPtr, ok := hooksEnvReadPool.Get().(*[]byte); ok && bufPtr != nil {
		*bufPtr = (*bufPtr)[:0]
		if sizeHint > 0 && sizeHint <= maxHooksEnvBytes && cap(*bufPtr) < int(sizeHint)+1 {
			grown := make([]byte, 0, int(sizeHint)+1)
			*bufPtr = grown
		}
		return bufPtr
	}
	capHint := minHooksEnvBufBytes
	if sizeHint > 0 && sizeHint <= maxHooksEnvBytes && int(sizeHint)+1 > capHint {
		capHint = int(sizeHint) + 1
	}
	buf := make([]byte, 0, capHint)
	return &buf
}

func releaseHooksEnvBuf(bufPtr *[]byte) {
	if bufPtr == nil || cap(*bufPtr) == 0 || cap(*bufPtr) > maxHooksEnvPooledBytes {
		return
	}
	*bufPtr = (*bufPtr)[:0]
	hooksEnvReadPool.Put(bufPtr)
}

func readHooksEnvBytes(ctx context.Context, r io.Reader, sizeHint int64) (*[]byte, error) {
	bufPtr := acquireHooksEnvBuf(sizeHint)
	b := (*bufPtr)[:0]
	limit := maxHooksEnvBytes + 1
	for len(b) < limit {
		if err := ctx.Err(); err != nil {
			*bufPtr = b
			releaseHooksEnvBuf(bufPtr)
			return nil, err
		}
		if len(b) == cap(b) {
			nextCap := min(max(2*cap(b), minHooksEnvBufBytes), limit)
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
			releaseHooksEnvBuf(bufPtr)
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			return nil, fmt.Errorf("read hooks environment: %w", err)
		}
		if n == 0 {
			*bufPtr = b
			releaseHooksEnvBuf(bufPtr)
			return nil, io.ErrNoProgress
		}
	}
	*bufPtr = b
	return bufPtr, nil
}

func (repository *Repository) hookEnvironment(ctx context.Context, hookName string) ([]string, error) {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Match APR + libsvn_repos/hooks.c: when hooks-env is absent or has no
	// matching section entries, nil Cmd.Env on Windows inherits the parent
	// environment (whereas Unix passes an empty environment). When hooks-env
	// supplies entries, both OSes pass only those explicit variables to isolate
	// hooks from parent vars (Go's os/exec still preserves SYSTEMROOT on Windows,
	// and hookCommand resolves COMSPEC in the parent process).
	var defaultEnv []string
	if runtime.GOOS != osWindows {
		defaultEnv = []string{}
	}
	path := repository.hooksEnv
	if path == "" {
		path = filepath.Join(repository.path, hooksConfDirName, hooksEnvFileName)
	}
	file, err := os.Open(path) //nolint:gosec // Administrator-selected WithHooksEnv path or repository conf/hooks-env.
	if errors.Is(err, os.ErrNotExist) {
		return defaultEnv, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open hooks environment: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat hooks environment: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, svn.NewError(svn.ErrMalformedFile, "hooks-env path is not a regular file")
	}
	bufPtr, err := readHooksEnvBytes(ctx, file, info.Size())
	if err != nil {
		return nil, err
	}
	defer releaseHooksEnvBuf(bufPtr)
	data := *bufPtr
	if len(data) > maxHooksEnvBytes {
		return nil, svn.NewError(svn.ErrMalformedFile, "hooks-env file exceeds maximum size")
	}
	stamp := hooksEnvStamp{modified: info.ModTime().UnixNano(), digest: sha256.Sum256(data)}
	doc, err := loadHooksEnvDoc(ctx, stamp, data)
	if err != nil {
		return nil, err
	}
	selected := doc.sections[hookName]
	if len(selected) == 0 {
		selected = doc.sections[hooksDefaultSection]
	}
	if len(selected) == 0 {
		return defaultEnv, nil
	}
	return slices.Clone(selected), nil
}

func loadHooksEnvDoc(ctx context.Context, stamp hooksEnvStamp, data []byte) (*hooksEnvDoc, error) {
	var doc *hooksEnvDoc
	var err error
	for range maxHooksEnvLeaderRetries + 1 {
		doc, err = hooksEnvCache.DoContext(ctx, stamp, maxHooksEnvPoolEntries, func() (*hooksEnvDoc, int, error) {
			parsed, parseErr := parseHooksEnvDocument(data)
			if parseErr != nil {
				return nil, 0, parseErr
			}
			return parsed, 1, nil
		})
		if err == nil || ctx.Err() != nil || (!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)) {
			return doc, err
		}
	}
	doc, err = parseHooksEnvDocument(data)
	if err == nil {
		hooksEnvCache.Put(stamp, doc, 1, maxHooksEnvPoolEntries)
	}
	return doc, err
}

const hooksEnvUTF8BOM = "\xef\xbb\xbf"

//nolint:gochecknoglobals // immutable UTF-8 BOM byte slice stripped from hooks-env
var hooksEnvUTF8BOMBytes = []byte(hooksEnvUTF8BOM)

func parseHooksEnvDocument(data []byte) (*hooksEnvDoc, error) {
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, svn.NewError(svn.ErrMalformedFile, "hooks-env contains NUL byte")
	}
	data = bytes.TrimPrefix(data, hooksEnvUTF8BOMBytes)
	parser := hooksEnvParser{sections: make(map[string]map[string]string)}
	for rawLine := range bytes.SplitSeq(data, []byte{'\n'}) {
		if len(rawLine) >= bufio.MaxScanTokenSize {
			return nil, svn.Wrap(svn.ErrMalformedFile, "read hooks-env", bufio.ErrTooLong)
		}
		rawLine = bytes.TrimSuffix(rawLine, []byte{'\r'})
		if err := parser.applyLine(rawLine); err != nil {
			return nil, err
		}
	}
	parser.flush()
	return &hooksEnvDoc{sections: compileHooksEnvSections(parser.sections)}, nil
}

// hooksEnvParser parses INI hooks-env files matching libsvn_subr/config_file.c:
// comment lines (#/;), [section] headers, indented RFC-822 continuation lines
// (including indented #/; text before any blank line), and key=value / key:value
// options, accumulating continuations in a reusable byte buffer to stay O(N).
type hooksEnvParser struct {
	sections map[string]map[string]string
	section  string
	key      string
	valBuf   []byte
	hasValue bool
}

func (p *hooksEnvParser) flush() {
	if !p.hasValue {
		return
	}
	if p.key != "" {
		if p.sections[p.section] == nil {
			p.sections[p.section] = make(map[string]string)
		}
		p.sections[p.section][p.key] = string(p.valBuf)
	}
	p.valBuf = p.valBuf[:0]
	p.key = ""
	p.hasValue = false
}

func (p *hooksEnvParser) applyLine(rawLine []byte) error {
	line := bytes.TrimSpace(rawLine)
	if len(line) == 0 {
		// Blank lines terminate any active continuation.
		p.flush()
		return nil
	}
	// Non-blank lines starting with ASCII whitespace (' ', '\t', '\v', '\f') are
	// only valid as continuations of an active option (libsvn_subr/config_file.c:
	// orphaned indented options, comments, and section headers fail with E200002).
	if rawLine[0] == ' ' || rawLine[0] == '\t' || rawLine[0] == '\v' || rawLine[0] == '\f' {
		if !p.hasValue {
			return svn.NewError(svn.ErrMalformedFile, "unexpected leading whitespace in hooks-env")
		}
		if p.key != "" {
			p.valBuf = append(p.valBuf, ' ')
			p.valBuf = append(p.valBuf, line...)
		}
		return nil
	}
	p.flush()
	if line[0] == '#' || line[0] == ';' {
		return nil
	}
	if line[0] == '[' {
		end := bytes.IndexByte(line, ']')
		if end <= 1 {
			return svn.NewError(svn.ErrMalformedFile, "invalid hooks-env section header")
		}
		p.section = string(line[1:end])
		return nil
	}
	if p.section == "" {
		return svn.NewError(svn.ErrMalformedFile, "hooks-env option outside section")
	}
	separator := bytes.IndexAny(line, "=:")
	if separator < 0 {
		return svn.NewError(svn.ErrMalformedFile, "invalid hooks-env option")
	}
	// Empty-key options ("= val") are ignored, but retain continuation state
	// until flushed so indented continuations match Apache parse_option.
	p.key = string(bytes.TrimSpace(line[:separator]))
	p.valBuf = p.valBuf[:0]
	if p.key != "" {
		p.valBuf = append(p.valBuf, bytes.TrimSpace(line[separator+1:])...)
	}
	p.hasValue = true
	return nil
}

func compileHooksEnvSections(rawSections map[string]map[string]string) map[string][]string {
	compiled := make(map[string][]string, len(rawSections))
	var keyStack [stackHooksEnvKeySlots]string
	for sec, kv := range rawSections {
		if len(kv) == 0 {
			continue
		}
		keys := keyStack[:0]
		if len(kv) > len(keyStack) {
			keys = make([]string, 0, len(kv))
		}
		for k := range kv {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		env := make([]string, 0, len(keys))
		for _, k := range keys {
			env = append(env, k+"="+kv[k])
		}
		compiled[sec] = env
	}
	return compiled
}
