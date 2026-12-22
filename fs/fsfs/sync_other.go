//go:build !darwin

package fsfs

import (
	"os"

	"github.com/otuschhoff/go-svn/internal/errctx"
)

func syncFile(f *os.File) error { return errctx.Wrap("sync FSFS file", f.Sync()) }
