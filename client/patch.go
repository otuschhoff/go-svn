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
func (client *Client) Patch(ctx context.Context, patchFile, wcPath string, options PatchOptions) error {
	if options.Strip < 0 {
		return svn.NewError(svn.ErrIncorrectParams, "strip count must be positive")
	}
	file, err := openPatch(patchFile)
	if err != nil {
		return err
	}
	defer file.Close()
	root, err := patchRoot(wcPath)
	if err != nil {
		return err
	}
	patches, err := parsePatchReader(file, options)
	if err != nil {
		return err
	}
	_ = file.Close()
	db, err := wc.Open(ctx, root, wc.Options{Callbacks: client.Callbacks, Writable: !options.DryRun})
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	r := patchRun{options, db, root, map[string]bool{}, map[string]bool{}}
	for _, p := range patches {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.apply(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

func openPatch(name string) (*os.File, error) {
	name, err := filepath.Abs(name)
	if err != nil {
		return nil, fmt.Errorf("resolve patch file: %w", err)
	}
	f, err := os.Open(name) //nolint:gosec // user-requested patch input path
	if errors.Is(err, os.ErrNotExist) {
		return nil, svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("'%s' does not exist", name))
	}
	if err != nil {
		return nil, fmt.Errorf("open patch: %w", err)
	}
	stat, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat patch %s: %w", name, err)
	}
	if !stat.Mode().IsRegular() {
		_ = f.Close()
		return nil, svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("'%s' is not a file", name))
	}
	return f, nil
}

