package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
)

// Like svn_cl__local_style_skip_ancestor, never synthesize ../ paths.
func displayPath(path string) string {
	if path == "" {
		return "."
	}
	if !filepath.IsAbs(path) {
		if strings.Contains(path, "://") {
			return path
		}
		return filepath.Clean(path)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return path
	}
	rel, err := filepath.Rel(cwd, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return path
	}
	return rel
}

func (cmd *command) notify(event notify.Notify) {
	if cmd.commitBase != "" && filepath.IsAbs(event.Path) {
		if rel, err := filepath.Rel(cmd.commitBase, event.Path); err == nil && filepath.IsLocal(rel) {
			event.Path = rel
		}
	}
	event.Path = displayPath(event.Path)
	if event.Copied && event.Kind == svn.NodeDir && (event.Action == notify.ActionCommitAdded || event.Action == notify.ActionCommitReplaced) && cmd.shallowCopyDepth >= svn.DepthEmpty && cmd.shallowCopyDepth < svn.DepthInfinity {
		defer fmt.Fprintf(cmd.stdout, "%s: The depth of this commit is '%s', but copies are always performed recursively in the repository.\n", diagnosticName(), cmd.shallowCopyDepth)
		cmd.shallowCopyDepth = svn.DepthInfinity
	}
	cmd.printNotification(event)
}

func (cmd *command) printNotification(event notify.Notify) {
	switch event.Action {
	case notify.ActionUpdateCompleted, notify.ActionStatusCompleted, notify.ActionBlameRevision,
		notify.ActionFailedLock, notify.ActionFailedUnlock, notify.ActionPatchHunk, notify.ActionResolvedText:
		// These events have no standalone line in the generic notifier.
		return
	case notify.ActionUpdateBrokenLock:
		fmt.Fprintf(cmd.stdout, "B    %s\n", event.Path)
	case notify.ActionURLRedirect:
		fmt.Fprintf(cmd.stdout, "Redirecting to URL '%s':\n", event.Path)
	case notify.ActionUpdateShadowed:
		cmd.updateChanged = true
		fmt.Fprintf(cmd.stdout, "   %c %s\n", event.ContentState, event.Path)
	case notify.ActionMoveBroken:
		fmt.Fprintf(cmd.stdout, "Breaking move with source path '%s'\n", event.Path)
	case notify.ActionResolvedTree:
		fmt.Fprintf(cmd.stdout, "Tree conflict at '%s' marked as resolved.\n", event.Path)
	case notify.ActionResolved:
		fmt.Fprintf(cmd.stdout, "Resolved conflicted state of '%s'\n", event.Path)
	case notify.ActionForeignCopyBegin:
		fmt.Fprintf(cmd.stdout, "--- Copying from foreign repository URL '%s':\n", event.Path)
	case notify.ActionRestore:
		fmt.Fprintf(cmd.stdout, "Restored '%s'\n", event.Path)
	case notify.ActionCommitCopied:
		fmt.Fprintf(cmd.stdout, "Adding copy of        %s\n", event.Path)
	case notify.ActionFailedExternal:
		if errorCode(event.Error) != int(svn.ErrWCBadPath) && errorCode(event.Error) != int(svn.ErrWCPathFound) {
			fmt.Fprintf(cmd.stderr, "%s: warning: W205011: Error handling externals definition for '%s':\n", diagnosticName(), event.Path)
		}
		fmt.Fprintf(cmd.stderr, "%s: warning: W%06d: %v\n", diagnosticName(), errorCode(event.Error), event.Error)
	case notify.ActionExternalBegin:
		fmt.Fprintf(cmd.stdout, "\nFetching external item into '%s':\n", event.Path)
	case notify.ActionExternalEnd:
		cmd.notifyExternalEnd(event)
	case notify.ActionExternalRemoved:
		cmd.updateChanged = true
		fmt.Fprintf(cmd.stdout, "Removed external '%s'\n", event.Path)
		if event.Error != nil {
			fmt.Fprintf(cmd.stdout, "Left local modifications as '%s'\n", event.Path)
		}
	case notify.ActionUpdateAdd:
		cmd.updateChanged = true
		fmt.Fprintf(cmd.stdout, "A    %s\n", event.Path)
	case notify.ActionUpdateDelete:
		cmd.updateChanged = true
		fmt.Fprintf(cmd.stdout, "D    %s\n", event.Path)
	case notify.ActionUpdateUpdate:
		cmd.updateChanged = true
		cmd.notifyUpdate(event)
	case notify.ActionUpdateReplace:
		cmd.updateChanged = true
		fmt.Fprintf(cmd.stdout, "R    %s\n", event.Path)
	case notify.ActionCommitAdded:
		cmd.notifyCommitAdded(event)
	case notify.ActionCommitDeleted:
		cmd.notifyCommitDeleted(event)
	case notify.ActionCommitModified:
		cmd.notifyCommitChange(event, "Sending")
	case notify.ActionCommitReplaced:
		cmd.notifyCommitChange(event, "Replacing")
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
		cmd.notifySkip(event)
	case notify.ActionMergeElide:
		fmt.Fprintf(cmd.stdout, "--- Eliding mergeinfo from '%s':\n", event.Path)
	case notify.ActionMergeBegin, notify.ActionForeignMergeBegin, notify.ActionMergeRecordBegin:
		cmd.notifyMergeBegin(event)
	}
}

func (cmd *command) notifyCommitChange(event notify.Notify, action string) {
	if event.Copied && event.Revision > 0 {
		fmt.Fprintf(cmd.stdout, "%-22s%s\n", action+" copy of", event.Path)
	} else {
		fmt.Fprintf(cmd.stdout, "%-15s%s\n", action, event.Path)
	}
}

func (cmd *command) notifyCommitAdded(event notify.Notify) {
	action := "Adding"
	if event.Revision == 0 {
		action = "A"
	} else if event.Revision.IsValid() {
		return
	}
	if props.IsBinaryMIMEType(event.MimeType) {
		fmt.Fprintf(cmd.stdout, "%s  (bin)  %s\n", action, event.Path)
	} else {
		fmt.Fprintf(cmd.stdout, "%s         %s\n", action, event.Path)
	}
}

func (cmd *command) notifyExternalEnd(event notify.Notify) {
	switch {
	case event.Copied:
		fmt.Fprintf(cmd.stdout, "Checked out external at revision %d.\n\n", event.Revision)
	case cmd.updateChanged:
		fmt.Fprintf(cmd.stdout, "Updated external to revision %d.\n\n", event.Revision)
	default:
		fmt.Fprintf(cmd.stdout, "External at revision %d.\n\n", event.Revision)
	}
	cmd.updateChanged = false
}

func (cmd *command) notifyUpdate(event notify.Notify) {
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

func (cmd *command) notifyCommitDeleted(event notify.Notify) {
	switch {
	case event.Copied && event.Revision > 0:
		fmt.Fprintf(cmd.stdout, "Deleting copy of      %s\n", event.Path)
	case event.Revision == 0:
		fmt.Fprintf(cmd.stdout, "D         %s\n", event.Path)
	case !event.Revision.IsValid():
		fmt.Fprintf(cmd.stdout, "Deleting       %s\n", event.Path)
	}
}

func (cmd *command) notifySkip(event notify.Notify) {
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

func (cmd *command) notifyMergeBegin(event notify.Notify) {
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
