package client

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	"github.com/otuschhoff/go-svn/wc"
)

// PatchOptions controls matching, direction and working copy changes.
// Notify receives path states, skip reasons and individual hunk outcomes.
type PatchOptions struct {
	Strip                                 int
	DryRun, ReverseDiff, IgnoreWhitespace bool
	Notify                                notify.Func
}

type patchRun struct {
	PatchOptions
	db             *wc.Database
	root           string
	added, deleted map[string]bool
}

// Patch applies a unified or Git diff to a working copy directory. Rejected
// hunks are reported through Notify and saved alongside the target.
func (client *Client) Patch(ctx context.Context, patchFile, wcPath string, options PatchOptions) (resultErr error) {
	if options.Strip < 0 {
		return svn.NewError(svn.ErrIncorrectParams, "strip count must be positive")
	}
	patches, err := loadPatchFile(patchFile, options)
	if err != nil {
		return err
	}
	root, err := validatePatchRoot(wcPath)
	if err != nil {
		return err
	}
	db, err := wc.Open(ctx, root, wc.Options{Callbacks: client.Callbacks, Writable: true})
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil && resultErr == nil {
			resultErr = closeErr
		}
	}()
	r := patchRun{options, db, root, map[string]bool{}, map[string]bool{}}
	return db.WithLock(ctx, root, false, func() error {
		if !options.DryRun {
			if err := db.VerifyNoWork(ctx); err != nil {
				return err
			}
		}
		for _, p := range patches {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := r.apply(ctx, p); err != nil {
				return err
			}
		}
		return nil
	})
}

func loadPatchFile(patchFile string, options PatchOptions) ([]filePatch, error) {
	patchFile, err := filepath.Abs(patchFile)
	if err != nil {
		return nil, fmt.Errorf("resolve patch file %q: %w", patchFile, err)
	}
	patchHandle, err := os.Open(patchFile) //nolint:gosec // user-requested patch input path
	if errors.Is(err, os.ErrNotExist) {
		return nil, svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("'%s' does not exist", patchFile))
	}
	if err != nil {
		return nil, fmt.Errorf("open patch %s: %w", patchFile, err)
	}
	defer func() { _ = patchHandle.Close() }()
	file, err := patchHandle.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat patch %s: %w", patchFile, err)
	}
	if !file.Mode().IsRegular() {
		return nil, svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("'%s' is not a file", patchFile))
	}
	return parsePatchReader(patchHandle, options)
}

func validatePatchRoot(wcPath string) (string, error) {
	root, err := filepath.Abs(wcPath)
	if err != nil {
		return "", fmt.Errorf("resolve working copy path %q: %w", wcPath, err)
	}
	st, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return "", svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("'%s' does not exist", root))
	}
	if err != nil {
		return "", fmt.Errorf("stat working copy %s: %w", root, err)
	}
	if !st.IsDir() {
		return "", svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("'%s' is not a directory", root))
	}
	return root, nil
}

func (r *patchRun) send(n notify.Notify) {
	if r.Notify != nil {
		r.Notify(n)
	}
}

func (r *patchRun) status(path string, text, property byte) {
	r.send(notify.Notify{Action: notify.ActionUpdateUpdate, Path: path, ContentState: text, PropertyState: property})
}

func (r *patchRun) skip(path, reason string) error {
	r.send(notify.Notify{Action: notify.ActionSkip, Path: path, SkipReason: reason})
	return nil
}

const (
	patchNullPath     = "/dev/null"
	patchLinkPrefix   = "link "
	patchRejectSuffix = ".svnpatch.rej"
	patchFileMode     = os.FileMode(0o644)
	patchExecBits     = os.FileMode(0o111)
)

func (p filePatch) target() string {
	if p.old == patchNullPath {
		return p.new
	}
	if p.move || p.copy || p.new == patchNullPath {
		return p.old
	}
	a, b := p.old, p.new
	for _, d := range []int{strings.Count(a, "/") - strings.Count(b, "/"), len(filepath.Base(a)) - len(filepath.Base(b)), len(a) - len(b)} {
		if d < 0 {
			return a
		}
		if d > 0 {
			return b
		}
	}
	return b
}