func patchRoot(wcPath string) (string, error) {
	root, err := filepath.Abs(wcPath)
	if err != nil {
		return "", fmt.Errorf("resolve patch target: %w", err)
	}
	stat, err := lstatIfExists(root)
	if err != nil {
		return "", err
	}
	if stat == nil {
		return "", svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("'%s' does not exist", root))
	}
	if !stat.IsDir() {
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

func (p filePatch) target() string {
	if p.old == "/dev/null" {
		return p.new
	}
	if p.move || p.copy || p.new == "/dev/null" {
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

// relativeName strips leading components from a patch path and makes it
// relative to the root. It returns false for a path that is not below the root.
func (r *patchRun) relativeName(name string, strip int) (string, bool) {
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
	return name, filepath.IsLocal(name) && !strings.ContainsRune(name, 0)
}

// Never traverse a symlink or enter WC administration data. The leaf may
// itself be a versioned symlink; it is read with Readlink and replaced.
func (r *patchRun) resolve(name string, strip int) (string, bool) {
	name, ok := r.relativeName(name, strip)
	if !ok {
		return name, false
	}
	path := r.root
	for _, part := range strings.Split(name, string(filepath.Separator)) {
		if isAdminName(part) {
			return name, false
		}
		if path != r.root {
			st, err := lstatIfExists(path)
			if err != nil || st != nil && !st.IsDir() {
				return filepath.Join(r.root, name), false
			}
			if st != nil && nestedWorkingCopy(path) {
				return name, false
			}
		}
		path = filepath.Join(path, part)
	}
	return path, true
}

func isAdminName(name string) bool {
	return strings.EqualFold(strings.TrimRight(name, " ."), ".svn") || strings.EqualFold(name, "_svn")
}

func nestedWorkingCopy(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".svn"))
	return !errors.Is(err, os.ErrNotExist)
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

// patchTarget is one file or directory of a patch and its place in the
// working copy.
type patchTarget struct {
	*patchRun
	p               filePatch
	hunks           []patchHunk // text hunks
	name, path, dst string      // dst differs from path for a move or copy
	info            *wc.Info
	stat            os.FileInfo // nil if missing on disk
	adding          bool        // the patch can create the file
	link, gitLink   bool        // the working node or the patch is a symlink
	mode            os.FileMode
	working         svn.Props
	keywords        props.KeywordValues
	source, result  string
	text, property  byte // notification states
	events          []notify.Notify
	reject          strings.Builder
}

func (r *patchRun) apply(ctx context.Context, p filePatch) error {
	if len(p.hunks) == 0 && len(p.binary) == 0 && !p.add && !p.del && !p.move && !p.copy {
		return nil
	}
	t := &patchTarget{patchRun: r, p: p, hunks: p.hunks[""], name: p.target(), mode: 0o644, text: ' ', property: ' '}
	path, ok := r.resolve(t.name, r.Strip)
	if !ok && path == "" {
		return svn.NewError(svn.ErrClientPatchBadStripCount, fmt.Sprintf("Cannot strip %d components from '%s'", r.Strip, t.name))
	}
	if !ok {
		if filepath.IsAbs(path) && strings.HasPrefix(path, r.root+string(filepath.Separator)) {
			return r.obstructed(ctx, path, p)
		}
		return r.skip(path, "missing")
	}
	t.path = path
	for _, step := range []func(context.Context) (bool, error){t.locate, t.check, t.findDestination, t.read, t.patchBinary} {
		if proceed, err := step(ctx); err != nil || !proceed {
			return err
		}
	}
	t.patchHunks()
	return t.finish(ctx)
}

// The steps below return false if they have already reported the outcome.

// locate reads the metadata and follows a local move.
func (t *patchTarget) locate(ctx context.Context) (bool, error) {
	info, err := t.db.Info(ctx, t.path)
	if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
		return false, err
	}
	t.adding = t.p.creates()
	if info != nil && info.MovedTo != "" {
		var proceed bool
		info, proceed, err = t.followLocalMove(ctx, info)
		if err != nil || !proceed {
			return false, err
		}
	}
	t.info = info
	stat, err := lstatIfExists(t.path)
	if err != nil {
		return false, err
	}
	if !t.DryRun || !t.deleted[t.path] {
		t.stat = stat
	}
	return true, nil
}

// followLocalMove changes the target to where the node has been moved. It
// returns the metadata there.
func (t *patchTarget) followLocalMove(ctx context.Context, info *wc.Info) (*wc.Info, bool, error) {
	if t.p.move {
		if dest, ok := t.resolve(t.p.new, t.Strip); ok && dest == info.MovedTo {
			if len(t.p.hunks) == 0 {
				t.status(dest, 'G', ' ')
				return nil, false, nil
			}
			t.p.move = false
		}
	}
	if t.adding || t.p.move {
		return info, true, nil
	}
	path, ok := t.resolve(info.MovedTo, 0)
	if !ok {
		return nil, false, t.skip(path, "missing")
	}
	t.path = path
	info, err := t.db.Info(ctx, path)
	return info, err == nil, err
}

// creates reports whether the patch starts from an empty or missing file.
func (p filePatch) creates() bool {
	if hunks := p.hunks[""]; len(hunks) > 0 {
		return p.add || hunks[0].start == 0
	}
	if p.git || len(p.binary) > 0 || p.del || p.move || p.copy || len(p.hunks) == 0 {
		return p.add
	}
	for _, hunks := range p.hunks {
		if hunks[0].start != 0 {
			return false
		}
	}
	return true
}

// check skips targets that the patch cannot change.
func (t *patchTarget) check(context.Context) (bool, error) {
	t.link = t.stat != nil && t.stat.Mode()&os.ModeSymlink != 0
	reason, skipped := "", false
	if t.stat != nil {
		reason, skipped = t.checkExisting()
	} else {
		reason, skipped = t.checkMissing()
	}
	if skipped {
		return false, t.skip(t.path, reason)
	}
	if t.info == nil {
		t.info = &wc.Info{Kind: svn.NodeFile, Path: t.path}
	}
	return true, nil
}

// checkExisting returns why a node on disk is skipped, if it is.
func (t *patchTarget) checkExisting() (string, bool) {
	info, dir := t.info, t.stat.IsDir()
	if info != nil && info.Schedule == wc.ScheduleDelete {
		return "", true
	}
	if info == nil || dir != (info.Kind == svn.NodeDir) || t.link != (len(info.WorkingProperties[props.Special]) != 0) || !dir && !t.link && !t.stat.Mode().IsRegular() {
		return "obstructed", true
	}
	return "", info.Conflict != nil || dir && (len(t.hunks) > 0 || t.p.del || t.p.move || t.p.copy || len(t.p.binary) > 0)
}

// checkMissing returns why a node missing on disk is skipped, if it is.
func (t *patchTarget) checkMissing() (string, bool) {
	if t.info != nil && t.info.Conflict != nil {
		return "", true
	}
	if t.info != nil && t.info.Schedule == wc.ScheduleDelete {
		unchanged := !t.adding && len(t.hunks) == 0 && len(t.p.binary) == 0
		return "", !t.p.del && (unchanged || t.adding && t.p.git && !t.p.add)
	}
	return "missing", !t.adding && (len(t.hunks) == 0 || t.hunks[0].next != 0)
}

// findDestination resolves the target of a move or copy.
func (t *patchTarget) findDestination(context.Context) (bool, error) {
	t.dst = t.path
	if !t.p.move && !t.p.copy {
		return true, nil
	}
	dst, ok := t.resolve(t.p.new, t.Strip)
	if !ok && dst == "" {
		return false, svn.ErrClientPatchBadStripCount
	}
	if !ok || t.stat == nil || dst == t.root {
		return false, t.skip(dst, "missing")
	}
	if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) || t.added[dst] {
		if t.p.move {
			return false, t.skip(t.path, "")
		}
		return false, t.skip(dst, "obstructed")
	}
	t.dst = dst
	return true, nil
}

