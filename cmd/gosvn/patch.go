package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
)

func parseStripCount(value string) (int, error) {
	n, err := parseOptionInt(value)
	if err != nil {
		return 0, svn.Wrap(svn.ErrCLArgParsingError, fmt.Sprintf("Invalid strip count '%s'", value), err)
	}
	if n < 0 {
		return 0, svn.NewError(svn.ErrIncorrectParams, "Argument to --strip must be positive")
	}
	return n, nil
}

func (cmd *command) patch(ctx context.Context, args []string) error {
	flags := newFlagSet("patch", cmd.stderr)
	var o client.PatchOptions
	flags.Func("strip", "strip leading path components", func(value string) error {
		var err error
		o.Strip, err = parseStripCount(value)
		return err
	})
	flags.BoolVar(&o.DryRun, "dry-run", false, "do not modify the working copy")
	flags.BoolVar(&o.ReverseDiff, "reverse-diff", false, "apply in reverse")
	flags.BoolVar(&o.IgnoreWhitespace, "ignore-whitespace", false, "ignore whitespace when matching")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse patch flags: %w", err)
	}
	if flags.NArg() == 0 {
		return svn.ErrCLInsufficientArgs
	}
	if flags.NArg() > 2 {
		return svn.ErrCLArgParsingError
	}
	for _, arg := range flags.Args() {
		if isURL(arg) || strings.HasPrefix(arg, "^/") {
			return svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("'%s' is not a local path", arg))
		}
	}
	target := "."
	if flags.NArg() == 2 {
		target = strings.TrimSuffix(flags.Arg(1), "@")
	}
	count, summary := cmd.conflictSummary()
	o.Notify = func(n notify.Notify) { count(n); cmd.patchNotify(n) }
	err := cmd.client.Patch(ctx, strings.TrimSuffix(flags.Arg(0), "@"), target, o)
	if err == nil {
		summary()
	}
	return err
}

func (cmd *command) patchNotify(n notify.Notify) {
	path := cmd.displayPath(n.Path)
	switch n.Action { //nolint:exhaustive // other actions report a node state
	case notify.ActionSkip:
		switch n.SkipReason {
		case "missing":
			fmt.Fprintf(cmd.stdout, "Skipped missing target: '%s'\n", path)
		case "obstructed":
			fmt.Fprintf(cmd.stdout, "Skipped '%s' -- obstructed by unversioned node\n", path)
		default:
			fmt.Fprintf(cmd.stdout, "Skipped '%s'\n", path)
		}
	case notify.ActionPatchHunk:
		s := "hunk " + n.HunkHeader
		switch n.ContentState {
		case 'G':
			s += " already applied"
		case 'C':
			s = "rejected " + s
		default:
			var details []string
			if n.HunkOffset != 0 || n.HunkFuzz == 0 {
				details = append(details, fmt.Sprintf("offset %d", n.HunkOffset))
			}
			if n.HunkFuzz != 0 {
				details = append(details, fmt.Sprintf("fuzz %d", n.HunkFuzz))
			}
			s = "applied " + s + " with " + strings.Join(details, " and ")
		}
		if n.PropertyName != "" {
			s += " (" + n.PropertyName + ")"
		}
		fmt.Fprintln(cmd.stdout, ">         "+s)
	default:
		fmt.Fprintf(cmd.stdout, "%c%c        %s\n", n.ContentState, n.PropertyState, path)
	}
}
