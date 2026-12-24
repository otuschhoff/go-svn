package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"golang.org/x/term"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/internal/cmdsplit"
	"github.com/otuschhoff/go-svn/internal/diff"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/wc"
)

const (
	maxInteractiveDiffBytes = 16 << 20
	conflictLocalMovedAway  = "local-moved-away"
)

func (cmd *command) isInteractive() (bool, error) {
	if cmd.global.nonInteractive {
		return false, nil
	}
	input, _ := cmd.stdin.(*os.File)
	isTTY := input != nil && term.IsTerminal(int(input.Fd()))
	if !cmd.global.forceInteractive && !isTTY {
		return false, nil
	}
	enabled, err := cmd.client.Callbacks.Config.GetBool("miscellany", "interactive-conflicts", true)
	if err != nil {
		return false, fmt.Errorf("read interactive-conflicts: %w", err)
	}
	return enabled, nil
}

func (cmd *command) resolveInteractive(ctx context.Context, targets []string, depth svn.Depth) error {
	if cmd.answers == nil {
		cmd.answers = bufio.NewReader(cmd.stdin)
	}
	resolver := &interactiveResolver{cmd: cmd, reader: cmd.answers}
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := cmd.client.ResolveConflicts(ctx, target, depth, resolver.resolve); err != nil {
			return err
		}
	}
	return nil
}

type interactiveResolver struct {
	cmd         *command
	reader      *bufio.Reader
	postponeAll bool
}

func (r *interactiveResolver) resolve(ctx context.Context, d client.ConflictDescription) (wc.ConflictChoice, error) {
	if err := ctx.Err(); err != nil {
		return wc.ConflictPostpone, err
	}
	if r.postponeAll {
		return wc.ConflictPostpone, nil
	}
	r.printHeader(d)
	for {
		if err := ctx.Err(); err != nil {
			return wc.ConflictPostpone, err
		}
		r.printPrompt(d)
		r.cmd.flushStdout()
		line, err := r.reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return wc.ConflictPostpone, fmt.Errorf("read conflict choice: %w", err)
		}
		choice := strings.ToLower(strings.TrimSpace(line))
		if choice == "" && errors.Is(err, io.EOF) {
			return wc.ConflictPostpone, nil
		}
		resolved, done, actionErr := r.handleChoice(ctx, d, choice)
		if actionErr != nil {
			return wc.ConflictPostpone, actionErr
		}
		if done {
			return resolved, nil
		}
		if errors.Is(err, io.EOF) {
			return wc.ConflictPostpone, nil
		}
	}
}

func (r *interactiveResolver) printHeader(d client.ConflictDescription) {
	out := r.cmd.stdout
	path := displayPath(d.Path)
	switch {
	case d.Tree:
		fmt.Fprintf(out, "Tree conflict on '%s':\n   %s upon %s\n", path, d.LocalChange, d.IncomingChange)
	case d.Property && !d.Text:
		fmt.Fprintf(out, "Conflict for properties discovered on '%s'.\n", path)
	default:
		fmt.Fprintf(out, "Conflict discovered in file '%s'.\n", path)
	}
}

func (r *interactiveResolver) printPrompt(d client.ConflictDescription) {
	out := r.cmd.stdout
	switch {
	case d.Tree:
		if d.LocalChange == conflictLocalMovedAway {
			fmt.Fprint(out, "Select: (p) postpone, (r) mark resolved, (mc) update move destination, (q) postpone all, (s) show all options: ")
			return
		}
		fmt.Fprint(out, "Select: (p) postpone, (r) mark resolved, (q) postpone all, (s) show all options: ")
	case d.Property && !d.Text:
		fmt.Fprint(out, "Select: (p) postpone, (r) mark resolved, (mf) my version, (tf) their version, (base) base version, (q) postpone all, (s) show all options: ")
	default:
		fmt.Fprint(out, "Select: (p) postpone, (df) show diff, (e) edit file, (m) merge, (r) mark resolved, (mc) my side of conflict, (tc) their side of conflict, (mf) my full file, (tf) their full file, (base) base file, (q) postpone all, (s) show all options: ")
	}
}

