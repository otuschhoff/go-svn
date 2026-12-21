package svnio

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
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
		if retries == maxWin32Retries || !(errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
			errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
			errors.Is(err, windows.ERROR_DIR_NOT_EMPTY)) {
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
		if retries == maxWin32Retries || !(errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
			errors.Is(err, windows.ERROR_SHARING_VIOLATION)) {
			return data, err
		}
		time.Sleep(delay)
		delay = min(2*delay, maxWin32RetryDelay)
	}
}

func renameOnce(from, to string) error {
	err := os.Rename(from, to)
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) &&
		!errors.Is(err, windows.ERROR_ALREADY_EXISTS) && !errors.Is(err, windows.ERROR_FILE_EXISTS) {
		return err
	}
	info, statErr := os.Lstat(to)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return err
	}
	if info != nil && info.Mode().IsRegular() && info.Mode().Perm()&0200 == 0 {
		if err := os.Chmod(to, 0666); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return os.Rename(from, to)
}
