package client

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/otuschhoff/go-svn/mergeinfo"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	internaldiff "github.com/otuschhoff/go-svn/internal/diff"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

type DiffTarget struct {
	Target   string
	Revision svn.Revision
}

type DiffOptions struct {
	// ExternalDiff is an explicitly trusted executable and arguments, run without a shell.
	ExternalDiff          []string
	ExternalStderr        io.Writer
	tempDir               string
	Depth                 svn.Depth
	IgnoreAllSpace        bool
	IgnoreSpaceChange     bool
	IgnoreEOL             bool
	Force, NoticeAncestry bool
	Changelists           []string
	baseOnly              bool
	ContextLines          int
	ContextSet            bool
	IgnoreProperties      bool
	PropertiesOnly        bool
	NoDiffAdded           bool
	NoDiffDeleted         bool
	Git                   bool
	PatchCompatible       bool
	ShowCopiesAsAdds      bool
	workingCopy           bool
	display               string
}

type DiffSummary struct {
	Path              string
	Kind              svn.NodeKind
	NodeStatus        byte
	TextModified      bool
	PropertiesChanged bool
}

type diffNode struct {
	workingPath    string
	kind           svn.NodeKind
	content        []byte
	properties     svn.Props
	displayPath    string
	labelSuffix    string
	incomingText   bool
	repositoryPath string
	copied, moved  bool
	copyFromPath   string
}

// Diff writes incrementally. On error the caller must discard any partial output.
func (client *Client) Diff(ctx context.Context, left, right DiffTarget, output io.Writer, options DiffOptions) error {
	if output == nil {
		return fmt.Errorf("%w: nil diff output", svn.ErrIncorrectParams)
	}
	return client.runDiff(ctx, left, right, output, options, nil)
}

// DiffSummarize stops on callback error. Earlier callbacks are not rolled back.
func (client *Client) DiffSummarize(ctx context.Context, left, right DiffTarget, options DiffOptions, callback func(DiffSummary) error) error {
	if callback == nil {
		return fmt.Errorf("%w: nil diff summary callback", svn.ErrIncorrectParams)
	}
	return client.runDiff(ctx, left, right, io.Discard, options, callback)
}