// Never traverse a symlink or enter WC administration data. The leaf may
// itself be a versioned symlink; it is read with Readlink and replaced.
func (r *patchRun) resolve(name string, strip int) (string, bool) {
	rel, ok := r.stripToLocal(name, strip)
	if !ok {
		return rel, false
	}
	path := r.root
	for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
		if strings.EqualFold(strings.TrimRight(part, " ."), ".svn") || strings.EqualFold(part, "_svn") {
			return rel, false
		}
		if path != r.root {
			if blocked, obstructed := checkIntermediatePatchDir(path); blocked {
				if obstructed {
					return filepath.Join(r.root, rel), false
				}
				return rel, false
			}
		}
		path = filepath.Join(path, part)
	}
	return path, true
}

func (r *patchRun) stripToLocal(name string, strip int) (string, bool) {
	name = filepath.Clean(filepath.FromSlash(name))
	for range strip {
		if name == "" {
			return name, false
		}
		_, name, _ = strings.Cut(name, string(filepath.Separator))
	}
	if name == "" {
		name = "."
	}
	if filepath.IsAbs(name) {
		rel, err := filepath.Rel(r.root, name)
		if err != nil || !filepath.IsLocal(rel) {
			return name, false
		}
		name = rel
	}
	if !filepath.IsLocal(name) || strings.ContainsRune(name, 0) {
		return name, false
	}
	return name, true
}

// checkIntermediatePatchDir reports (blocked, obstructed) for a directory on the patch path.
func checkIntermediatePatchDir(path string) (bool, bool) {
	st, err := os.Lstat(path)
	if err != nil {
		return !errors.Is(err, os.ErrNotExist), true
	}
	if !st.IsDir() {
		return true, true
	}
	if _, e := os.Lstat(filepath.Join(path, ".svn")); !errors.Is(e, os.ErrNotExist) {
		return true, false
	}
	return false, false
}

// If a versioned directory is obstructed by an internal symlink, allow
// text edits only between two normal, versioned files in this working copy.
func (r *patchRun) obstructed(ctx context.Context, path string, p filePatch) error {
	hs := p.hunks[""]
	if len(p.hunks) != 1 || len(hs) == 0 || hs[0].next == 0 || hs[0].start == 0 || p.add || p.del || p.move || p.copy || len(p.binary) > 0 {
		return r.skip(path, "obstructed")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return r.skip(path, "obstructed")
	}
	actual, ok := r.resolve(filepath.Join(parent, filepath.Base(path)), 0)
	if !ok || actual == path {
		return r.skip(path, "obstructed")
	}
	for _, f := range []string{path, actual} {
		info, err := r.db.Info(ctx, f)
		if err != nil || info.Kind != svn.NodeFile || info.Schedule != wc.ScheduleNormal || info.Conflict != nil {
			return r.skip(path, "obstructed")
		}
	}
	if st, e := os.Lstat(actual); e != nil || !st.Mode().IsRegular() {
		return r.skip(path, "obstructed")
	}
	p.old, p.new = actual, actual
	child := *r
	child.Strip = 0
	child.Notify = func(n notify.Notify) { n.Path = path; r.send(n) }
	return child.apply(ctx, p)
}

type patchTarget struct {
	patch       filePatch
	name        string
	path, dst   string
	info        *wc.Info
	adding      bool
	exists      bool
	dir, link   bool
	gitLink     bool
	source      string
	mode        os.FileMode
	working     svn.Props
	keywords    props.KeywordValues
	result      string
	text, prop  byte
	events      []notify.Notify
	reject      strings.Builder
	add, delete bool
}

func (r *patchRun) apply(ctx context.Context, p filePatch) error {
	if len(p.hunks) == 0 && len(p.binary) == 0 && !p.add && !p.del && !p.move && !p.copy {
		return nil
	}
	target, done, err := r.prepareTarget(ctx, p)
	if err != nil || done {
		return err
	}
	if err = r.readTargetSource(target); err != nil {
		return err
	}
	done, err = r.computePatchResult(target)
	if err != nil || done {
		return err
	}
	return r.commitPatchTarget(ctx, target)
}

