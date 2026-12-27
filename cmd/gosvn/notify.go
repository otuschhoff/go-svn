package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
)

// displayPath formats path relative to the working directory without
// synthesizing "../" segments (matching svn_cl__local_style_skip_ancestor).
func displayPath(path string) string {
	return displayPathFrom("", path)
}

func (cmd *command) displayPath(path string) string {
	if cmd == nil {
		return displayPathFrom("", path)
	}
	return displayPathFrom(cmd.cwd, path)
}

func displayPathFrom(cwd, path string) string {
	if path == "" {
		return "."
	}
	if !filepath.IsAbs(path) {
		if strings.Contains(path, "://") {
			return path
		}
		return filepath.Clean(path)
	}
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return path
		}
	}
	rel, err := filepath.Rel(cwd, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return path
	}
	return rel
}

func (cmd *command) notify(event notify.Notify) {
	event.Path = cmd.notifyPath(event.Path)
	switch event.Action { //nolint:exhaustive // only these actions change the working copy
	case notify.ActionUpdateAdd, notify.ActionUpdateDelete, notify.ActionUpdateUpdate, notify.ActionUpdateReplace, notify.ActionUpdateShadowed:
		cmd.updateChanged = true
	}
	if event.Copied && event.Kind == svn.NodeDir && (event.Action == notify.ActionCommitAdded || event.Action == notify.ActionCommitReplaced) && cmd.shallowCopyDepth >= svn.DepthEmpty && cmd.shallowCopyDepth < svn.DepthInfinity {
		defer fmt.Fprintf(cmd.stdout, "%s: The depth of this commit is '%s', but copies are always performed recursively in the repository.\n", diagnosticName(), cmd.shallowCopyDepth)
		cmd.shallowCopyDepth = svn.DepthInfinity
	}
	switch event.Action { //nolint:exhaustive // the other actions print nothing
	case notify.ActionUpdateBrokenLock:
		fmt.Fprintf(cmd.stdout, "B    %s\n", event.Path)
	case notify.ActionURLRedirect:
		fmt.Fprintf(cmd.stdout, "Redirecting to URL '%s':\n", event.Path)
	case notify.ActionUpdateShadowed:
		fmt.Fprintf(cmd.stdout, "   %c %s\n", event.ContentState, event.Path)
	case notify.ActionMoveBroken:
		fmt.Fprintf(cmd.stdout, "Breaking move with source path '%s'\n", event.Path)
	case notify.ActionResolvedTree:
		fmt.Fprintf(cmd.stdout, "Tree conflict at '%s' marked as resolved.\n", event.Path)
	case notify.ActionResolvedText:
		fmt.Fprintf(cmd.stdout, "Merge conflicts in '%s' marked as resolved.\n", event.Path)
	case notify.ActionResolved:
		fmt.Fprintf(cmd.stdout, "Resolved conflicted state of '%s'\n", event.Path)
	case notify.ActionForeignCopyBegin:
		fmt.Fprintf(cmd.stdout, "--- Copying from foreign repository URL '%s':\n", event.Path)
	case notify.ActionRestore:
		fmt.Fprintf(cmd.stdout, "Restored '%s'\n", event.Path)
	case notify.ActionCommitCopied:
		fmt.Fprintf(cmd.stdout, "Adding copy of        %s\n", event.Path)
	case notify.ActionFailedExternal:
		cmd.warnExternal(event)
	case notify.ActionExternalBegin:
		cmd.inExternal = true
		fmt.Fprintf(cmd.stdout, "\nFetching external item into '%s':\n", event.Path)
	case notify.ActionExternalEnd:
		cmd.printExternalEnd(event)
	case notify.ActionUpdateCompleted:
		cmd.printExported(event.Revision)
	case notify.ActionExternalRemoved:
		cmd.updateChanged = true
		if code, _ := svn.ErrorCode(event.Error); code == svn.ErrWCLocked {
			fmt.Fprintf(cmd.stdout, "Removed external '%s': %s\n", event.Path, errorText(event.Error)) // as svn says, it is still there
			return
		}
		fmt.Fprintf(cmd.stdout, "Removed external '%s'\n", event.Path)
		if event.Error != nil {
			fmt.Fprintf(cmd.stdout, "Left local modifications as '%s'\n", event.Path)
		}
	case notify.ActionUpdateAdd:
		fmt.Fprintf(cmd.stdout, "A    %s\n", event.Path)
	case notify.ActionUpdateDelete:
		fmt.Fprintf(cmd.stdout, "D    %s\n", event.Path)
	case notify.ActionUpdateUpdate:
		cmd.printUpdated(event)
	case notify.ActionUpdateReplace:
		fmt.Fprintf(cmd.stdout, "R    %s\n", event.Path)
	case notify.ActionCommitAdded, notify.ActionCommitDeleted, notify.ActionCommitModified, notify.ActionCommitReplaced:
		cmd.printCommitNode(event)
	case notify.ActionCommitPostfixTxdelta:
		if !event.Revision.IsValid() {
			cmd.commitDeltas++
		}
	case notify.ActionCommitFinalizing:
		// The WC editor streams deltas inline; svn prints them after all nodes.
		if cmd.commitDeltas > 0 {
			fmt.Fprintf(cmd.stdout, "Transmitting file data %sdone\n", strings.Repeat(".", cmd.commitDeltas))
			cmd.commitDeltas = 0
		}
		fmt.Fprintln(cmd.stdout, "Committing transaction...")
	case notify.ActionCommitCompleted:
		fmt.Fprintf(cmd.stdout, "Committed revision %d.\n", event.Revision)
	case notify.ActionPropertyAdded, notify.ActionPropertyModified:
		fmt.Fprintf(cmd.stdout, "property '%s' set on '%s'\n", event.PropertyName, event.Path)
	case notify.ActionPropertyDeletedNonexistent:
		fmt.Fprintf(cmd.stdout, "Attempting to delete nonexistent property '%s' on '%s'\n", event.PropertyName, event.Path)
	case notify.ActionPropertyDeleted:
		fmt.Fprintf(cmd.stdout, "property '%s' deleted from '%s'.\n", event.PropertyName, event.Path)
	case notify.ActionRevisionPropertySet:
		fmt.Fprintf(cmd.stdout, "property '%s' set on repository revision %d\n", event.PropertyName, event.Revision)
	case notify.ActionRevisionPropertyDeleted:
		fmt.Fprintf(cmd.stdout, "property '%s' deleted from repository revision %d\n", event.PropertyName, event.Revision)
	case notify.ActionLocked:
		if event.Lock != nil {
			fmt.Fprintf(cmd.stdout, "'%s' locked by user '%s'.\n", event.Path, event.Lock.Owner)
		} else {
			fmt.Fprintf(cmd.stdout, "'%s' locked by user.\n", event.Path)
		}
	case notify.ActionUnlocked:
		fmt.Fprintf(cmd.stdout, "'%s' unlocked.\n", event.Path)
	case notify.ActionChangelistSet:
		fmt.Fprintf(cmd.stdout, "A [%s] %s\n", event.Changelist, event.Path)
	case notify.ActionChangelistClear:
		fmt.Fprintf(cmd.stdout, "D [%s] %s\n", event.Changelist, event.Path)
	case notify.ActionTreeConflict:
		fmt.Fprintf(cmd.stdout, "   C %s\n", event.Path)
	case notify.ActionSkip:
		cmd.printSkipped(event)
	case notify.ActionMergeElide:
		fmt.Fprintf(cmd.stdout, "--- Eliding mergeinfo from '%s':\n", event.Path)
	case notify.ActionMergeBegin, notify.ActionForeignMergeBegin, notify.ActionMergeRecordBegin:
		cmd.printMergeBegin(event)
	}
}

