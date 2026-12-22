package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
)

func (cmd *command) patch(ctx context.Context, args []string) error {
	flags := newFlagSet("patch", cmd.stderr)
	var o client.PatchOptions
	flags.IntVar(&o.Strip, "strip", 0, "strip leading path components")
	flags.BoolVar(&o.DryRun, "dry-run", false, "do not modify the working copy")
	flags.BoolVar(&o.ReverseDiff, "reverse-diff", false, "apply in reverse")
	flags.BoolVar(&o.IgnoreWhitespace, "ignore-whitespace", false, "ignore whitespace when matching")
	if err := flags.Parse(args); err != nil {
		return errctx.Wrap("parse patch flags", err)
	}
	if flags.NArg() < 1 || flags.NArg() > 2 {
		return fmt.Errorf("patch requires a patch file and optional working copy directory")
	}
	for _, arg := range flags.Args() {
		if isURL(arg) || strings.HasPrefix(arg, "^/") {
			return &svn.Error{Code: svn.ErrCLArgParsingError, Message: fmt.Sprintf("'%s' is not a local path", arg)}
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
	return errctx.Wrap("apply patch", err)
}

func (cmd *command) patchNotify(n notify.Notify) {
	path := displayPath(n.Path)
	switch n.Action { //nolint:exhaustive // All non-skip, non-hunk notifications use the same two-column patch status.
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