func (r *patchRun) prepareTarget(ctx context.Context, p filePatch) (*patchTarget, bool, error) {
	name := p.target()
	path, ok := r.resolve(name, r.Strip)
	if !ok && path == "" {
		return nil, true, svn.NewError(svn.ErrClientPatchBadStripCount, fmt.Sprintf("Cannot strip %d components from '%s'", r.Strip, name))
	}
	if !ok {
		if filepath.IsAbs(path) && strings.HasPrefix(path, r.root+string(filepath.Separator)) {
			return nil, true, r.obstructed(ctx, path, p)
		}
		return nil, true, r.skip(path, "missing")
	}
	info, err := r.db.Info(ctx, path)
	if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
		return nil, true, err
	}
	adding := isPatchAdding(p)
	path, info, p, done, err := r.followMovedTarget(ctx, path, info, p, adding)
	if err != nil || done {
		return nil, true, err
	}
	t := &patchTarget{patch: p, name: name, path: path, dst: path, info: info, adding: adding, text: ' ', prop: ' ', mode: patchFileMode}
	done, err = r.inspectTargetDisk(t)
	if err != nil || done {
		return nil, true, err
	}
	done, err = r.resolveMoveCopyDest(t)
	return t, done, err
}

func isPatchAdding(p filePatch) bool {
	hunks := p.hunks[""]
	adding := p.add || len(hunks) > 0 && hunks[0].start == 0
	if p.git || len(hunks) != 0 || len(p.binary) != 0 || p.del || p.move || p.copy || len(p.hunks) == 0 {
		return adding
	}
	for _, hs := range p.hunks {
		if hs[0].start != 0 {
			return false
		}
	}
	return true
}

func (r *patchRun) followMovedTarget(ctx context.Context, path string, info *wc.Info, p filePatch, adding bool) (string, *wc.Info, filePatch, bool, error) {
	if info == nil || info.MovedTo == "" {
		return path, info, p, false, nil
	}
	if p.move {
		if dest, ok := r.resolve(p.new, r.Strip); ok && dest == info.MovedTo {
			if len(p.hunks) == 0 {
				r.status(dest, 'G', ' ')
				return path, info, p, true, nil
			}
			p.move = false
		}
	}
	if adding || p.move {
		return path, info, p, false, nil
	}
	moved, ok := r.resolve(info.MovedTo, 0)
	if !ok {
		return moved, info, p, true, r.skip(moved, "missing")
	}
	movedInfo, err := r.db.Info(ctx, moved)
	return moved, movedInfo, p, false, err
}

func (r *patchRun) inspectTargetDisk(t *patchTarget) (bool, error) {
	st, err := os.Lstat(t.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return true, fmt.Errorf("stat patch target %s: %w", t.path, err)
	}
	if r.DryRun && r.deleted[t.path] {
		st = nil
	}
	t.exists = st != nil
	t.dir = st != nil && st.IsDir()
	t.link = st != nil && st.Mode()&os.ModeSymlink != 0
	if st != nil && !t.dir && !t.link {
		t.mode = st.Mode().Perm()
	}
	if reason, skip := skipReasonForDisk(t, st); skip {
		return true, r.skip(t.path, reason)
	}
	if t.info == nil {
		t.info = &wc.Info{Kind: svn.NodeFile, Path: t.path}
	}
	return false, nil
}

func skipReasonForDisk(t *patchTarget, st os.FileInfo) (string, bool) {
	if t.exists && t.info != nil && t.info.Schedule == wc.ScheduleDelete {
		return "", true
	}
	if st != nil && (t.info == nil || t.dir != (t.info.Kind == svn.NodeDir) || t.link != (len(t.info.WorkingProperties[props.Special]) != 0) || !t.dir && !t.link && !st.Mode().IsRegular()) {
		return "obstructed", true
	}
	return skipReasonForTarget(t)
}

