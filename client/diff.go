package client

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	internaldiff "github.com/otuschhoff/go-svn/internal/diff"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

const (
	diffIndexSeparator = "==================================================================="
	diffPropSeparator  = "___________________________________________________________________"
	gitModeRegular     = "100644"
	gitModeExecutable  = "100755"
	gitModeSymlink     = "120644"
	specialLinkPrefix  = "link "
	gitShortHashBytes  = 4
	maxDiffPrealloc    = 1 << 20
)

// DiffTarget identifies one endpoint (URL or working-copy path and revision) of a diff.
type DiffTarget struct {
	Target   string
	Revision svn.Revision
}

// DiffOptions configures text, property, and summary diff output.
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

func (o DiffOptions) diffAncestry() bool {
	return o.Git || o.ShowCopiesAsAdds || o.NoticeAncestry
}

// DiffSummary describes the summarized change to a single path.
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

func (client *Client) resolveDiffPair(ctx context.Context, left, right DiffTarget) (*resolvedTarget, *resolvedTarget, error) {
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
		return nil, nil, err
	}
	b, err := resolve(right)
	if err != nil {
		a.close()
		return nil, nil, err
	}
	if fallback != nil && a.url != b.url && a.workingInfo == nil && b.workingInfo == nil {
		// An absent endpoint uses the surviving historical name, not the peg name.
		other := b
		if fallback == b {
			other = a
		}
		fallback.url = other.url
		if err := fallback.session.Reparent(ctx, other.url); err != nil {
			a.close()
			b.close()
			return nil, nil, fmt.Errorf("reparent diff target: %w", err)
		}
	}
	return a, b, nil
}

func (client *Client) runDiff(ctx context.Context, left, right DiffTarget, out io.Writer, o DiffOptions, summary func(DiffSummary) error) error {
	a, b, err := client.resolveDiffPair(ctx, left, right)
	if err != nil {
		return err
	}
	defer a.close()
	defer b.close()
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
	if a.repositoryRoot == b.repositoryRoot && (!aw || !bw) {
		return runSameRepoDiff(ctx, a, b, left, right, aw, bw, out, o, summary)
	}
	return walkWorkingDiff(ctx, a, b, aw, bw, out, o, summary)
}

func runSameRepoDiff(ctx context.Context, a, b *resolvedTarget, left, right DiffTarget, aw, bw bool, out io.Writer, o DiffOptions, summary func(DiffSummary) error) error {
	switch {
	case !aw && !bw:
		if a.workingInfo != nil {
			o.display, _, _ = SplitPegTarget(left.Target)
		}
		if b.workingInfo != nil {
			o.display, _, _ = SplitPegTarget(right.Target)
		}
		return repositoryDiff(ctx, a, b, out, o, summary)
	case !aw:
		display := right.Target
		if summary != nil && a.workingInfo != nil && b.workingInfo.Copied {
			display, _, _ = SplitPegTarget(left.Target)
		}
		return workingDiff(ctx, a, b, display, false, left.Revision.Kind == svn.RevisionBase && left.Target == right.Target, out, o, summary)
	default:
		return workingDiff(ctx, b, a, left.Target, true, right.Revision.Kind == svn.RevisionBase && left.Target == right.Target, out, o, summary)
	}
}

func walkWorkingDiff(ctx context.Context, a, b *resolvedTarget, aw, bw bool, out io.Writer, o DiffOptions, summary func(DiffSummary) error) error {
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
		var err error
		if old, err = resolveWorkingCopySource(ctx, l, a, b, old, next, o, summary != nil); err != nil {
			return err
		}
		return emitDiffNode(ctx, diffWriter{ctx, out}, name, old, next, l.rev(), r.rev(), o, summary)
	})
}

