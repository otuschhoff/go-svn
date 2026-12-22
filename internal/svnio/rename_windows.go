// Package svnio implements Subversion's platform-specific file operations.
package svnio

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"

	"github.com/otuschhoff/go-svn/internal/errctx"
)

const (
	maxWin32Retries    = 100
	maxWin32RetryDelay = 128 * time.Millisecond
)

// libsvn_subr/io.c:92-138,4533-4614. Never unlink the destination first.
func Rename(from, to string) error {
	delay := time.Millisecond
	for retries := 0; ; retries++ {
		err := renameOnce(from, to)
		if retries == maxWin32Retries || !sharingConflict(err) && !errors.Is(err, windows.ERROR_DIR_NOT_EMPTY) {
			return err
		}
		time.Sleep(delay)
		delay = min(2*delay, maxWin32RetryDelay)
	}
}

// ReadFile retries transient sharing/access errors while another writer
// replaces a small metadata file (such as db/current) (libsvn_subr/io.c:92-138).
func ReadFile(path string) ([]byte, error) {
	delay := time.Millisecond
	for retries := 0; ; retries++ {
		data, err := os.ReadFile(path) //nolint:gosec // callers pass validated repository paths
		if retries == maxWin32Retries || !sharingConflict(err) {
			return data, errctx.Wrap("read repository metadata", err)
		}
		time.Sleep(delay)
		delay = min(2*delay, maxWin32RetryDelay)
	}
}

func sharingConflict(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}

func renameOnce(from, to string) error {
	err := os.Rename(from, to)
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) &&
		!errors.Is(err, windows.ERROR_ALREADY_EXISTS) && !errors.Is(err, windows.ERROR_FILE_EXISTS) {
		return errctx.Wrap("rename file", err)
	}
	info, statErr := os.Lstat(to)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return errctx.Wrap("rename file", err)
	}
	if info != nil && info.Mode().IsRegular() && info.Mode().Perm()&0o200 == 0 {
		if chmodErr := os.Chmod(to, 0o600); chmodErr != nil && !errors.Is(chmodErr, os.ErrNotExist) {
			return errctx.Wrap("clear read-only attribute", chmodErr)
		}
	}
	return errctx.Wrap("replace destination", os.Rename(from, to))
}