func skipReasonForTarget(t *patchTarget) (string, bool) {
	hunks := t.patch.hunks[""]
	if t.info != nil && t.info.Conflict != nil {
		return "", true
	}
	if t.dir && (len(hunks) > 0 || t.patch.del || t.patch.move || t.patch.copy || len(t.patch.binary) > 0) {
		return "", true
	}
	if !t.exists && t.info != nil && t.info.Schedule == wc.ScheduleDelete && !t.patch.del && (!t.adding && len(hunks) == 0 && len(t.patch.binary) == 0 || t.adding && t.patch.git && !t.patch.add) {
		return "", true
	}
	if !t.exists && !t.adding && (t.info == nil || t.info.Schedule != wc.ScheduleDelete) && (len(hunks) == 0 || hunks[0].next != 0) {
		return "missing", true
	}
	return "", false
}

func (r *patchRun) resolveMoveCopyDest(t *patchTarget) (bool, error) {
	if !t.patch.move && !t.patch.copy {
		return false, nil
	}
	dst, ok := r.resolve(t.patch.new, r.Strip)
	if !ok && dst == "" {
		return true, svn.ErrClientPatchBadStripCount
	}
	if !ok || !t.exists || dst == r.root {
		return true, r.skip(dst, "missing")
	}
	if _, e := os.Lstat(dst); !errors.Is(e, os.ErrNotExist) || r.added[dst] {
		if t.patch.move {
			return true, r.skip(t.path, "")
		}
		return true, r.skip(dst, "obstructed")
	}
	t.dst = dst
	return false, nil
}

func (r *patchRun) readTargetSource(t *patchTarget) error {
	t.gitLink = symlinkMode(t.patch.oldMode) || symlinkMode(t.patch.newMode)
	src, err := readPatchFileSource(t.path, t.exists, t.dir, t.link, t.gitLink)
	if err != nil {
		return err
	}
	t.source = src
	t.working = t.info.WorkingProperties.Clone()
	if t.working == nil || !t.exists {
		t.working = svn.Props{}
	}
	t.keywords = props.ParseKeywords(string(t.working[props.Keywords]), props.KeywordContext{
		Author: t.info.ChangedAuthor, Basename: filepath.Base(t.path), Date: t.info.ChangedDate,
		Path: t.info.RepositoryPath, Revision: t.info.ChangedRevision, RootURL: t.info.RepositoryRoot, URL: t.info.URL,
	})
	if len(t.keywords) > 0 && len(t.patch.hunks[""]) > 0 {
		if err := contractPatchKeywords(t); err != nil {
			return err
		}
	}
	t.result = t.source
	return nil
}