// read loads the working text and properties, without expanded keywords.
func (t *patchTarget) read(context.Context) (bool, error) {
	t.gitLink = symlinkMode(t.p.oldMode) || symlinkMode(t.p.newMode)
	if err := t.readSource(); err != nil {
		return false, fmt.Errorf("read patch target: %w", err)
	}
	info := t.info
	t.working = info.WorkingProperties.Clone()
	if t.working == nil || t.stat == nil {
		t.working = svn.Props{}
	}
	t.keywords = props.ParseKeywords(string(t.working[props.Keywords]), props.KeywordContext{Author: info.ChangedAuthor, Basename: filepath.Base(t.path), Date: info.ChangedDate, Path: info.RepositoryPath, Revision: info.ChangedRevision, RootURL: info.RepositoryRoot, URL: info.URL})
	if len(t.keywords) > 0 && len(t.hunks) > 0 {
		t.contractKeywords()
	}
	t.result = t.source
	return true, nil
}

func (t *patchTarget) readSource() error {
	if t.link {
		target, err := os.Readlink(t.path)
		if !t.gitLink {
			target = "link " + target
		}
		t.source = target
		return err //nolint:wrapcheck // the caller adds context
	}
	if t.stat == nil || t.stat.IsDir() {
		return nil
	}
	data, err := os.ReadFile(t.path)
	t.source = string(data)
	t.mode = t.stat.Mode().Perm()
	return err //nolint:wrapcheck // the caller adds context
}

func (t *patchTarget) contractKeywords() {
	contract := func(s string) string {
		var b strings.Builder
		_ = props.Translate(strings.NewReader(s), &b, "", t.keywords, false, true)
		return b.String()
	}
	t.source = contract(t.source)
	for _, h := range t.hunks {
		for _, view := range [][]string{h.old, h.new} {
			for i, s := range view {
				view[i] = contract(s)
			}
		}
	}
}

