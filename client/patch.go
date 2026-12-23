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
	patchFile, err := filepath.Abs(patchFile)
	if err != nil {
		return err
	}
	patchHandle, err := os.Open(patchFile) //nolint:gosec // user-requested patch input path
	if errors.Is(err, os.ErrNotExist) {
		return svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("'%s' does not exist", patchFile))
	}
	if err != nil {
		return err
	}
	defer patchHandle.Close()
	file, err := patchHandle.Stat()
	if err != nil {
		return fmt.Errorf("stat patch %s: %w", patchFile, err)
	}
	if !file.Mode().IsRegular() {
		return svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("'%s' is not a file", patchFile))
	}
	root, err := filepath.Abs(wcPath)
	if err != nil {
		return err
	}
	st, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("'%s' does not exist", root))
	}
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("'%s' is not a directory", root))
	}
	patches, err := parsePatchReader(patchHandle, options)
	if err != nil {
		return err
	}
	_ = patchHandle.Close()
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

// Never traverse a symlink or enter WC administration data. The leaf may
// itself be a versioned symlink; it is read with Readlink and replaced.
func (r *patchRun) resolve(name string, strip int) (string, bool) {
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
	path := r.root
	for _, part := range strings.Split(name, string(filepath.Separator)) {
		if strings.EqualFold(strings.TrimRight(part, " ."), ".svn") || strings.EqualFold(part, "_svn") {
			return name, false
		}
		if path != r.root {
			st, err := os.Lstat(path)
			if err == nil && st.IsDir() {
				if _, e := os.Lstat(filepath.Join(path, ".svn")); !errors.Is(e, os.ErrNotExist) { //nolint:gosec // path is validated within working copy
					return name, false
				}
			}
			if err == nil && !st.IsDir() || err != nil && !errors.Is(err, os.ErrNotExist) {
				return filepath.Join(r.root, name), false
			}
		}
		path = filepath.Join(path, part)
	}
	return path, true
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

func (r *patchRun) apply(ctx context.Context, p filePatch) error {
	if len(p.hunks) == 0 && len(p.binary) == 0 && !p.add && !p.del && !p.move && !p.copy {
		return nil
	}
	name := p.target()
	path, ok := r.resolve(name, r.Strip)
	if !ok && path == "" {
		return svn.NewError(svn.ErrClientPatchBadStripCount, fmt.Sprintf("Cannot strip %d components from '%s'", r.Strip, name))
	}
	if !ok {
		if filepath.IsAbs(path) && strings.HasPrefix(path, r.root+string(filepath.Separator)) {
			return r.obstructed(ctx, path, p)
		}
		return r.skip(path, "missing")
	}
	info, err := r.db.Info(ctx, path)
	if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
		return err
	}
	hunks := p.hunks[""]
	adding := p.add || len(hunks) > 0 && hunks[0].start == 0
	if !p.git && len(hunks) == 0 && len(p.binary) == 0 && !p.del && !p.move && !p.copy && len(p.hunks) > 0 {
		adding = true
		for _, hs := range p.hunks {
			if hs[0].start != 0 {
				adding = false
			}
		}
	}
	if info != nil && info.MovedTo != "" && p.move {
		if dest, ok := r.resolve(p.new, r.Strip); ok && dest == info.MovedTo {
			if len(p.hunks) == 0 {
				r.status(dest, 'G', ' ')
				return nil
			}
			p.move = false
		}
	}
	if info != nil && info.MovedTo != "" && !adding && !p.move {
		path, ok = r.resolve(info.MovedTo, 0)
		if !ok {
			return r.skip(path, "missing")
		}
		info, err = r.db.Info(ctx, path)
		if err != nil {
			return err
		}
	}
	st, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	err = nil
	if r.DryRun && r.deleted[path] {
		st = nil
	}
	exists := st != nil
	if exists && info != nil && info.Schedule == wc.ScheduleDelete {
		return r.skip(path, "")
	}
	dir := exists && st.IsDir()
	link := exists && st.Mode()&os.ModeSymlink != 0
	if exists && (info == nil || dir != (info.Kind == svn.NodeDir) || link != (len(info.WorkingProperties[props.Special]) != 0) || !dir && !link && !st.Mode().IsRegular()) {
		return r.skip(path, "obstructed")
	}
	if info != nil && info.Conflict != nil {
		return r.skip(path, "")
	}
	if dir && (len(hunks) > 0 || p.del || p.move || p.copy || len(p.binary) > 0) {
		return r.skip(path, "")
	}
	if !exists && info != nil && info.Schedule == wc.ScheduleDelete && !p.del && (!adding && len(hunks) == 0 && len(p.binary) == 0 || adding && p.git && !p.add) {
		return r.skip(path, "")
	}
	if !exists && !adding && (info == nil || info.Schedule != wc.ScheduleDelete) && (len(hunks) == 0 || hunks[0].next != 0) {
		return r.skip(path, "missing")
	}
	if info == nil {
		info = &wc.Info{Kind: svn.NodeFile, Path: path}
	}
	dst := path
	if p.move || p.copy {
		dst, ok = r.resolve(p.new, r.Strip)
		if !ok && dst == "" {
			return svn.ErrClientPatchBadStripCount
		}
		if !ok || !exists || dst == r.root {
			return r.skip(dst, "missing")
		}
		if _, e := os.Lstat(dst); !errors.Is(e, os.ErrNotExist) || r.added[dst] {
			if p.move {
				return r.skip(path, "")
			}
			return r.skip(dst, "obstructed")
		}
	}
	gitLink := symlinkMode(p.oldMode) || symlinkMode(p.newMode)
	var source string
	mode := os.FileMode(0o644)
	if link {
		source, err = os.Readlink(path)
		if !gitLink {
			source = "link " + source
		}
	} else if exists && !dir {
		var data []byte
		data, err = os.ReadFile(path)
		source = string(data)
		mode = st.Mode().Perm()
	}
	if err != nil {
		return err
	}
	working := info.WorkingProperties.Clone()
	if working == nil || !exists {
		working = svn.Props{}
	}
	keywords := props.ParseKeywords(string(working[props.Keywords]), props.KeywordContext{Author: info.ChangedAuthor, Basename: filepath.Base(path), Date: info.ChangedDate, Path: info.RepositoryPath, Revision: info.ChangedRevision, RootURL: info.RepositoryRoot, URL: info.URL})
	if len(keywords) > 0 && len(hunks) > 0 {
		contract := func(s string) string {
			var b strings.Builder
			_ = props.Translate(strings.NewReader(s), &b, "", keywords, false, true)
			return b.String()
		}
		source = contract(source)
		for _, h := range hunks {
			for _, view := range [][]string{h.old, h.new} {
				for i, s := range view {
					view[i] = contract(s)
				}
			}
		}
	}
	result := source
	text, property := byte(' '), byte(' ')
	var events []notify.Notify
	var reject strings.Builder
	if len(p.binary) > 0 {
		result, err = p.binary[0].apply(source)
		old, e := p.binary[1].apply(result)
		if err == nil && e == nil && old == source {
			text = 'U'
		} else if base, e := p.binary[1].apply(source); e == nil {
			next, e := p.binary[0].apply(base)
			if e != nil || next != source {
				return r.skip(path, "")
			}
			result = source
			text = 'G'
		} else {
			return r.skip(path, "")
		}
	}
	for _, prop := range slices.Sorted(maps.Keys(p.hunks)) {
		hs := p.hunks[prop]
		src, present := source, exists
		state := &text
		if prop != "" {
			if hs[0].raw == "" && p.del && text == 'C' {
				continue
			}
			v, ok := working[prop]
			src, present = string(v), ok
			state = &property
		}
		next, matches := applyHunks(src, present, hs, r.IgnoreWhitespace)
		if prop == "" && exists && src == "" && hs[0].next == 0 && !p.del {
			matches[0].state = 'G'
		}
		if prop == "" {
			result = next
		} else if slices.ContainsFunc(matches, func(m patchMatch) bool { return m.state == 'U' }) {
			if hs[0].next == 0 && next == "" {
				delete(working, prop)
			} else {
				v, e := props.Canonicalize(prop, []byte(next), info.Kind)
				if e != nil {
					for i := range matches {
						matches[i].state = 'C'
					}
				} else {
					working[prop] = v
				}
			}
		}
		for _, m := range matches {
			if m.state == 'C' {
				if prop != "" {
					fmt.Fprintf(&reject, "Property: %s\n", prop)
				}
				fmt.Fprintln(&reject, m.header(prop))
				reject.WriteString(m.raw)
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
			events = append(events, notify.Notify{Action: notify.ActionPatchHunk, Path: path, PropertyName: prop, HunkHeader: m.header(prop), ContentState: m.state, HunkOffset: offset, HunkFuzz: m.fuzz})
		}
	}
	add := !exists && adding && text != 'C'
	del := exists && !dir && reject.Len() == 0 && (p.del || !p.git && text == 'U' && result == "" && source != "")
	if p.undoCopy && exists && !info.Copied {
		return r.skip(path, "")
	}
	if del && !p.undoCopy && result != "" && len(hunks) > 0 {
		del = false
	}
	if add || dst != path {
		if dst == r.root {
			return r.skip(dst, "")
		}
		if err := r.parents(ctx, dst); err != nil {
			if errors.Is(err, svn.ErrWCPathNotFound) {
				return r.skip(dst, "missing")
			}
			return err
		}
	}
	if del {
		if !r.DryRun {
			if err := r.db.Delete(ctx, path, wc.DeleteOptions{Force: len(hunks) > 0 || len(p.binary) > 0 || p.undoCopy}); err != nil {
				return err
			}
		}
		r.status(path, 'D', ' ')
		return r.prune(ctx, path)
	}
	if !r.DryRun {
		if p.move {
			err = r.db.Move(ctx, path, dst, false)
		} else if p.copy {
			err = r.db.Copy(ctx, path, dst)
		}
		if err != nil {
			return err
		}
		special := len(working[props.Special]) > 0
		if !dir && (exists || add) && (add || text == 'U' || result != source || special != link || string(working[props.Executable]) != string(info.WorkingProperties[props.Executable])) {
			if special && !gitLink {
				result = strings.TrimPrefix(result, "link ")
			}
			if !special && len(p.binary) == 0 {
				var b strings.Builder
				if err := props.Translate(strings.NewReader(result), &b, string(working[props.EOLStyle]), keywords, true, true); err != nil {
					return err
				}
				result = b.String()
			}
			if len(working[props.Executable]) > 0 {
				mode |= 0o111
			} else if len(info.WorkingProperties[props.Executable]) > 0 {
				mode &^= 0o111
			}
			if err := installPatched(dst, result, mode, special); err != nil {
				return err
			}
		}
		if add {
			if err := r.db.Add(ctx, dst, wc.AddOptions{Depth: svn.DepthEmpty, NoAutoProps: true, DetectMIMEType: true}); err != nil {
				return err
			}
		}
		if exists || add {
			for prop := range p.hunks {
				if prop == "" {
					continue
				}
				old, was := info.WorkingProperties[prop]
				v, now := working[prop]
				if !add && was == now && string(v) == string(old) {
					continue
				}
				if now && v == nil {
					v = []byte{}
				}
				if err := r.db.SetProperty(ctx, dst, prop, v, false); err != nil {
					return err
				}
			}
		}
		if reject.Len() > 0 {
			file := path + ".svnpatch.rej"
			if path == r.root {
				file = filepath.Join(path, "dir_conflicts.svnpatch.rej")
			}
			left, right := name, name
			if p.del || len(hunks) == 1 && hunks[0].next == 0 {
				right = "/dev/null"
			} else if p.add {
				left = "/dev/null"
			}
			body := fmt.Sprintf("--- %s\n+++ %s\n%s", left, right, reject.String())
			if err := writePatchReject(file, body); err != nil {
				return err
			}
		}
	}
	if add || dst != path {
		r.added[dst] = true
		r.status(dst, 'A', ' ')
		if p.move {
			r.status(path, 'D', ' ')
		}
	} else {
		r.status(path, text, property)
		for _, event := range events {
			r.send(event)
		}
	}
	return nil
}

// Never overwrite a versioned file, a symlink or an earlier reject.
func writePatchReject(path, body string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // working-copy patch reject file respects umask
	if errors.Is(err, os.ErrExist) {
		f, err = os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	}
	if err != nil {
		return err
	}
	_, err = f.WriteString(body)
	if e := f.Close(); err == nil {
		err = e
	}
	return err
}

func installPatched(path, data string, mode os.FileMode, link bool) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".svnpatch-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if link {
		if err = f.Close(); err == nil {
			err = os.Remove(tmp)
		}
		if err == nil {
			err = os.Symlink(data, tmp)
		}
	} else {
		_, err = f.WriteString(data)
		if err == nil {
			err = f.Chmod(mode)
		}
		if e := f.Close(); err == nil {
			err = e
		}
	}
	if err != nil {
		return err
	}
	return svnio.Rename(tmp, path)
}