func (client *Client) runDiff(ctx context.Context, left, right DiffTarget, out io.Writer, o DiffOptions, summary func(DiffSummary) error) error {
	var fallback *resolvedTarget
	resolve := func(t DiffTarget) (*resolvedTarget, error) {
		result, err := client.resolveTarget(ctx, t.Target, InfoOptions{Revision: t.Revision})
		// A one-path diff can span creation or deletion in either direction.
		if left.Target == right.Target && (errors.Is(err, svn.ErrFSNotFound) || errors.Is(err, svn.ErrClientUnrelatedResources)) {
			fallback, err = client.resolveTarget(ctx, t.Target, InfoOptions{Revision: t.Revision, PegRevision: t.Revision})
			return fallback, err
		}
		return result, err
	}
	a, err := resolve(left)
	if err != nil {
		return err
	}
	defer a.close()
	b, err := resolve(right)
	if err != nil {
		return err
	}
	defer b.close()
	if fallback != nil && a.url != b.url && a.workingInfo == nil && b.workingInfo == nil {
		// An absent endpoint uses the surviving historical name, not the peg name.
		other := b
		if fallback == b {
			other = a
		}
		fallback.url = other.url
		if err := fallback.session.Reparent(ctx, other.url); err != nil {
			return err
		}
	}
	if o.Depth == svn.DepthUnknown {
		o.Depth = svn.DepthInfinity
	}
	// svn/diff-cmd.c:219-222: patch-compatible implies copies as adds.
	o.ShowCopiesAsAdds = o.ShowCopiesAsAdds || o.PatchCompatible
	aw, bw := isWorkingDiff(a, left), isWorkingDiff(b, right)
	if a.repositoryRoot == b.repositoryRoot && !aw && !bw && left.Revision.Kind != right.Revision.Kind {
		aw = left.Revision.Kind == svn.RevisionBase && a.workingInfo != nil
		bw = right.Revision.Kind == svn.RevisionBase && b.workingInfo != nil
		o.baseOnly = aw || bw
	}
	if a.repositoryRoot == b.repositoryRoot {
		switch {
		case !aw && !bw:
			if a.workingInfo != nil {
				o.display, _, _ = splitPegTarget(left.Target)
			}
			if b.workingInfo != nil {
				o.display, _, _ = splitPegTarget(right.Target)
			}
			return repositoryDiff(ctx, a, b, out, o, summary)
		case !aw:
			display := right.Target
			if summary != nil && a.workingInfo != nil && b.workingInfo.Copied {
				display, _, _ = splitPegTarget(left.Target)
			}
			return workingDiff(ctx, a, b, display, false, left.Revision.Kind == svn.RevisionBase && left.Target == right.Target, out, o, summary)
		case !bw:
			return workingDiff(ctx, b, a, left.Target, true, right.Revision.Kind == svn.RevisionBase && left.Target == right.Target, out, o, summary)
		}
	}
	l, r := diffTree{a, aw}, diffTree{b, bw}
	o.workingCopy = r.working
	var labels diffEditor
	if aw && bw {
		labels.labels("file://"+filepath.ToSlash(a.workingInfo.Path), "file://"+filepath.ToSlash(b.workingInfo.Path))
	}
	return walkDiff(ctx, l, r, o.Depth, !o.PropertiesOnly || summary != nil, func(name string, old, next diffNode) error {
		if aw && bw {
			display := name
			if a.workingInfo.Kind == svn.NodeFile {
				display = filepath.Base(a.workingInfo.Path)
			}
			old.displayPath, next.displayPath = display, display
			old.labelSuffix, next.labelSuffix = labels.leftSuffix, labels.rightSuffix
		}
		if next.copied && summary == nil && !o.ShowCopiesAsAdds && l.working && a.repositoryRoot == b.repositoryRoot {
			rel, inside := svnpath.RelpathIsChild(a.workingInfo.RepositoryPath, next.copyFromPath)
			if inside && filepath.IsLocal(filepath.FromSlash(rel)) {
				source, _, err := l.read(ctx, rel, next.kind, !o.PropertiesOnly, svn.DepthEmpty)
				if err == nil {
					source.displayPath, source.repositoryPath = next.displayPath, next.repositoryPath
					old = source
				} else if !errors.Is(err, svn.ErrWCPathNotFound) && !os.IsNotExist(err) {
					return err
				}
			}
		}
		return emitDiffNode(ctx, diffWriter{ctx, out}, name, old, next, l.rev(), r.rev(), o, summary)
	})
}

func isWorkingDiff(t *resolvedTarget, v DiffTarget) bool {
	return t.workingInfo != nil && (v.Revision.Kind == svn.RevisionUnspecified || v.Revision.Kind == svn.RevisionWorking)
}

func canonicalDiffWorking(info *wc.Info) ([]byte, error) {
	if len(info.WorkingProperties[props.Special]) != 0 {
		target, err := os.Readlink(info.Path)
		if err != nil {
			return nil, err
		}
		return props.EncodeSpecial(target), nil
	}
	contents, err := os.Open(info.Path)
	if err != nil {
		return nil, err
	}
	defer contents.Close()
	keywords := props.ParseKeywords(string(info.WorkingProperties[props.Keywords]), props.KeywordContext{
		Author: info.ChangedAuthor, Basename: filepath.Base(info.Path), Date: info.ChangedDate, Path: info.RepositoryPath,
		Revision: info.ChangedRevision, RootURL: info.RepositoryRoot, URL: info.URL,
	})
	var canonical bytes.Buffer
	if err := props.DetranslateFile(contents, &canonical, string(info.WorkingProperties[props.EOLStyle]), keywords, true); err != nil {
		return nil, err
	}
	return canonical.Bytes(), nil
}