func resolveWorkingCopySource(ctx context.Context, l diffTree, a, b *resolvedTarget, old, next diffNode, o DiffOptions, hasSummary bool) (diffNode, error) {
	if !next.copied || hasSummary || o.ShowCopiesAsAdds || !l.working || a.repositoryRoot != b.repositoryRoot {
		return old, nil
	}
	rel, inside := svnpath.RelpathIsChild(a.workingInfo.RepositoryPath, next.copyFromPath)
	if !inside || !filepath.IsLocal(filepath.FromSlash(rel)) {
		return old, nil
	}
	source, _, err := l.read(ctx, rel, next.kind, !o.PropertiesOnly, svn.DepthEmpty)
	if err == nil {
		source.displayPath, source.repositoryPath = next.displayPath, next.repositoryPath
		return source, nil
	}
	if errors.Is(err, svn.ErrWCPathNotFound) || errors.Is(err, os.ErrNotExist) {
		return old, nil
	}
	return old, err
}

func isWorkingDiff(t *resolvedTarget, v DiffTarget) bool {
	return t.workingInfo != nil && (v.Revision.Kind == svn.RevisionUnspecified || v.Revision.Kind == svn.RevisionWorking)
}

func canonicalDiffWorking(info *wc.Info) ([]byte, error) {
	if len(info.WorkingProperties[props.Special]) != 0 {
		target, err := os.Readlink(info.Path)
		if err != nil {
			return nil, fmt.Errorf("read symlink %s: %w", info.Path, err)
		}
		return props.EncodeSpecial(target), nil
	}
	contents, err := os.Open(info.Path)
	if err != nil {
		return nil, fmt.Errorf("open working file %s: %w", info.Path, err)
	}
	defer func() { _ = contents.Close() }()
	keywords := props.ParseKeywords(string(info.WorkingProperties[props.Keywords]), props.KeywordContext{
		Author: info.ChangedAuthor, Basename: filepath.Base(info.Path), Date: info.ChangedDate, Path: info.RepositoryPath,
		Revision: info.ChangedRevision, RootURL: info.RepositoryRoot, URL: info.URL,
	})
	var canonical bytes.Buffer
	if st, statErr := contents.Stat(); statErr == nil && st.Size() > 0 {
		canonical.Grow(int(min(st.Size(), maxDiffPrealloc)))
	}
	if err := props.DetranslateFile(contents, &canonical, string(info.WorkingProperties[props.EOLStyle]), keywords, true); err != nil {
		return nil, fmt.Errorf("detranslate %s: %w", info.Path, err)
	}
	return canonical.Bytes(), nil
}

type nodeDiff struct {
	output        io.Writer
	name          string
	displayName   string
	propName      string
	oldPath       string
	newPath       string
	oldLabel      string
	newLabel      string
	oldNode       diffNode
	newNode       diffNode
	leftRevision  svn.Revnum
	rightRevision svn.Revnum
	kind          svn.NodeKind
	status        byte
	oldExists     bool
	textChanged   bool
	propsChanged  bool
	wroteHeader   bool
	options       DiffOptions
}

