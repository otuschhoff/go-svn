package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/svn"
)

func (cmd *command) viewspec(ctx context.Context, targets []string, format string) error {
	if len(targets) != 1 || isURL(targets[0]) {
		return svn.ErrCLArgParsingError
	}
	target := targets[0]
	visit := func(i client.LayoutItem) error {
		url := "^/" + strings.TrimPrefix(strings.TrimPrefix(i.URL, i.RepositoryRoot), "/")
		rev := fmt.Sprintf("@%d", i.Revision)
		if format == "classic" {
			return cmd.classicViewItem(i, url, rev)
		}
		return cmd.svn11ViewItem(i, target, url, rev)
	}
	return cmd.client.Layout(ctx, target, visit) //nolint:wrapcheck // Layout forwards the view writer's error unchanged.
}

func (cmd *command) classicViewItem(i client.LayoutItem, url, rev string) error {
	suffix := ""
	if i.DepthChanged || i.Path == "" {
		suffix = map[svn.Depth]string{svn.DepthInfinity: "/**", svn.DepthImmediates: "/*", svn.DepthFiles: "/~", svn.DepthExclude: "!"}[i.Depth]
	}
	if !i.RevisionChanged {
		rev = ""
	}
	if i.Path == "" {
		fmt.Fprintf(cmd.stdout, "Format: 2\nUrl: %s\nRevision: %d\n\n", i.URL, i.Revision)
		if i.Depth == svn.DepthEmpty {
			return nil
		}
		suffix = strings.TrimPrefix(suffix, "/")
	}
	if i.NotPresent {
		rev = "@0"
	}
	if !i.Switched {
		url = ""
	}
	_, err := fmt.Fprintf(cmd.stdout, "%s%s %s%s\n", i.Path, suffix, url, rev)
	return err //nolint:wrapcheck // Preserve the output writer error for the layout callback.
}

func (cmd *command) svn11ViewItem(i client.LayoutItem, target, url, rev string) error {
	action, depth, arg := "svn update", "", ""
	if i.DepthChanged {
		depth = " --set-depth=" + i.Depth.String()
	}
	switch {
	case i.Path == "":
		action = "svn checkout"
		arg = " " + i.URL + rev
		if i.Depth != svn.DepthInfinity {
			depth = " --depth=" + i.Depth.String()
		}
	case i.NotPresent:
		arg = " -r0"
	case i.Switched:
		action = "svn switch"
		arg = " " + url + rev
	case i.RevisionChanged:
		arg = fmt.Sprintf(" -r%d", i.Revision)
	}
	_, err := fmt.Fprintf(cmd.stdout, "%s%-23s%-10s %s\n", action, depth, arg, filepath.Join(target, i.Path))
	return err //nolint:wrapcheck // Preserve the output writer error for the layout callback.
}