// patchBinary applies a binary patch, or finds that it is already applied.
func (t *patchTarget) patchBinary(context.Context) (bool, error) {
	if len(t.p.binary) == 0 {
		return true, nil
	}
	forward, reverse := t.p.binary[0], t.p.binary[1]
	if result, err := forward.apply(t.source); err == nil {
		if old, err := reverse.apply(result); err == nil && old == t.source {
			t.result, t.text = result, 'U'
			return true, nil
		}
	}
	if base, err := reverse.apply(t.source); err == nil {
		if next, err := forward.apply(base); err == nil && next == t.source {
			t.text = 'G'
			return true, nil
		}
	}
	return false, t.skip(t.path, "")
}

func (t *patchTarget) patchHunks() {
	for _, prop := range slices.Sorted(maps.Keys(t.p.hunks)) {
		hunks := t.p.hunks[prop]
		if prop == "" {
			next, matches := applyHunks(t.source, t.stat != nil, hunks, t.IgnoreWhitespace)
			if t.stat != nil && t.source == "" && hunks[0].next == 0 && !t.p.del {
				matches[0].state = 'G'
			}
			t.result = next
			t.report(prop, matches, &t.text)
			continue
		}
		if hunks[0].raw == "" && t.p.del && t.text == 'C' {
			continue
		}
		value, present := t.working[prop]
		next, matches := applyHunks(string(value), present, hunks, t.IgnoreWhitespace)
		t.setProperty(prop, next, hunks[0].next == 0, matches)
		t.report(prop, matches, &t.property)
	}
}

// setProperty stores a patched value. An invalid value rejects all hunks.
func (t *patchTarget) setProperty(prop, value string, deletes bool, matches []patchMatch) {
	if !slices.ContainsFunc(matches, func(m patchMatch) bool { return m.state == 'U' }) {
		return
	}
	if deletes && value == "" {
		delete(t.working, prop)
		return
	}
	canonical, err := props.Canonicalize(prop, []byte(value), t.info.Kind)
	if err != nil {
		for i := range matches {
			matches[i].state = 'C'
		}
		return
	}
	t.working[prop] = canonical
}

// report updates state and collects the rejected hunks and notifications.
func (t *patchTarget) report(prop string, matches []patchMatch, state *byte) {
	for _, m := range matches {
		if m.state == 'C' {
			t.rejectHunk(prop, m)
		}
		if *state == ' ' || m.state == 'C' || m.state == 'U' && *state != 'C' {
			*state = m.state
		}
		offset := m.line - m.start
		if m.state == 'U' && (offset == 0 && m.fuzz == 0 || prop != "" && m.start == 0) {
			continue
		}
		if m.start == 0 {
			offset = 0
		}
		t.events = append(t.events, notify.Notify{Action: notify.ActionPatchHunk, Path: t.path, PropertyName: prop, HunkHeader: m.header(prop), ContentState: m.state, HunkOffset: offset, HunkFuzz: m.fuzz})
	}
}

func (t *patchTarget) rejectHunk(prop string, m patchMatch) {
	if prop != "" {
		fmt.Fprintf(&t.reject, "Property: %s\n", prop)
	}
	fmt.Fprintln(&t.reject, m.header(prop))
	t.reject.WriteString(m.raw)
}

// deletes reports whether the patched node goes away.
func (t *patchTarget) deletes() bool {
	if t.stat == nil || t.stat.IsDir() || t.reject.Len() > 0 {
		return false
	}
	if t.result != "" && !t.p.undoCopy && len(t.hunks) > 0 {
		return false
	}
	return t.p.del || !t.p.git && t.text == 'U' && t.result == "" && t.source != ""
}