func newNodeDiff(output io.Writer, name string, oldNode, newNode diffNode, leftRevision, rightRevision svn.Revnum, options DiffOptions) nodeDiff {
	if options.PatchCompatible {
		options.IgnoreProperties = true
	}
	oldExists, newExists := oldNode.kind != svn.NodeNone, newNode.kind != svn.NodeNone
	displayName := firstNonEmpty(newNode.displayPath, oldNode.displayPath, name)
	status := byte('M')
	if !oldExists {
		status = 'A'
	} else if !newExists {
		status = 'D'
	}
	kind := newNode.kind
	if !newExists {
		kind = oldNode.kind
	}
	d := nodeDiff{
		output:        output,
		name:          name,
		displayName:   displayName,
		oldNode:       oldNode,
		newNode:       newNode,
		leftRevision:  leftRevision,
		rightRevision: rightRevision,
		kind:          kind,
		status:        status,
		oldExists:     oldExists,
		textChanged:   !bytes.Equal(oldNode.content, newNode.content) || oldExists != newExists || options.Git && (oldNode.incomingText || newNode.incomingText),
		propsChanged:  !options.IgnoreProperties && !equalProps(oldNode.properties, newNode.properties),
		options:       options,
	}
	d.initPathsAndLabels(newExists)
	return d
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func (d *nodeDiff) initPathsAndLabels(newExists bool) {
	d.oldPath = d.displayName + d.oldNode.labelSuffix
	d.newPath = d.displayName + d.newNode.labelSuffix
	if d.oldNode.displayPath != "" && d.newNode.displayPath != "" {
		d.oldPath = d.oldNode.displayPath + d.oldNode.labelSuffix
	}
	d.propName = d.displayName
	if d.options.Git {
		d.propName = firstNonEmpty(d.newNode.repositoryPath, d.oldNode.repositoryPath)
		if d.propName == "" && d.name != "." {
			d.propName = d.name
		}
		d.oldPath, d.newPath = "a/"+d.propName, "b/"+d.propName
		if d.newNode.copied {
			d.oldPath = "a/" + strings.TrimPrefix(d.newNode.copyFromPath, "/")
		}
	}
	d.oldLabel = formatDiffLabel(d.oldPath, d.leftRevision, d.oldExists)
	d.newLabel = formatDiffLabel(d.newPath, d.rightRevision, newExists)
}

func formatDiffLabel(p string, r svn.Revnum, exists bool) string {
	if !exists {
		return p + "\t(nonexistent)"
	}
	if !r.IsValid() {
		return p + "\t(working copy)"
	}
	return p + "\t(revision " + revisionString(r) + ")"
}

func emitDiffNode(ctx context.Context, output io.Writer, name string, oldNode, newNode diffNode, leftRevision, rightRevision svn.Revnum, options DiffOptions, summary func(DiffSummary) error) error {
	d := newNodeDiff(output, name, oldNode, newNode, leftRevision, rightRevision, options)
	if !d.textChanged && !d.propsChanged && (!newNode.copied || !options.Git && !options.NoDiffAdded) {
		if options.workingCopy && newNode.kind == svn.NodeFile && newNode.copied && !options.PropertiesOnly && oldNode.labelSuffix == "" && newNode.labelSuffix == "" {
			if _, err := fmt.Fprintf(output, "Index: %s\n%s\n", d.displayName, diffIndexSeparator); err != nil {
				return fmt.Errorf("write diff index: %w", err)
			}
		}
		return nil
	}
	if summary != nil {
		return summary(DiffSummary{Path: d.displayName, Kind: d.kind, NodeStatus: d.status, TextModified: d.textChanged, PropertiesChanged: d.status == 'M' && d.propsChanged})
	}
	if err := d.writeNoDiffMarker(); err != nil {
		return err
	}
	if err := d.writeFileBody(ctx); err != nil {
		return err
	}
	return d.writeProperties(ctx)
}

func (d *nodeDiff) writeNoDiffMarker() error {
	if d.kind != svn.NodeFile {
		return nil
	}
	skipAdded := (d.status == 'A' || d.newNode.copied) && d.options.NoDiffAdded
	skipDeleted := d.status == 'D' && d.options.NoDiffDeleted
	if !skipAdded && !skipDeleted {
		return nil
	}
	marker := "added"
	if d.status == 'D' {
		marker = "deleted"
	}
	if _, err := fmt.Fprintf(d.output, "Index: %s (%s)\n%s\n", d.displayName, marker, diffIndexSeparator); err != nil {
		return fmt.Errorf("write diff marker: %w", err)
	}
	d.wroteHeader = true
	return nil
}

func (d *nodeDiff) writeHeader() error {
	d.wroteHeader = true
	if _, err := fmt.Fprintf(d.output, "Index: %s\n%s\n", d.displayName, diffIndexSeparator); err != nil {
		return fmt.Errorf("write diff header: %w", err)
	}
	if d.options.Git {
		return d.writeGitHeader()
	}
	return nil
}

func gitShortBlobHash(data []byte) []byte {
	h := sha1.New()
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(data))
	_, _ = h.Write(data)
	return h.Sum(nil)[:gitShortHashBytes]
}

