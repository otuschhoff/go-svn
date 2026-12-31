//go:build gosvn_no_modernc || js || wasip1

package fsfs

import "net/url"

//nolint:gochecknoglobals // stub test hook when built without modernc.org/sqlite
var repCacheVFSTestHook func(cleanName string, isMainDB bool) func()

func applyDefaultRepCacheVFS(_ *url.URL, _ string) error { return nil }
