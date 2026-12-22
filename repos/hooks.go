package repos

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
)

// Ported from subversion/libsvn_repos/hooks.c (1.15.0): check_hook_cmd
func hookExtensions(goos string) []string {
	if goos == "windows" {
		return []string{".exe", ".cmd", ".bat", ".wsf"}
	}
	return []string{""}
}

// Ported from subversion/libsvn_repos/hooks.c (1.15.0): check_hook_cmd, hook_symlink_error
func checkHookCmd(path string) (string, error) {
	for _, ext := range hookExtensions(runtime.GOOS) {
		candidate := path + ext
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate, nil
		}
		if info, err := os.Lstat(candidate); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", &svn.Error{Code: svn.ErrReposHookFailure, Message: fmt.Sprintf("Failed to run '%s' hook; broken symlink", candidate)}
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

func (out *hookOutput) Write(p []byte) (int, error) {
	const limit = 16 << 20
	n := min(len(p), limit-out.buf.Len())
	out.buf.Write(p[:n])
	if n < len(p) {
		out.overflow = true
	}
	return len(p), nil
}

const postHookTimeout = 5 * time.Minute

func postHookContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), postHookTimeout)
}

// RunHook invokes the configured runner or repository script. A missing hook
// succeeds unless it is pre-revprop-change, which must explicitly allow edits.
// Ported from subversion/libsvn_repos/hooks.c (1.15.0): run_hook_cmd, svn_repos__hooks_pre_revprop_change
func (repository *Repository) RunHook(ctx context.Context, name string, arguments []string, stdin []byte) (string, error) {
	switch name {
	case "start-commit", "pre-commit", "post-commit", "pre-revprop-change", "post-revprop-change", "pre-lock", "post-lock", "pre-unlock", "post-unlock":
	default:
		return "", &svn.Error{Code: svn.ErrReposBadArgs, Message: "Invalid hook name"}
	}
	if repository.hookRunner != nil {
		return repository.hookRunner(ctx, name, arguments, stdin)
	}
	hookPath, err := checkHookCmd(filepath.Join(repository.path, "hooks", name))
	if err != nil {
		return "", err
	}
	if hookPath == "" {
		if name == "pre-revprop-change" {
			return "", &svn.Error{Code: svn.ErrReposDisabledFeature, Message: "Repository has not been enabled to accept revision propchanges;\n" +
				"ask the administrator to create a pre-revprop-change hook"}
		}
		return "", nil
	}
	command := hookCommand(ctx, hookPath, arguments)
	command.Env, err = repository.hookEnvironment(name)
	if err != nil {
		return "", err
	}
	return runHookCommand(command, name, hookPath, stdin)
}

func runHookCommand(command *exec.Cmd, name, hookPath string, stdin []byte) (string, error) {
	command.Stdin = bytes.NewReader(stdin)
	command.WaitDelay = time.Second
	var stdout, stderr hookOutput
	// hooks.c:228 only collects stdout for pre-lock.
	if name == "pre-lock" {
		command.Stdout = &stdout
	}
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		// APR reports a failed Unix exec in the child as exit status 255.
		if runtime.GOOS != "windows" && (errors.Is(err, os.ErrPermission) || errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOEXEC)) {
			return "", hookFailure(name, 255, "")
		}
		return "", svn.Wrap(svn.ErrReposBadArgs, fmt.Sprintf("Failed to start '%s' hook", hookPath), err)
	}
	if err := command.Wait(); err != nil {
		// A background child can keep stderr open after the hook exits.
		var exit *exec.ExitError
		if !errors.As(err, &exit) && !errors.Is(err, exec.ErrWaitDelay) {
			return "", svn.Wrap(svn.ErrReposHookFailure, fmt.Sprintf("Failed to collect result of '%s' hook", name), err)
		}
		if !command.ProcessState.Success() {
			return "", hookFailure(name, command.ProcessState.ExitCode(), stderr.buf.String())
		}
	}
	if stdout.overflow {
		return "", &svn.Error{Code: svn.ErrReposHookFailure, Message: "Hook output exceeds size limit"}
	}
	return stdout.buf.String(), nil
}

// Ported from subversion/libsvn_repos/hooks.c (1.15.0): check_hook_result
func hookFailure(name string, code int, stderr string) error {
	action := map[string]string{
		"start-commit":       "Commit",
		"pre-commit":         "Commit",
		"pre-revprop-change": "Revprop change",
		"pre-lock":           "Lock",
		"pre-unlock":         "Unlock",
	}[name]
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
	return &svn.Error{Code: svn.ErrReposHookFailure, Message: message}
}

func (repository *Repository) hookEnvironment(hookName string) ([]string, error) {
	// A nil Cmd.Env inherits the parent environment, as APR does on Windows.
	var environment []string
	if runtime.GOOS != "windows" {
		environment = []string{}
	}
	path := repository.hooksEnv
	if path == "" {
		path = filepath.Join(repository.path, "conf", "hooks-env")
	}
	file, err := os.Open(path) //nolint:gosec // administrator-selected WithHooksEnv path or repository conf/hooks-env
	if errors.Is(err, os.ErrNotExist) {
		return environment, nil
	}
	if err != nil {
		return nil, errctx.Wrap("open hooks environment", err)
	}
	defer file.Close()
	values, err := readHookEnvironment(file, hookName)
	if err != nil {
		return nil, err
	}
	for name, value := range values {
		environment = append(environment, name+"="+value)
	}
	return environment, nil
}

func readHookEnvironment(file *os.File, hookName string) (map[string]string, error) {
	sections := map[string]map[string]string{"default": {}, hookName: {}}
	section := ""
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if line[0] == '[' {
			if end := strings.IndexByte(line, ']'); end >= 0 {
				section = line[1:end]
			}
			continue
		}
		separator := strings.IndexAny(line, "=:")
		if separator <= 0 || sections[section] == nil {
			continue
		}
		sections[section][strings.TrimSpace(line[:separator])] = strings.TrimSpace(line[separator+1:])
	}
	if err := scanner.Err(); err != nil {
		return nil, errctx.Wrap("read hooks environment", err)
	}
	if len(sections[hookName]) == 0 {
		return sections["default"], nil
	}
	return sections[hookName], nil
}