func (d *nodeDiff) writeGitHeader() error {
	if _, err := fmt.Fprintf(d.output, "diff --git %s %s\n", d.oldPath, d.newPath); err != nil {
		return fmt.Errorf("write git diff header: %w", err)
	}
	if err := d.writeGitModeOrIndex(); err != nil {
		return err
	}
	oldRel := strings.TrimPrefix(d.oldPath, "a/")
	switch {
	case d.newNode.moved:
		_, err := fmt.Fprintf(d.output, "rename from %s\nrename to %s\n", oldRel, d.propName)
		if err != nil {
			return fmt.Errorf("write git rename header: %w", err)
		}
	case d.newNode.copied:
		_, err := fmt.Fprintf(d.output, "copy from %s@%d\ncopy to %s\n", oldRel, d.leftRevision, d.propName)
		if err != nil {
			return fmt.Errorf("write git copy header: %w", err)
		}
	case d.kind == svn.NodeFile && !d.options.PropertiesOnly && d.status == 'A':
		_, err := fmt.Fprintf(d.output, "new file mode %s\n", gitFileMode(d.newNode))
		if err != nil {
			return fmt.Errorf("write git new-file mode: %w", err)
		}
	case d.kind == svn.NodeFile && !d.options.PropertiesOnly && d.status == 'D':
		_, err := fmt.Fprintf(d.output, "deleted file mode %s\n", gitFileMode(d.oldNode))
		if err != nil {
			return fmt.Errorf("write git deleted-file mode: %w", err)
		}
	}
	return nil
}

func (d *nodeDiff) writeGitModeOrIndex() error {
	if d.status != 'M' || d.newNode.copied {
		return nil
	}
	if d.kind == svn.NodeFile && gitFileMode(d.oldNode) != gitFileMode(d.newNode) {
		if _, err := fmt.Fprintf(d.output, "old mode %s\nnew mode %s\n", gitFileMode(d.oldNode), gitFileMode(d.newNode)); err != nil {
			return fmt.Errorf("write git mode change: %w", err)
		}
		return nil
	}
	if len(d.oldNode.properties[props.Special]) != 0 && len(d.newNode.properties[props.Special]) != 0 && d.textChanged {
		if _, err := fmt.Fprintf(d.output, "index %x..%x %s\n", gitShortBlobHash(d.oldNode.content), gitShortBlobHash(d.newNode.content), gitFileMode(d.oldNode)); err != nil {
			return fmt.Errorf("write git symlink index: %w", err)
		}
	}
	return nil
}

func (d *nodeDiff) shouldWriteFileBody() bool {
	if d.kind != svn.NodeFile || d.options.PropertiesOnly || d.wroteHeader {
		return false
	}
	return d.textChanged || (d.options.Git && d.newNode.copied)
}

func (d *nodeDiff) writeFileBody(ctx context.Context) error {
	if !d.shouldWriteFileBody() {
		return nil
	}
	oldMIME, newMIME := string(d.oldNode.properties[props.MIMEType]), string(d.newNode.properties[props.MIMEType])
	oldBinary, newBinary := props.IsBinaryMIMEType(oldMIME), props.IsBinaryMIMEType(newMIME)
	binary := !d.options.Force && (oldBinary || newBinary)
	if d.options.Git {
		d.stripSpecialLinkPrefix()
	}
	if !binary {
		if err := d.writeTextBody(ctx); err != nil {
			return err
		}
	}
	if !d.wroteHeader && (binary || d.options.Git || !d.oldExists) {
		if err := d.writeHeader(); err != nil {
			return err
		}
	}
	if binary {
		return d.writeBinaryBody(ctx, oldMIME, newMIME, oldBinary, newBinary)
	}
	return nil
}