// finish installs the result and reports it.
func (t *patchTarget) finish(ctx context.Context) error {
	if t.p.undoCopy && t.stat != nil && !t.info.Copied {
		return t.skip(t.path, "")
	}
	add := t.stat == nil && t.adding && t.text != 'C'
	created := add || t.dst != t.path
	if created && t.dst == t.root {
		return t.skip(t.dst, "")
	}
	if created {
		err := t.parents(ctx, t.dst)
		if errors.Is(err, svn.ErrWCPathNotFound) {
			return t.skip(t.dst, "missing")
		}
		if err != nil {
			return err
		}
	}
	if t.deletes() {
		return t.remove(ctx)
	}
	if !t.DryRun {
		if err := t.write(ctx, add); err != nil {
			return err
		}
	}
	t.notifyResult(created)
	return nil
}

func (t *patchTarget) notifyResult(created bool) {
	if created {
		t.added[t.dst] = true
		t.status(t.dst, 'A', ' ')
		if t.p.move {
			t.status(t.path, 'D', ' ')
		}
		return
	}
	t.status(t.path, t.text, t.property)
	for _, event := range t.events {
		t.send(event)
	}
}

func (t *patchTarget) remove(ctx context.Context) error {
	if !t.DryRun {
		if err := t.db.Delete(ctx, t.path, wc.DeleteOptions{Force: len(t.hunks) > 0 || len(t.p.binary) > 0 || t.p.undoCopy}); err != nil {
			return err
		}
	}
	t.status(t.path, 'D', ' ')
	return t.prune(ctx, t.path)
}

func (t *patchTarget) write(ctx context.Context, add bool) error {
	var err error
	if t.p.move {
		err = t.db.Move(ctx, t.path, t.dst, false)
	} else if t.p.copy {
		err = t.db.Copy(ctx, t.path, t.dst)
	}
	if err != nil {
		return err
	}
	if add || t.changed() {
		if err := t.install(); err != nil {
			return err
		}
	}
	if add {
		if err := t.db.Add(ctx, t.dst, wc.AddOptions{Depth: svn.DepthEmpty, NoAutoProps: true, DetectMIMEType: true}); err != nil {
			return err
		}
	}
	if add || t.stat != nil {
		if err := t.writeProperties(ctx, add); err != nil {
			return err
		}
	}
	return t.writeRejects()
}

// changed reports whether an existing file needs to be written.
func (t *patchTarget) changed() bool {
	if t.stat == nil || t.stat.IsDir() {
		return false
	}
	special := len(t.working[props.Special]) > 0
	return t.text == 'U' || t.result != t.source || special != t.link || string(t.working[props.Executable]) != string(t.info.WorkingProperties[props.Executable])
}

func (t *patchTarget) install() error {
	special := len(t.working[props.Special]) > 0
	if special && !t.gitLink {
		t.result = strings.TrimPrefix(t.result, "link ")
	}
	if !special && len(t.p.binary) == 0 {
		var b strings.Builder
		if err := props.Translate(strings.NewReader(t.result), &b, string(t.working[props.EOLStyle]), t.keywords, true, true); err != nil {
			return err
		}
		t.result = b.String()
	}
	if len(t.working[props.Executable]) > 0 {
		t.mode |= 0o111
	} else if len(t.info.WorkingProperties[props.Executable]) > 0 {
		t.mode &^= 0o111
	}
	return installPatched(t.dst, t.result, t.mode, special)
}

func (t *patchTarget) writeProperties(ctx context.Context, add bool) error {
	// A fixed order: a binary svn:mime-type set first rejects svn:eol-style.
	for _, prop := range slices.Sorted(maps.Keys(t.p.hunks)) {
		if prop == "" {
			continue
		}
		old, was := t.info.WorkingProperties[prop]
		value, now := t.working[prop]
		if !add && was == now && string(value) == string(old) {
			continue
		}
		if now && value == nil {
			value = []byte{}
		}
		if err := t.db.SetProperty(ctx, t.dst, prop, value, false); err != nil {
			return err
		}
	}
	return nil
}

