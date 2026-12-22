package fsfs

import (
	"os"

	"golang.org/x/sys/unix"

	"github.com/otuschhoff/go-svn/internal/errctx"
)

// Match APR's fsync rather than forcing a drive-wide F_FULLFSYNC for every txn file.
func syncFile(f *os.File) error {
	for {
		err := unix.Fsync(int(f.Fd()))
		if err != unix.EINTR {
			return errctx.Wrap("sync repository file", err)
		}
	}
}