func (r *interactiveResolver) handleChoice(ctx context.Context, d client.ConflictDescription, choice string) (wc.ConflictChoice, bool, error) {
	switch choice {
	case "p", "postpone":
		return wc.ConflictPostpone, true, nil
	case "q", "quit":
		r.postponeAll = true
		return wc.ConflictPostpone, true, nil
	case "r", "resolved", "working":
		return wc.ConflictWorking, true, nil
	case "s", "h", "?":
		r.printHelp(d)
		return wc.ConflictPostpone, false, nil
	case "mf", "mine-full", "tf", "theirs-full", "mc", "mine-conflict", "tc", "theirs-conflict", "base":
		return r.resolveDirectChoice(d, choice)
	case "df", "diff-full":
		return r.showDiff(ctx, d)
	case "e", "edit":
		return r.editConflictFile(ctx, d)
	case "m", "merge", "l", "launch":
		return r.launchMergeTool(ctx, d)
	default:
		fmt.Fprintf(r.cmd.stderr, "Unrecognized option %q; type 's' for options.\n", choice)
		return wc.ConflictPostpone, false, nil
	}
}

func (r *interactiveResolver) resolveDirectChoice(d client.ConflictDescription, choice string) (wc.ConflictChoice, bool, error) {
	switch choice {
	case "mf", "mine-full":
		if d.Tree {
			fmt.Fprintln(r.cmd.stderr, "Option 'mf' is not applicable to tree conflicts.")
			return wc.ConflictPostpone, false, nil
		}
		return wc.ConflictMine, true, nil
	case "tf", "theirs-full":
		if d.Tree {
			fmt.Fprintln(r.cmd.stderr, "Option 'tf' is not applicable to tree conflicts.")
			return wc.ConflictPostpone, false, nil
		}
		return wc.ConflictTheirs, true, nil
	case "base":
		if d.Tree {
			fmt.Fprintln(r.cmd.stderr, "Option 'base' is not applicable to tree conflicts.")
			return wc.ConflictPostpone, false, nil
		}
		return wc.ConflictBase, true, nil
	case "mc", "mine-conflict":
		if !d.Text && (!d.Tree || d.LocalChange != conflictLocalMovedAway) {
			fmt.Fprintln(r.cmd.stderr, "Option 'mc' is not applicable to this conflict.")
			return wc.ConflictPostpone, false, nil
		}
		return wc.ConflictMineConflict, true, nil
	case "tc", "theirs-conflict":
		if !d.Text {
			fmt.Fprintln(r.cmd.stderr, "Option 'tc' is not applicable to this conflict.")
			return wc.ConflictPostpone, false, nil
		}
		return wc.ConflictTheirsConflict, true, nil
	default:
		return wc.ConflictPostpone, false, nil
	}
}

func (r *interactiveResolver) showDiff(ctx context.Context, d client.ConflictDescription) (wc.ConflictChoice, bool, error) {
	if !d.Text || d.BasePath == "" {
		fmt.Fprintln(r.cmd.stderr, "Diff is only available for text conflicts with a base file.")
		return wc.ConflictPostpone, false, nil
	}
	oldData, err := readBoundedConflictFile(d.BasePath)
	if err != nil {
		fmt.Fprintf(r.cmd.stderr, "Unable to read base file: %v\n", err)
		return wc.ConflictPostpone, false, nil
	}
	newData, err := readBoundedConflictFile(d.Path)
	if err != nil {
		fmt.Fprintf(r.cmd.stderr, "Unable to read working file: %v\n", err)
		return wc.ConflictPostpone, false, nil
	}
	if err := diff.WriteUnified(ctx, r.cmd.stdout, oldData, newData, displayPath(d.BasePath), displayPath(d.Path), diff.Options{}, nil); err != nil {
		return wc.ConflictPostpone, false, err
	}
	return wc.ConflictPostpone, false, nil
}