func (t *patchTarget) writeRejects() error {
	if t.reject.Len() == 0 {
		return nil
	}
	file := t.path + ".svnpatch.rej"
	if t.path == t.root {
		file = filepath.Join(t.path, "dir_conflicts.svnpatch.rej")
	}
	left, right := t.name, t.name
	if t.p.del || len(t.hunks) == 1 && t.hunks[0].next == 0 {
		right = "/dev/null"
	} else if t.p.add {
		left = "/dev/null"
	}
	return writePatchReject(file, fmt.Sprintf("--- %s\n+++ %s\n%s", left, right, t.reject.String()))
}

// Never overwrite a versioned file, a symlink or an earlier reject.
func writePatchReject(path, body string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // working-copy patch reject file respects umask
	if errors.Is(err, os.ErrExist) {
		f, err = os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	}
	if err != nil {
		return fmt.Errorf("create reject file: %w", err)
	}
	_, err = f.WriteString(body)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write reject file: %w", err)
	}
	return nil
}

func installPatched(path, data string, mode os.FileMode, link bool) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".svnpatch-*")
	if err != nil {
		return fmt.Errorf("create patched file: %w", err)
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if link {
		err = replaceWithLink(f, data)
	} else {
		_, err = f.WriteString(data)
		if err == nil {
			err = f.Chmod(mode)
		}
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
	}
	if err != nil {
		return fmt.Errorf("write patched file: %w", err)
	}
	return svnio.Rename(tmp, path)
}

// replaceWithLink replaces an open temporary file by a symlink.
func replaceWithLink(f *os.File, target string) error {
	if err := f.Close(); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	if err := os.Remove(f.Name()); err != nil {
		return fmt.Errorf("remove: %w", err)
	}
	if err := os.Symlink(target, f.Name()); err != nil {
		return fmt.Errorf("link: %w", err)
	}
	return nil
}

// parents schedules the missing parents of path for addition.
func (r *patchRun) parents(ctx context.Context, path string) error {
	var dirs []string
	for d := filepath.Dir(path); d != r.root && !r.added[d]; d = filepath.Dir(d) {
		exists, err := r.parentExists(ctx, d)
		if err != nil {
			return err
		}
		if exists {
			break
		}
		dirs = append(dirs, d)
	}
	slices.Reverse(dirs)
	for _, d := range dirs {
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

// parentExists returns ErrWCPathNotFound for a directory that is unversioned
// or missing on disk.
func (r *patchRun) parentExists(ctx context.Context, dir string) (bool, error) {
	stat, err := lstatIfExists(dir)
	if err != nil {
		return false, err
	}
	info, err := r.db.Info(ctx, dir)
	if stat != nil {
		return err == nil, err
	}
	if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
		return false, err
	}
	if err == nil && info.Schedule != wc.ScheduleDelete {
		return false, svn.ErrWCPathNotFound
	}
	return false, nil
}

// prune deletes the parents that a deletion has left empty.
func (r *patchRun) prune(ctx context.Context, path string) error {
	r.deleted[path] = true
	for d := filepath.Dir(path); d != r.root; d = filepath.Dir(d) {
		empty, err := r.isEmpty(ctx, d)
		if err != nil || !empty {
			return err
		}
		if !r.DryRun {
			if err := r.db.Delete(ctx, d, wc.DeleteOptions{Force: true}); err != nil {
				return err
			}
		}
		r.deleted[d] = true
		r.status(d, 'D', ' ')
	}
	return nil
}

func (r *patchRun) isEmpty(ctx context.Context, dir string) (bool, error) {
	empty := true
	err := r.db.Status(ctx, dir, wc.StatusOptions{Depth: svn.DepthImmediates, NoIgnore: true, Verbose: true}, func(s *wc.Status) error {
		if s.Path != dir && !r.deleted[s.Path] && s.NodeStatus != wc.StatusDeleted {
			empty = false
		}
		return nil
	})
	if err != nil || !empty || r.DryRun {
		return empty, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, fmt.Errorf("read patched directory: %w", err)
	}
	return len(entries) == 0, nil
}