func emitDiffNode(ctx context.Context, output io.Writer, name string, oldNode, newNode diffNode, leftRevision, rightRevision svn.Revnum, options DiffOptions, summary func(DiffSummary) error) error {
	if options.PatchCompatible {
		options.IgnoreProperties = true
	}
	oldExists, newExists := oldNode.kind != svn.NodeNone, newNode.kind != svn.NodeNone
	diffOptions := internaldiff.Options{
		IgnoreAllSpace: options.IgnoreAllSpace, IgnoreSpaceChange: options.IgnoreSpaceChange, IgnoreEOL: options.IgnoreEOL,
		ContextLines: options.ContextLines, ContextSet: options.ContextSet,
	}
	displayName := newNode.displayPath
	if displayName == "" {
		displayName = oldNode.displayPath
	}
	if displayName == "" {
		displayName = name
	}
	status := byte('M')
	if !oldExists {
		status = 'A'
	} else if !newExists {
		status = 'D'
	}
	propertiesChanged := !options.IgnoreProperties && !equalProps(oldNode.properties, newNode.properties)
	textChanged := !bytes.Equal(oldNode.content, newNode.content) || oldExists != newExists || options.Git && (oldNode.incomingText || newNode.incomingText)
	if !textChanged && !propertiesChanged && !(newNode.copied && (options.Git || options.NoDiffAdded)) {
		if options.workingCopy && newNode.kind == svn.NodeFile && newNode.copied && !options.PropertiesOnly && oldNode.labelSuffix == "" && newNode.labelSuffix == "" {
			if _, err := fmt.Fprintf(output, "Index: %s\n===================================================================\n", displayName); err != nil {
				return err
			}
		}
		return nil
	}
	kind := newNode.kind
	if !newExists {
		kind = oldNode.kind
	}
	if summary != nil {
		if err := summary(DiffSummary{Path: displayName, Kind: kind, NodeStatus: status, TextModified: textChanged, PropertiesChanged: status == 'M' && propertiesChanged}); err != nil {
			return err
		}
		return nil
	}
	wroteHeader := false
	if kind == svn.NodeFile && ((status == 'A' || newNode.copied) && options.NoDiffAdded || status == 'D' && options.NoDiffDeleted) {
		marker := "added"
		if status == 'D' {
			marker = "deleted"
		}
		if _, err := fmt.Fprintf(output, "Index: %s (%s)\n===================================================================\n", displayName, marker); err != nil {
			return err
		}
		wroteHeader = true
	}
	oldPath, newPath := displayName+oldNode.labelSuffix, displayName+newNode.labelSuffix
	if oldNode.displayPath != "" && newNode.displayPath != "" {
		oldPath = oldNode.displayPath + oldNode.labelSuffix
	}
	propName := displayName
	if options.Git {
		propName = newNode.repositoryPath
		if propName == "" {
			propName = oldNode.repositoryPath
		}
		if propName == "" && name != "." {
			propName = name
		}
		oldPath, newPath = "a/"+propName, "b/"+propName
		if newNode.copied {
			oldPath = "a/" + strings.TrimPrefix(newNode.copyFromPath, "/")
		}
	}
	label := func(p string, r svn.Revnum, exists bool) string {
		if !exists {
			return p + "\t(nonexistent)"
		}
		if !r.IsValid() {
			return p + "\t(working copy)"
		}
		return p + "\t(revision " + revisionString(r) + ")"
	}
	oldLabel, newLabel := label(oldPath, leftRevision, oldExists), label(newPath, rightRevision, newExists)
	start := func() error {
		wroteHeader = true
		if _, err := fmt.Fprintf(output, "Index: %s\n===================================================================\n", displayName); err != nil {
			return err
		}
		if options.Git {
			if _, err := fmt.Fprintf(output, "diff --git %s %s\n", oldPath, newPath); err != nil {
				return err
			}
			if status == 'M' && kind == svn.NodeFile && !newNode.copied && gitFileMode(oldNode) != gitFileMode(newNode) {
				if _, err := fmt.Fprintf(output, "old mode %s\nnew mode %s\n", gitFileMode(oldNode), gitFileMode(newNode)); err != nil {
					return err
				}
			} else if status == 'M' && !newNode.copied && len(oldNode.properties[props.Special]) != 0 && len(newNode.properties[props.Special]) != 0 && textChanged {
				blob := func(data []byte) []byte {
					h := sha1.New()
					fmt.Fprintf(h, "blob %d\x00", len(data))
					h.Write(data)
					return h.Sum(nil)[:4]
				}
				if _, err := fmt.Fprintf(output, "index %x..%x %s\n", blob(oldNode.content), blob(newNode.content), gitFileMode(oldNode)); err != nil {
					return err
				}
			}
			if newNode.moved {
				if _, err := fmt.Fprintf(output, "rename from %s\nrename to %s\n", oldPath[2:], propName); err != nil {
					return err
				}
			} else if newNode.copied {
				if _, err := fmt.Fprintf(output, "copy from %s@%d\ncopy to %s\n", oldPath[2:], leftRevision, propName); err != nil {
					return err
				}
			} else if kind == svn.NodeFile && !options.PropertiesOnly && status == 'A' {
				if _, err := fmt.Fprintf(output, "new file mode %s\n", gitFileMode(newNode)); err != nil {
					return err
				}
			} else if kind == svn.NodeFile && !options.PropertiesOnly && status == 'D' {
				if _, err := fmt.Fprintf(output, "deleted file mode %s\n", gitFileMode(oldNode)); err != nil {
					return err
				}
			}
		}
		return nil
	}

	if kind == svn.NodeFile && (textChanged || options.Git && newNode.copied) && !options.PropertiesOnly && !wroteHeader {
		oldMIME, newMIME := string(oldNode.properties[props.MIMEType]), string(newNode.properties[props.MIMEType])
		oldBinary, newBinary := props.IsBinaryMIMEType(oldMIME), props.IsBinaryMIMEType(newMIME)
		binary := !options.Force && (oldBinary || newBinary)
		if options.Git {
			if len(oldNode.properties[props.Special]) != 0 {
				oldNode.content = bytes.TrimPrefix(oldNode.content, []byte("link "))
			}
			if len(newNode.properties[props.Special]) != 0 {
				newNode.content = bytes.TrimPrefix(newNode.content, []byte("link "))
			}
		}
		if !binary && len(options.ExternalDiff) > 0 {
			if err := start(); err != nil {
				return err
			}
			if err := options.externalDiff(ctx, output, oldLabel, newLabel, oldNode, newNode); err != nil {
				return err
			}
		} else if !binary {
			if err := internaldiff.WriteUnified(ctx, output, oldNode.content, newNode.content, oldLabel, newLabel, diffOptions, start); err != nil {
				return err
			}
		}
		if !wroteHeader && (binary || options.Git || !oldExists) {
			if err := start(); err != nil {
				return err
			}
		}
		if binary && options.Git {
			if err := writeBinaryPatch(ctx, output, oldNode.content, newNode.content); err != nil {
				return err
			}
		} else if binary {
			mime := newMIME
			if oldBinary && !newBinary {
				mime = oldMIME
			} else if oldBinary && oldMIME != newMIME {
				mime = fmt.Sprintf("(%s, %s)", oldMIME, newMIME)
			}
			if _, err := fmt.Fprintf(output, "Cannot display: file marked as a binary type.\nsvn:mime-type = %s\n", mime); err != nil {
				return err
			}
		}
	}
	if propertiesChanged && !options.IgnoreProperties {
		if !wroteHeader {
			if err := start(); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(output, "--- %s\n+++ %s\n", oldLabel, newLabel); err != nil {
				return err
			}
		}
		if err := emitPropertyDiff(ctx, output, propName, oldNode.properties, newNode.properties); err != nil {
			return err
		}
	}
	return nil
}