func (r *patchRun) parents(ctx context.Context, path string) error {
	var dirs []string
	for d := filepath.Dir(path); d != r.root && !r.added[d]; d = filepath.Dir(d) {
		if _, err := os.Lstat(d); err == nil {
			if _, err := r.db.Info(ctx, d); err != nil {
				return err
			}
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if i, e := r.db.Info(ctx, d); e == nil && i.Schedule != wc.ScheduleDelete {
			return svn.ErrWCPathNotFound
		} else if e != nil && !errors.Is(e, svn.ErrWCPathNotFound) {
			return e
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

func (r *patchRun) prune(ctx context.Context, path string) error {
	r.deleted[path] = true
	for d := filepath.Dir(path); d != r.root; d = filepath.Dir(d) {
		empty := true
		err := r.db.Status(ctx, d, wc.StatusOptions{Depth: svn.DepthImmediates, NoIgnore: true, Verbose: true}, func(s *wc.Status) error {
			if s.Path != d && !r.deleted[s.Path] && s.NodeStatus != wc.StatusDeleted {
				empty = false
			}
			return nil
		})
		if err != nil || !empty {
			return err
		}
		if !r.DryRun {
			entries, err := os.ReadDir(d)
			if err != nil || len(entries) > 0 {
				return err
			}
			if err = r.db.Delete(ctx, d, wc.DeleteOptions{Force: true}); err != nil {
				return err
			}
		}
		r.deleted[d] = true
		r.status(d, 'D', ' ')
	}
	return nil
}
