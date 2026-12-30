//go:build windows || js || wasip1

package fsfs

import "os"

const openRevFileFlags = os.O_RDONLY