// libsvn_subr/io.c: svn_io_run_diff2. Status 1 means differences.
func (o DiffOptions) externalDiff(ctx context.Context, out io.Writer, left, right string, a, b diffNode) error {
	args := slices.Clone(o.ExternalDiff[1:])
	if len(args) == 0 {
		args = []string{"-u"}
	}
	args = append(args, "-L", left, "-L", right)
	for _, node := range []*diffNode{&a, &b} {
		if node.workingPath != "" {
			args = append(args, node.workingPath)
			continue
		}
		f, err := os.CreateTemp(o.tempDir, "svn-diff-*")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		_, err = f.Write(node.content)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		args = append(args, f.Name())
	}
	cmd := exec.CommandContext(ctx, o.ExternalDiff[0], args...)
	cmd.Stdout, cmd.Stderr = out, o.ExternalStderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %w", svn.ErrExternalProgram, err)
	}
	return nil
}

func gitFileMode(node diffNode) string {
	if len(node.properties[props.Special]) != 0 {
		return "120644"
	}
	if _, ok := node.properties[props.Executable]; ok {
		return "100755"
	}
	return "100644"
}

func equalProps(left, right svn.Props) bool {
	if len(left) != len(right) {
		return false
	}
	for name, value := range left {
		if other, ok := right[name]; !ok || !bytes.Equal(value, other) {
			return false
		}
	}
	return true
}

