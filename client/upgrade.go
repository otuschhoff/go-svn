package client

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/wc"
)

// WorkingCopyFormat resolves an explicit or configured compatibility version.
// Zero leaves the format unspecified (in particular, never downgrade on upgrade).
func (client *Client) WorkingCopyFormat(version string) (int, error) {
	if version == "" && client.Callbacks != nil && client.Callbacks.Config != nil {
		version = client.Callbacks.Config.Get("working-copy", "compatible-version", "")
	}
	if version == "" {
		return 0, nil
	}
	parts := strings.Split(version, ".")
	invalid := svn.NewError(svn.ErrMalformedVersionString, fmt.Sprintf("Failed to parse version number string '%s'", version))
	if len(parts) < 2 || len(parts) > 3 {
		return 0, invalid
	}
	var numbers [3]uint64
	for i, part := range parts {
		value, err := strconv.ParseUint(part, 10, 32)
		if err != nil {
			return 0, invalid
		}
		numbers[i] = value
	}
	a, b := numbers[0], numbers[1]
	if a < 1 || a == 1 && b < 8 {
		return 0, svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("Cannot make working copies compatible with the requested version %s; the oldest supported version is 1.8", version))
	}
	if a > 1 || b > 15 {
		return 0, svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("Cannot guarantee working copy compatibility with the requested version %s; the latest supported version is 1.15", version))
	}
	if b == 15 {
		return wc.MaxFormat, nil
	}
	return wc.CurrentFormat, nil
}

// Upgrade converts a working copy to the current format.
func (client *Client) Upgrade(ctx context.Context, targetPath string) error {
	return client.UpgradeTo(ctx, targetPath, "", nil)
}

// UpgradeTo converts a working copy to the format of a Subversion version and reports each path.
func (client *Client) UpgradeTo(ctx context.Context, targetPath, version string, notify func(string, bool)) error {
	format, err := client.WorkingCopyFormat(version)
	if err != nil {
		return err
	}
	return wc.Upgrade(ctx, targetPath, format, client.Callbacks, notify)
}