// notifyPath shows paths of a commit relative to its base directory.
func (cmd *command) notifyPath(path string) string {
	if cmd.commitBase != "" && filepath.IsAbs(path) {
		if rel, err := filepath.Rel(cmd.commitBase, path); err == nil && filepath.IsLocal(rel) {
			path = rel
		}
	}
	return cmd.displayPath(path)
}

// warnExternal matches svn 1.15.0 (subversion/svn/notify.c): inExternal stays
// true across a nested locked ActionExternalRemoved, so a locked child external
// dropped during a parent update omits W205011 for the child (printing only
// W155004), whereas a direct update of the outer external prints W205011.
func (cmd *command) warnExternal(event notify.Notify) {
	code := errorCode(event.Error)
	fetching := cmd.inExternal
	cmd.inExternal = false
	if cmd.exporting || fetching && code == int(svn.ErrWCLocked) {
		defer fmt.Fprintln(cmd.stdout)
	} else if code != int(svn.ErrWCBadPath) && code != int(svn.ErrWCPathFound) {
		fmt.Fprintf(cmd.stderr, "%s: warning: W205011: Error handling externals definition for '%s':\n", diagnosticName(), event.Path)
	}
	fmt.Fprintf(cmd.stderr, "%s: warning: W%06d: %s\n", diagnosticName(), code, errorText(event.Error))
}

// printExported reports the end of an export. The other commands print their own line.
func (cmd *command) printExported(revision svn.Revnum) {
	switch {
	case !cmd.exporting:
	case revision.IsValid():
		fmt.Fprintf(cmd.stdout, "Exported revision %d.\n", revision)
	default:
		fmt.Fprintln(cmd.stdout, "Export complete.")
	}
}

func (cmd *command) printExternalEnd(event notify.Notify) {
	cmd.inExternal = false
	switch {
	case cmd.exporting && event.Revision.IsValid():
		fmt.Fprintf(cmd.stdout, "Exported external at revision %d.\n\n", event.Revision)
	case cmd.exporting:
		fmt.Fprint(cmd.stdout, "External export complete.\n\n")
	case event.Copied || cmd.checkingOut:
		fmt.Fprintf(cmd.stdout, "Checked out external at revision %d.\n\n", event.Revision)
	case cmd.updateChanged:
		fmt.Fprintf(cmd.stdout, "Updated external to revision %d.\n\n", event.Revision)
	default:
		fmt.Fprintf(cmd.stdout, "External at revision %d.\n\n", event.Revision)
	}
	cmd.updateChanged = false
}