func (d *nodeDiff) stripSpecialLinkPrefix() {
	prefix := []byte(specialLinkPrefix)
	if len(d.oldNode.properties[props.Special]) != 0 {
		d.oldNode.content = bytes.TrimPrefix(d.oldNode.content, prefix)
	}
	if len(d.newNode.properties[props.Special]) != 0 {
		d.newNode.content = bytes.TrimPrefix(d.newNode.content, prefix)
	}
}

func (d *nodeDiff) writeTextBody(ctx context.Context) error {
	if len(d.options.ExternalDiff) > 0 {
		if err := d.writeHeader(); err != nil {
			return err
		}
		return d.options.externalDiff(ctx, d.output, d.oldLabel, d.newLabel, d.oldNode, d.newNode)
	}
	diffOpts := internaldiff.Options{
		IgnoreAllSpace: d.options.IgnoreAllSpace, IgnoreSpaceChange: d.options.IgnoreSpaceChange, IgnoreEOL: d.options.IgnoreEOL,
		ContextLines: d.options.ContextLines, ContextSet: d.options.ContextSet,
	}
	if err := internaldiff.WriteUnified(ctx, d.output, d.oldNode.content, d.newNode.content, d.oldLabel, d.newLabel, diffOpts, d.writeHeader); err != nil {
		return fmt.Errorf("write unified diff: %w", err)
	}
	return nil
}

func (d *nodeDiff) writeBinaryBody(ctx context.Context, oldMIME, newMIME string, oldBinary, newBinary bool) error {
	if d.options.Git {
		return writeBinaryPatch(ctx, d.output, d.oldNode.content, d.newNode.content)
	}
	mime := newMIME
	if oldBinary && !newBinary {
		mime = oldMIME
	} else if oldBinary && oldMIME != newMIME {
		mime = fmt.Sprintf("(%s, %s)", oldMIME, newMIME)
	}
	if _, err := fmt.Fprintf(d.output, "Cannot display: file marked as a binary type.\nsvn:mime-type = %s\n", mime); err != nil {
		return fmt.Errorf("write binary notice: %w", err)
	}
	return nil
}

func (d *nodeDiff) writeProperties(ctx context.Context) error {
	if !d.propsChanged || d.options.IgnoreProperties {
		return nil
	}
	if !d.wroteHeader {
		if err := d.writeHeader(); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(d.output, "--- %s\n+++ %s\n", d.oldLabel, d.newLabel); err != nil {
			return fmt.Errorf("write property diff labels: %w", err)
		}
	}
	return emitPropertyDiff(ctx, d.output, d.propName, d.oldNode.properties, d.newNode.properties)
}

func safeExternalDiffPath(p string) string {
	if strings.HasPrefix(p, "-") {
		return "./" + p
	}
	return p
}

// libsvn_subr/io.c: svn_io_run_diff2. Status 1 means differences.
func (o DiffOptions) externalDiff(ctx context.Context, out io.Writer, left, right string, a, b diffNode) error {
	if len(o.ExternalDiff) == 0 || o.ExternalDiff[0] == "" {
		return fmt.Errorf("%w: empty external diff command", svn.ErrIncorrectParams)
	}
	args := slices.Clone(o.ExternalDiff[1:])
	if len(args) == 0 {
		args = []string{"-u"}
	}
	args = append(args, "-L", left, "-L", right)
	for _, node := range []*diffNode{&a, &b} {
		if node.workingPath != "" {
			args = append(args, safeExternalDiffPath(node.workingPath))
			continue
		}
		f, err := os.CreateTemp(o.tempDir, "svn-diff-*")
		if err != nil {
			return fmt.Errorf("create diff temp file: %w", err)
		}
		defer func() { _ = os.Remove(f.Name()) }()
		_, err = f.Write(node.content)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return fmt.Errorf("write diff temp file: %w", err)
		}
		args = append(args, safeExternalDiffPath(f.Name()))
	}
	return o.runExternalDiff(ctx, out, args)
}