func (r *interactiveResolver) editConflictFile(ctx context.Context, d client.ConflictDescription) (wc.ConflictChoice, bool, error) {
	if !d.Text {
		fmt.Fprintln(r.cmd.stderr, "Editing is only available for text conflicts.")
		return wc.ConflictPostpone, false, nil
	}
	editor := firstNonempty(r.cmd.global.editor, os.Getenv("SVN_EDITOR"), os.Getenv("VISUAL"), os.Getenv("EDITOR"))
	parts, err := cmdsplit.Split(editor)
	if err != nil || len(parts) == 0 {
		fmt.Fprintln(r.cmd.stderr, "No editor configured; set --editor-cmd or SVN_EDITOR.")
		return wc.ConflictPostpone, false, nil //nolint:nilerr // interactive prompt displays editor misconfiguration and re-prompts
	}
	process := exec.CommandContext(ctx, parts[0], append(parts[1:], d.Path)...) //nolint:gosec // user-configured editor command
	process.Stdin, process.Stdout, process.Stderr = r.cmd.stdin, r.cmd.stdout, r.cmd.stderr
	if runErr := process.Run(); runErr != nil {
		fmt.Fprintf(r.cmd.stderr, "Editor exited with error: %v\n", runErr)
	}
	return wc.ConflictPostpone, false, nil
}

func (r *interactiveResolver) launchMergeTool(ctx context.Context, d client.ConflictDescription) (wc.ConflictChoice, bool, error) {
	if !d.Text {
		fmt.Fprintln(r.cmd.stderr, "Merge tool is only available for text conflicts.")
		return wc.ConflictPostpone, false, nil
	}
	parts, args, skip, err := r.cmd.externalConflictTool(&d, "launch")
	if err != nil {
		fmt.Fprintf(r.cmd.stderr, "%v\n", err)
		return wc.ConflictPostpone, false, nil
	}
	if skip {
		fmt.Fprintln(r.cmd.stderr, "Merge tool is not applicable to this conflict.")
		return wc.ConflictPostpone, false, nil
	}
	process := exec.CommandContext(ctx, parts[0], append(parts[1:], args...)...) //nolint:gosec // user-configured SVN_MERGE tool
	process.Stdin, process.Stdout, process.Stderr = r.cmd.stdin, r.cmd.stdout, r.cmd.stderr
	if runErr := process.Run(); runErr != nil {
		fmt.Fprintf(r.cmd.stderr, "Merge tool exited with error: %v\n", runErr)
		return wc.ConflictPostpone, false, nil
	}
	return wc.ConflictWorking, true, nil
}

func (r *interactiveResolver) printHelp(d client.ConflictDescription) {
	out := r.cmd.stdout
	fmt.Fprintln(out, "  (p)    postpone        - mark the conflict to be resolved later")
	fmt.Fprintln(out, "  (r)    mark resolved   - accept current working copy state")
	if d.Text {
		fmt.Fprintln(out, "  (df)   show diff       - show unified diff between base and working file")
		fmt.Fprintln(out, "  (e)    edit file       - change merged file in an editor")
		fmt.Fprintln(out, "  (m)    merge           - launch external merge tool")
		fmt.Fprintln(out, "  (mc)   mine-conflict   - accept my version for all conflicts (same)")
		fmt.Fprintln(out, "  (tc)   theirs-conflict - accept their version for all conflicts (same)")
	}
	if !d.Tree {
		fmt.Fprintln(out, "  (mf)   mine-full       - accept my version of entire file/properties")
		fmt.Fprintln(out, "  (tf)   theirs-full     - accept their version of entire file/properties")
		fmt.Fprintln(out, "  (base) base            - accept base version")
	} else if d.LocalChange == conflictLocalMovedAway {
		fmt.Fprintln(out, "  (mc)   mine-conflict   - apply incoming changes to move destination")
	}
	fmt.Fprintln(out, "  (q)    postpone all    - postpone all remaining conflicts")
	fmt.Fprintln(out, "  (s)    show all        - show this help")
}

func readBoundedConflictFile(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // conflict marker path from working copy database
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxInteractiveDiffBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(data) > maxInteractiveDiffBytes {
		return nil, fmt.Errorf("file %s exceeds %d byte interactive diff limit", path, maxInteractiveDiffBytes)
	}
	return data, nil
}

// flushStdout keeps the order of the output when a prompt or a warning follows.
func (cmd *command) flushStdout() {
	if flusher, ok := cmd.stdout.(interface{ Flush() error }); ok {
		_ = flusher.Flush()
	}
}