func (cmd *command) printUpdated(event notify.Notify) {
	text, prop := event.ContentState, event.PropertyState
	if text == 0 && prop == 0 {
		text = 'U'
	}
	if text == 0 {
		text = ' '
	}
	if prop == 0 {
		prop = ' '
	}
	fmt.Fprintf(cmd.stdout, "%c%c   %s\n", text, prop, event.Path)
}

// printCommitted reports a commit of URLs. Its other lines come from notify.
func (cmd *command) printCommitted(info *ra.CommitInfo) {
	if info == nil {
		return
	}
	fmt.Fprintf(cmd.stdout, "Committed revision %d.\n", info.Revision)
	cmd.warnPostCommit(info)
}

func (cmd *command) warnPostCommit(info *ra.CommitInfo) {
	if info != nil && info.PostCommitError != "" {
		fmt.Fprintf(cmd.stdout, "\nWarning: %s\n", info.PostCommitError)
	}
}

// printCommitNode reports a committed node. Revision 0 marks a node scheduled by a local command.
func (cmd *command) printCommitNode(event notify.Notify) {
	copied := event.Copied && cmd.copyToURL
	switch event.Action { //nolint:exhaustive // notify passes only these actions
	case notify.ActionCommitAdded:
		cmd.printAdded(event)
	case notify.ActionCommitDeleted:
		switch {
		case copied:
			fmt.Fprintf(cmd.stdout, "Deleting copy of      %s\n", event.Path)
		case event.Revision == 0:
			fmt.Fprintf(cmd.stdout, "D         %s\n", event.Path)
		case !event.Revision.IsValid():
			fmt.Fprintf(cmd.stdout, "Deleting       %s\n", event.Path)
		}
	case notify.ActionCommitModified:
		switch {
		case copied:
			fmt.Fprintf(cmd.stdout, "Sending copy of       %s\n", event.Path)
		case !event.Revision.IsValid():
			fmt.Fprintf(cmd.stdout, "Sending        %s\n", event.Path)
		}
	case notify.ActionCommitReplaced:
		if copied {
			fmt.Fprintf(cmd.stdout, "Replacing copy of     %s\n", event.Path)
		} else {
			fmt.Fprintf(cmd.stdout, "Replacing      %s\n", event.Path)
		}
	}
}

func (cmd *command) printAdded(event notify.Notify) {
	label := "Adding"
	if event.Revision == 0 {
		label = "A"
	} else if event.Revision.IsValid() {
		return
	}
	gap := "         "
	if props.IsBinaryMIMEType(event.MimeType) {
		gap = "  (bin)  "
	}
	fmt.Fprintf(cmd.stdout, "%s%s%s\n", label, gap, event.Path)
}

func (cmd *command) printSkipped(event notify.Notify) {
	if event.SkipReason != "" {
		fmt.Fprintf(cmd.stdout, "Skipped '%s' -- %s\n", event.Path, event.SkipReason)
		return
	}
	switch event.ContentState {
	case 'W':
		fmt.Fprintf(cmd.stdout, "Skipped '%s' -- An obstructing working copy was found\n", event.Path)
	case '!':
		fmt.Fprintf(cmd.stdout, "Skipped missing target: '%s'\n", event.Path)
	case '~':
		fmt.Fprintf(cmd.stdout, "Skipped '%s' -- obstructed by unversioned node\n", event.Path)
	case 'C':
		fmt.Fprintf(cmd.stdout, "Skipped '%s' -- Node remains in conflict\n", event.Path)
	default:
		fmt.Fprintf(cmd.stdout, "Skipped '%s'\n", event.Path)
	}
}

func (cmd *command) printMergeBegin(event notify.Notify) {
	verb, record, span := "Merging", "merge", "differences between repository URLs"
	if r := event.MergeRange; r != nil {
		first, last := r.Start.Number+1, r.End.Number
		if r.Start.Number > r.End.Number {
			verb, record = "Reverse-merging", "reverse merge"
			first, last = r.Start.Number, r.End.Number+1
		}
		span = fmt.Sprintf("r%d", first)
		if first != last {
			span += fmt.Sprintf(" through r%d", last)
		}
	}
	if event.Action == notify.ActionForeignMergeBegin {
		if event.MergeRange == nil {
			span = "differences between foreign repository URLs"
		} else {
			verb += " (from foreign repository)"
		}
	}
	if event.Action == notify.ActionMergeRecordBegin {
		verb = "Recording mergeinfo for " + record + " of"
		if event.MergeRange == nil {
			verb, span = "Recording mergeinfo for merge", "between repository URLs"
		}
	}
	fmt.Fprintf(cmd.stdout, "--- %s %s into '%s':\n", verb, span, event.Path)
}