func readPatchFileSource(path string, exists, dir, link, gitLink bool) (string, error) {
	if link {
		target, err := os.Readlink(path)
		if err != nil {
			return "", fmt.Errorf("read patch symlink %s: %w", path, err)
		}
		if !gitLink {
			return patchLinkPrefix + target, nil
		}
		return target, nil
	}
	if !exists || dir {
		return "", nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // path is validated within the working copy by resolve
	if err != nil {
		return "", fmt.Errorf("read patch target %s: %w", path, err)
	}
	return string(data), nil
}

func contractPatchKeywords(t *patchTarget) error {
	contract := func(s string) (string, error) {
		var b strings.Builder
		if err := props.Translate(strings.NewReader(s), &b, "", t.keywords, false, true); err != nil {
			return "", fmt.Errorf("contract patch keywords: %w", err)
		}
		return b.String(), nil
	}
	var err error
	if t.source, err = contract(t.source); err != nil {
		return err
	}
	for _, h := range t.patch.hunks[""] {
		for _, view := range [][]string{h.old, h.new} {
			for i, s := range view {
				if view[i], err = contract(s); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (r *patchRun) computePatchResult(t *patchTarget) (bool, error) {
	if len(t.patch.binary) > 0 {
		if !applyBinaryPatch(t) {
			return true, r.skip(t.path, "")
		}
	}
	for _, prop := range slices.Sorted(maps.Keys(t.patch.hunks)) {
		r.applyHunkGroup(t, prop)
	}
	t.add = !t.exists && t.adding && t.text != 'C'
	t.delete = t.exists && !t.dir && t.reject.Len() == 0 && (t.patch.del || !t.patch.git && t.text == 'U' && t.result == "" && t.source != "")
	if t.patch.undoCopy && t.exists && !t.info.Copied {
		return true, r.skip(t.path, "")
	}
	if t.delete && !t.patch.undoCopy && t.result != "" && len(t.patch.hunks[""]) > 0 {
		t.delete = false
	}
	return false, nil
}

func applyBinaryPatch(t *patchTarget) bool {
	if len(t.patch.binary) < 2 {
		return false
	}
	result, err := t.patch.binary[0].apply(t.source)
	old, revErr := t.patch.binary[1].apply(result)
	if err == nil && revErr == nil && old == t.source {
		t.result = result
		t.text = 'U'
		return true
	}
	base, revErr := t.patch.binary[1].apply(t.source)
	if revErr != nil {
		return false
	}
	next, fwdErr := t.patch.binary[0].apply(base)
	if fwdErr != nil || next != t.source {
		return false
	}
	t.result = t.source
	t.text = 'G'
	return true
}

func (r *patchRun) applyHunkGroup(t *patchTarget, prop string) {
	hs := t.patch.hunks[prop]
	src, present := t.source, t.exists
	state := &t.text
	if prop != "" {
		if hs[0].raw == "" && t.patch.del && t.text == 'C' {
			return
		}
		v, ok := t.working[prop]
		src, present = string(v), ok
		state = &t.prop
	}
	next, matches := applyHunks(src, present, hs, r.IgnoreWhitespace)
	if prop == "" && t.exists && src == "" && hs[0].next == 0 && !t.patch.del {
		matches[0].state = 'G'
	}
	if prop == "" {
		t.result = next
	} else {
		applyPropertyHunkResult(t, prop, hs, next, matches)
	}
	for _, m := range matches {
		recordOneHunkMatch(t, prop, m, state)
	}
}

func applyPropertyHunkResult(t *patchTarget, prop string, hs []patchHunk, next string, matches []patchMatch) {
	if !slices.ContainsFunc(matches, func(m patchMatch) bool { return m.state == 'U' }) {
		return
	}
	if hs[0].next == 0 && next == "" {
		delete(t.working, prop)
		return
	}
	v, err := props.Canonicalize(prop, []byte(next), t.info.Kind)
	if err != nil {
		for i := range matches {
			matches[i].state = 'C'
		}
		return
	}
	t.working[prop] = v
}

func recordOneHunkMatch(t *patchTarget, prop string, m patchMatch, state *byte) {
	if m.state == 'C' {
		if prop != "" {
			fmt.Fprintf(&t.reject, "Property: %s\n", prop)
		}
		fmt.Fprintln(&t.reject, m.header(prop))
		t.reject.WriteString(m.raw)
	}
	if *state == ' ' || m.state == 'C' || m.state == 'U' && *state != 'C' {
		*state = m.state
	}
	offset := m.line - m.start
	if m.state == 'U' && (offset == 0 && m.fuzz == 0 || prop != "" && m.start == 0) {
		return
	}
	if m.start == 0 {
		offset = 0
	}
	t.events = append(t.events, notify.Notify{
		Action: notify.ActionPatchHunk, Path: t.path, PropertyName: prop,
		HunkHeader: m.header(prop), ContentState: m.state, HunkOffset: offset, HunkFuzz: m.fuzz,
	})
}

func (r *patchRun) commitPatchTarget(ctx context.Context, t *patchTarget) error {
	if skipped, err := r.ensurePatchParents(ctx, t); err != nil || skipped {
		return err
	}
	if t.delete {
		return r.deletePatchTarget(ctx, t)
	}
	if !r.DryRun {
		if err := r.writePatchedTarget(ctx, t); err != nil {
			return err
		}
	}
	r.notifyPatchedTarget(t)
	return nil
}

func (r *patchRun) ensurePatchParents(ctx context.Context, t *patchTarget) (bool, error) {
	if !t.add && t.dst == t.path {
		return false, nil
	}
	if t.dst == r.root {
		return true, r.skip(t.dst, "")
	}
	err := r.parents(ctx, t.dst)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		return true, r.skip(t.dst, "missing")
	}
	return false, err
}

func (r *patchRun) deletePatchTarget(ctx context.Context, t *patchTarget) error {
	if !r.DryRun {
		force := len(t.patch.hunks[""]) > 0 || len(t.patch.binary) > 0 || t.patch.undoCopy
		if err := r.db.Delete(ctx, t.path, wc.DeleteOptions{Force: force}); err != nil {
			return err
		}
	}
	r.status(t.path, 'D', ' ')
	return r.prune(ctx, t.path)
}

func (r *patchRun) writePatchedTarget(ctx context.Context, t *patchTarget) error {
	if t.patch.move {
		if err := r.db.Move(ctx, t.path, t.dst, false); err != nil {
			return err
		}
	} else if t.patch.copy {
		if err := r.db.Copy(ctx, t.path, t.dst); err != nil {
			return err
		}
	}
	if err := r.installPatchedContent(t); err != nil {
		return err
	}
	if t.add {
		if err := r.db.Add(ctx, t.dst, wc.AddOptions{Depth: svn.DepthEmpty, NoAutoProps: true, DetectMIMEType: true}); err != nil {
			return err
		}
	}
	if err := r.writePatchedProperties(ctx, t); err != nil {
		return err
	}
	return r.writeTargetReject(t)
}

func (r *patchRun) installPatchedContent(t *patchTarget) error {
	special := len(t.working[props.Special]) > 0
	contentChanged := t.add || t.text == 'U' || t.result != t.source || special != t.link || string(t.working[props.Executable]) != string(t.info.WorkingProperties[props.Executable])
	if t.dir || (!t.exists && !t.add) || !contentChanged {
		return nil
	}
	result := t.result
	if special && !t.gitLink {
		result = strings.TrimPrefix(result, patchLinkPrefix)
	}
	if !special && len(t.patch.binary) == 0 {
		var b strings.Builder
		if err := props.Translate(strings.NewReader(result), &b, string(t.working[props.EOLStyle]), t.keywords, true, true); err != nil {
			return err
		}
		result = b.String()
	}
	mode := t.mode
	if len(t.working[props.Executable]) > 0 {
		mode |= patchExecBits
	} else if len(t.info.WorkingProperties[props.Executable]) > 0 {
		mode &^= patchExecBits
	}
	return installPatched(t.dst, result, mode, special)
}

func (r *patchRun) writePatchedProperties(ctx context.Context, t *patchTarget) error {
	if !t.exists && !t.add {
		return nil
	}
	for _, prop := range slices.Sorted(maps.Keys(t.patch.hunks)) {
		if prop == "" {
			continue
		}
		old, was := t.info.WorkingProperties[prop]
		v, now := t.working[prop]
		if !t.add && was == now && string(v) == string(old) {
			continue
		}
		if now && v == nil {
			v = []byte{}
		}
		if err := r.db.SetProperty(ctx, t.dst, prop, v, false); err != nil {
			return err
		}
	}
	return nil
}

func (r *patchRun) writeTargetReject(t *patchTarget) error {
	if t.reject.Len() == 0 {
		return nil
	}
	file := t.path + patchRejectSuffix
	if t.path == r.root {
		file = filepath.Join(t.path, "dir_conflicts"+patchRejectSuffix)
	}
	// As in libsvn_client/patch.c, use the closest parent that is still on disk.
	dir := filepath.Dir(file)
	for dir != r.root {
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	file = filepath.Join(dir, filepath.Base(file))
	left, right := t.name, t.name
	hunks := t.patch.hunks[""]
	if t.patch.del || len(hunks) == 1 && hunks[0].next == 0 {
		right = patchNullPath
	} else if t.patch.add {
		left = patchNullPath
	}
	body := fmt.Sprintf("--- %s\n+++ %s\n%s", left, right, t.reject.String())
	return writePatchReject(file, body)
}

func (r *patchRun) notifyPatchedTarget(t *patchTarget) {
	if t.add || t.dst != t.path {
		r.added[t.dst] = true
		r.status(t.dst, 'A', ' ')
		if t.patch.move {
			r.status(t.path, 'D', ' ')
		}
		return
	}
	r.status(t.path, t.text, t.prop)
	for _, event := range t.events {
		r.send(event)
	}
}

// Never overwrite a versioned file, a symlink or an earlier reject.
func writePatchReject(path, body string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, patchFileMode) //nolint:gosec // working-copy patch reject file respects umask
	if errors.Is(err, os.ErrExist) {
		f, err = os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	}
	if err != nil {
		return fmt.Errorf("create patch reject %s: %w", path, err)
	}
	_, err = f.WriteString(body)
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return fmt.Errorf("write patch reject %s: %w", path, err)
	}
	return nil
}

func installPatched(path, data string, mode os.FileMode, link bool) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".svnpatch-*")
	if err != nil {
		return fmt.Errorf("create patch temp file for %s: %w", path, err)
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if link {
		err = writePatchedSymlink(f, tmp, data)
	} else {
		err = writePatchedFile(f, data, mode)
	}
	if err != nil {
		return fmt.Errorf("write patched target %s: %w", path, err)
	}
	return svnio.Rename(tmp, path)
}

func writePatchedSymlink(f *os.File, tmp, target string) error {
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Remove(tmp); err != nil {
		return fmt.Errorf("remove temp file: %w", err)
	}
	if err := os.Symlink(target, tmp); err != nil {
		return fmt.Errorf("create symlink: %w", err)
	}
	return nil
}

func writePatchedFile(f *os.File, data string, mode os.FileMode) error {
	_, err := f.WriteString(data)
	if err == nil {
		err = f.Chmod(mode)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write file: %w", err)
	}
	return nil
}

func (r *patchRun) parents(ctx context.Context, path string) error {
	dirs, err := r.missingParentDirs(ctx, path)
	if err != nil {
		return err
	}
	slices.Reverse(dirs)
	for _, d := range dirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !r.DryRun {
			if err := r.db.Mkdir(ctx, d, false); err != nil {
				return err
			}
		}
		r.added[d] = true
		r.status(d, 'A', ' ')
	}
	return nil
}

func (r *patchRun) missingParentDirs(ctx context.Context, path string) ([]string, error) {
	var dirs []string
	for d := filepath.Dir(path); d != r.root && !r.added[d]; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		_, statErr := os.Lstat(d)
		if statErr == nil {
			if _, infoErr := r.db.Info(ctx, d); infoErr != nil {
				return nil, infoErr
			}
			break
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			return nil, fmt.Errorf("stat parent directory %s: %w", d, statErr)
		}
		if i, e := r.db.Info(ctx, d); e == nil && i.Schedule != wc.ScheduleDelete {
			return nil, svn.ErrWCPathNotFound
		} else if e != nil && !errors.Is(e, svn.ErrWCPathNotFound) {
			return nil, e
		}
		dirs = append(dirs, d)
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	return dirs, nil
}

func (r *patchRun) prune(ctx context.Context, path string) error {
	r.deleted[path] = true
	for d := filepath.Dir(path); d != r.root; {
		if err := ctx.Err(); err != nil {
			return err
		}
		empty, err := r.isPrunableDir(ctx, d)
		if err != nil || !empty {
			return err
		}
		if !r.DryRun {
			if err = r.db.Delete(ctx, d, wc.DeleteOptions{Force: true}); err != nil {
				return err
			}
		}
		r.deleted[d] = true
		r.status(d, 'D', ' ')
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	return nil
}

func (r *patchRun) isPrunableDir(ctx context.Context, d string) (bool, error) {
	empty := true
	err := r.db.Status(ctx, d, wc.StatusOptions{Depth: svn.DepthImmediates, NoIgnore: true, Verbose: true}, func(s *wc.Status) error {
		if s.Path != d && !r.deleted[s.Path] && s.NodeStatus != wc.StatusDeleted {
			empty = false
		}
		return nil
	})
	if err != nil || !empty || r.DryRun {
		return empty, err
	}
	entries, err := os.ReadDir(d)
	if err != nil {
		return false, fmt.Errorf("read directory %s: %w", d, err)
	}
	return len(entries) == 0, nil
}
