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
	return cmd.client.Layout(ctx, target, func(i client.LayoutItem) error {
		if format == "classic" {
			return cmd.printClassicItem(i)
		}
		return cmd.printLayoutCommand(target, i)
	})
}

func layoutURL(i client.LayoutItem) string {
	return "^/" + strings.TrimPrefix(strings.TrimPrefix(i.URL, i.RepositoryRoot), "/")
}

func (cmd *command) printClassicItem(i client.LayoutItem) error {
	url, rev, suffix := "", "", ""
	if i.DepthChanged || i.Path == "" {
		suffix = map[svn.Depth]string{svn.DepthInfinity: "/**", svn.DepthImmediates: "/*", svn.DepthFiles: "/~", svn.DepthExclude: "!"}[i.Depth]
	}
	if i.RevisionChanged {
		rev = fmt.Sprintf("@%d", i.Revision)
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
	if i.Switched {
		url = layoutURL(i)
	}
	_, err := fmt.Fprintf(cmd.stdout, "%s%s %s%s\n", i.Path, suffix, url, rev)
	return err
}

// printLayoutCommand prints the svn command that recreates i below target.
func (cmd *command) printLayoutCommand(target string, i client.LayoutItem) error {
	action, depth, arg := "svn update", "", ""
	if i.DepthChanged {
		depth = " --set-depth=" + i.Depth.String()
	}
	switch {
	case i.Path == "":
		action = "svn checkout"
		arg = fmt.Sprintf(" %s@%d", i.URL, i.Revision)
		if i.Depth != svn.DepthInfinity {
			depth = " --depth=" + i.Depth.String()
		}
	case i.NotPresent:
		arg = " -r0"
	case i.Switched:
		action = "svn switch"
		arg = fmt.Sprintf(" %s@%d", layoutURL(i), i.Revision)
	case i.RevisionChanged:
		arg = fmt.Sprintf(" -r%d", i.Revision)
	}
	_, err := fmt.Fprintf(cmd.stdout, "%s%-23s%-10s %s\n", action, depth, arg, filepath.Join(target, i.Path))
	return err
}
