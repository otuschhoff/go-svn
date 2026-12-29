package svnio

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

const (
	maxWin32Retries    = 100
	maxWin32RetryDelay = 128 * time.Millisecond
)

// Rename atomically replaces to with from, retrying transient sharing errors.
// libsvn_subr/io.c:92-138,4533-4614. Never unlink the destination first.
func Rename(from, to string) error {
	return renameWithDone(nil, nil, func() error { return renameOnce(from, to) })
}

// RenameContext atomically replaces to with from, retrying transient sharing
// errors until ctx is canceled or the retry budget is exhausted.
func RenameContext(ctx context.Context, from, to string) error {
	return renameContext(ctx, func() error { return renameOnce(from, to) })
}

func renameContext(ctx context.Context, attempt func() error) error {
	if ctx == nil {
		return renameWithDone(nil, nil, attempt)
	}
	return renameWithDone(ctx.Done(), ctx.Err, attempt)
}

func renameWithDone(done <-chan struct{}, ctxErr func() error, attempt func() error) error {
	delay := time.Millisecond
	for retries := 0; ; retries++ {
		if ctxErr != nil {
			if err := ctxErr(); err != nil {
				return err
			}
		}
		err := attempt()
		if err == nil || retries == maxWin32Retries || !isTransient(err) && !errors.Is(err, windows.ERROR_DIR_NOT_EMPTY) {
			return err
		}
		timer := time.NewTimer(delay)
		select {
		case <-done:
			timer.Stop()
			return ctxErr()
		case <-timer.C:
		}
		delay = min(2*delay, maxWin32RetryDelay)
	}
}

// ReadFile retries transient sharing/access errors while another writer
// replaces a small metadata file (such as db/current) (libsvn_subr/io.c:92-138).
func ReadFile(path string) ([]byte, error) {
	return ReadFileLimit(path, 0)
}

// ReadFileLimit reads path up to maxBytes (unlimited when maxBytes <= 0),
// retrying transient sharing/access errors on Windows.
func ReadFileLimit(path string, maxBytes int64) ([]byte, error) {
	data, _, err := readFileLimitWin32(path, maxBytes, false)
	return data, err
}

// ReadFileLimitWithInfo reads path up to maxBytes together with os.FileInfo
// captured from the same open file descriptor, retrying transient sharing/access
// errors on Windows.
func ReadFileLimitWithInfo(path string, maxBytes int64) ([]byte, os.FileInfo, error) {
	return readFileLimitWin32(path, maxBytes, true)
}

func readFileLimitWin32(path string, maxBytes int64, wantInfo bool) ([]byte, os.FileInfo, error) {
	delay := time.Millisecond
	for retries := 0; ; retries++ {
		data, info, err := readFileBounded(path, maxBytes, wantInfo)
		if err == nil {
			return data, info, nil
		}
		if retries == maxWin32Retries || !isTransient(err) {
			return nil, nil, fmt.Errorf("read %s: %w", path, err)
		}
		time.Sleep(delay)
		delay = min(2*delay, maxWin32RetryDelay)
	}
}

func isTransient(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}

func renameOnce(from, to string) error {
	err := os.Rename(from, to)
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) &&
		!errors.Is(err, windows.ERROR_ALREADY_EXISTS) && !errors.Is(err, windows.ERROR_FILE_EXISTS) {
		return err //nolint:wrapcheck // *os.LinkError already names the operation and both paths.
	}
	info, statErr := os.Lstat(to)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return err //nolint:wrapcheck // *os.LinkError already names the operation and both paths.
	}
	if info != nil && info.Mode().IsRegular() && info.Mode().Perm()&0o200 == 0 {
		if err := os.Chmod(to, 0o666); err != nil && !errors.Is(err, os.ErrNotExist) { //nolint:gosec // Clears the read-only attribute so that the file can be replaced.
			return fmt.Errorf("make %s writable: %w", to, err)
		}
	}
	return os.Rename(from, to) //nolint:wrapcheck // *os.LinkError already names the operation and both paths.
}