func emitPropertyDiff(ctx context.Context, output io.Writer, name string, oldProperties, newProperties svn.Props) error {
	propertyNames := make(map[string]bool)
	for propertyName := range oldProperties {
		propertyNames[propertyName] = true
	}
	for propertyName := range newProperties {
		propertyNames[propertyName] = true
	}
	names := make([]string, 0, len(propertyNames))
	for propertyName := range propertyNames {
		names = append(names, propertyName)
	}
	sort.Strings(names)
	wroteHeader := false
	for _, propertyName := range names {
		oldValue, oldExists := oldProperties[propertyName]
		newValue, newExists := newProperties[propertyName]
		if oldExists == newExists && bytes.Equal(oldValue, newValue) {
			continue
		}
		if !wroteHeader {
			if _, err := fmt.Fprintf(output, "\nProperty changes on: %s\n___________________________________________________________________\n", name); err != nil {
				return err
			}
			wroteHeader = true
		}
		action := "Modified"
		if !oldExists {
			action = "Added"
		} else if !newExists {
			action = "Deleted"
		}
		if _, err := fmt.Fprintf(output, "%s: %s\n", action, propertyName); err != nil {
			return err
		}
		if propertyName == props.Mergeinfo {
			oldInfo, oldErr := mergeinfo.Parse(string(oldValue))
			newInfo, newErr := mergeinfo.Parse(string(newValue))
			if oldErr == nil && newErr == nil {
				removed, added := mergeinfo.Diff(oldInfo, newInfo, true)
				if _, err := fmt.Fprintf(output, "## -0,%d +0,%d ##\n", len(removed), len(added)); err != nil {
					return err
				}
				for _, change := range []struct {
					label string
					info  mergeinfo.Mergeinfo
				}{{"Reverse-merged", removed}, {"Merged", added}} {
					for _, key := range slices.Sorted(maps.Keys(change.info)) {
						if _, err := fmt.Fprintf(output, "   %s %s:r%s\n", change.label, key, change.info[key]); err != nil {
							return err
						}
					}
				}
				continue
			}
		}
		if err := internaldiff.WriteProperty(ctx, output, oldValue, newValue); err != nil {
			return err
		}
	}
	return nil
}