func (o DiffOptions) runExternalDiff(ctx context.Context, out io.Writer, args []string) error {
	cmd := exec.CommandContext(ctx, o.ExternalDiff[0], args...) //nolint:gosec // ExternalDiff is explicitly caller-trusted
	cmd.Stdout, cmd.Stderr = out, o.ExternalStderr
	err := cmd.Run()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("external diff canceled: %w", ctxErr)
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
		return gitModeSymlink
	}
	if _, ok := node.properties[props.Executable]; ok {
		return gitModeExecutable
	}
	return gitModeRegular
}

func equalProps(left, right svn.Props) bool {
	return maps.EqualFunc(left, right, bytes.Equal)
}

func emitPropertyDiff(ctx context.Context, output io.Writer, name string, oldProperties, newProperties svn.Props) error {
	propertyNames := make(map[string]struct{}, len(oldProperties)+len(newProperties))
	for propertyName := range oldProperties {
		propertyNames[propertyName] = struct{}{}
	}
	for propertyName := range newProperties {
		propertyNames[propertyName] = struct{}{}
	}
	wroteHeader := false
	for _, propertyName := range slices.Sorted(maps.Keys(propertyNames)) {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("property diff canceled: %w", err)
		}
		oldValue, oldExists := oldProperties[propertyName]
		newValue, newExists := newProperties[propertyName]
		if oldExists == newExists && bytes.Equal(oldValue, newValue) {
			continue
		}
		if !wroteHeader {
			if _, err := fmt.Fprintf(output, "\nProperty changes on: %s\n%s\n", name, diffPropSeparator); err != nil {
				return fmt.Errorf("write property diff header: %w", err)
			}
			wroteHeader = true
		}
		if err := writePropertyChange(ctx, output, propertyName, propertyDiffAction(oldExists, newExists), oldValue, newValue); err != nil {
			return err
		}
	}
	return nil
}

func writePropertyChange(ctx context.Context, output io.Writer, propertyName, action string, oldValue, newValue []byte) error {
	if _, err := fmt.Fprintf(output, "%s: %s\n", action, propertyName); err != nil {
		return fmt.Errorf("write property diff action: %w", err)
	}
	if propertyName == props.Mergeinfo {
		wrote, err := writeMergeinfoDiff(output, oldValue, newValue)
		if err != nil || wrote {
			return err
		}
	}
	if err := internaldiff.WriteProperty(ctx, output, oldValue, newValue); err != nil {
		return fmt.Errorf("write property diff: %w", err)
	}
	return nil
}

func propertyDiffAction(oldExists, newExists bool) string {
	if !oldExists {
		return "Added"
	}
	if !newExists {
		return "Deleted"
	}
	return "Modified"
}

func writeMergeinfoDiff(output io.Writer, oldValue, newValue []byte) (bool, error) {
	oldInfo, oldErr := mergeinfo.Parse(string(oldValue))
	newInfo, newErr := mergeinfo.Parse(string(newValue))
	if oldErr != nil || newErr != nil {
		return false, nil //nolint:nilerr // fall back to plain property diff when mergeinfo is malformed
	}
	removed, added := mergeinfo.Diff(oldInfo, newInfo, true)
	if _, err := fmt.Fprintf(output, "## -0,%d +0,%d ##\n", len(removed), len(added)); err != nil {
		return false, fmt.Errorf("write mergeinfo header: %w", err)
	}
	for _, change := range []struct {
		label string
		info  mergeinfo.Mergeinfo
	}{{"Reverse-merged", removed}, {"Merged", added}} {
		for _, key := range slices.Sorted(maps.Keys(change.info)) {
			if _, err := fmt.Fprintf(output, "   %s %s:r%s\n", change.label, key, change.info[key]); err != nil {
				return false, fmt.Errorf("write mergeinfo entry: %w", err)
			}
		}
	}
	return true, nil
}
