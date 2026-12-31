//go:build gosvn_no_modernc || js || wasip1

package fsfs

import "net/url"

//nolint:gochecknoglobals // stub test hook when built without modernc.org/sqlite
var repCacheVFSTestHook func(cleanName string, isMainDB bool) func()

func normalizeSQLiteURIPath(name string) string {
	if len(name) >= 3 && (name[0] == '/' || name[0] == '\\') &&
		((name[1] >= 'A' && name[1] <= 'Z') || (name[1] >= 'a' && name[1] <= 'z')) &&
		name[2] == ':' {
		return name[1:]
	}
	return name
}

func registerRepCacheTarget(_ *url.URL, driverName, _ string) (string, func(), error) {
	return "driver:" + driverName, func() {}, nil
}
