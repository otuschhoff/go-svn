package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	"github.com/otuschhoff/go-svn/wc"
)

type ExportOptions struct {
	Depth *svn.Depth // nil exports the full tree.
	InfoOptions
	Force           bool
	IgnoreKeywords  bool
	NativeEOL       string
	IgnoreExternals bool
}

func (client *Client) Export(ctx context.Context, source, destination string, options ExportOptions) (svn.Revnum, error) {
	if options.Revision.Kind == svn.RevisionUnspecified {
		options.Revision = options.PegRevision
		if options.Revision.Kind == svn.RevisionUnspecified {
			_, peg, err := splitPegTarget(source)
			if err != nil {
				return svn.InvalidRevnum, err
			}
			options.Revision = peg
		}
	}
	target, err := client.resolveTarget(ctx, source, options.InfoOptions)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	defer target.close()
	if target.workingInfo != nil && (options.Revision.Kind == svn.RevisionUnspecified || options.Revision.Kind == svn.RevisionWorking) {
		return target.revision, client.exportWorkingTree(ctx, target.workingCopy, target.workingInfo, destination, options)
	}
	kind, err := target.session.CheckPath(ctx, target.path, target.revision)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	if kind == svn.NodeNone {
		return svn.InvalidRevnum, fmt.Errorf("%w: %s", svn.ErrFSNotFound, source)
	}
	if kind == svn.NodeFile {
		u, err := url.Parse(target.url)
		if err != nil {
			return svn.InvalidRevnum, err
		}
		destination = exportFileDestination(destination, path.Base(u.Path))
	}
	if err := client.exportRepositoryNode(ctx, target, "", destination, kind, options, make(map[string]bool)); err != nil {
		return svn.InvalidRevnum, err
	}
	// File exports have no update editor to supply a completion revision.
	if kind == svn.NodeFile {
		return svn.InvalidRevnum, nil
	}
	return target.revision, nil
}

func (client *Client) exportRepositoryNode(ctx context.Context, target *resolvedTarget, name, destination string, kind svn.NodeKind, options ExportOptions, visited map[string]bool) error {
	repositoryPath := path.Join(target.path, name)
	nodeURL := joinRepositoryURL(target.url, repositoryPath)
	if kind == svn.NodeDir {
		if err := makeExportDirectory(destination, options.Force); err != nil {
			return err
		}
		client.notify(notify.Notify{Action: notify.ActionUpdateAdd, Path: destination, Kind: kind})
		entries, _, properties, err := target.session.GetDir(ctx, repositoryPath, target.revision, svn.DirentKind)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if !filepath.IsLocal(entry.Path) || strings.ContainsAny(entry.Path, "/\\") || entry.Path == "." || strings.EqualFold(entry.Path, ".svn") {
				return svn.ErrRAIllegalURL
			}
			if !exportChild(options.Depth, name != "", entry.Kind == svn.NodeDir) {
				continue
			}
			if err := client.exportRepositoryNode(ctx, target, path.Join(name, entry.Path), filepath.Join(destination, filepath.FromSlash(entry.Path)), entry.Kind, options, visited); err != nil {
				return err
			}
		}
		if (options.Depth == nil || *options.Depth == svn.DepthInfinity) && !options.IgnoreExternals && len(properties[props.Externals]) != 0 {
			definitions, err := wc.ParseExternals(string(properties[props.Externals]))
			if err != nil {
				return err
			}
			definingURL := nodeURL
			for _, definition := range definitions {
				externalURL, err := resolveExportExternalURL(target.repositoryRoot, definingURL, definition.URL)
				if err != nil {
					return err
				}
				peg := definition.PegRevision
				if peg.Kind != svn.RevisionUnspecified {
					externalURL += "@" + peg.String()
				}
				key := externalURL
				if visited[key] {
					return fmt.Errorf("%w: recursive external %s", svn.ErrClientCycleDetected, externalURL)
				}
				visited[key] = true
				revision := definition.OperativeRevision
				if revision.Kind == svn.RevisionUnspecified {
					revision = peg
				}
				resolved, err := client.resolveTarget(ctx, externalURL, InfoOptions{PegRevision: peg, Revision: revision})
				if err != nil {
					return err
				}
				kind, err := resolved.session.CheckPath(ctx, resolved.path, resolved.revision)
				if err == nil {
					err = client.exportRepositoryNode(ctx, resolved, "", filepath.Join(destination, filepath.FromSlash(definition.LocalPath)), kind, options, visited)
				}
				resolved.close()
				delete(visited, key)
				if err != nil {
					return err
				}
			}
		}
		return nil
	}
	var contents bytes.Buffer
	_, properties, err := target.session.GetFile(ctx, repositoryPath, target.revision, &contents, true)
	if err != nil {
		return err
	}
	if len(properties[props.Special]) != 0 && strings.HasPrefix(contents.String(), "link ") && runtime.GOOS != "windows" {
		if options.Force {
			_ = os.Remove(destination)
		}
		if err := os.Symlink(strings.TrimSuffix(strings.TrimPrefix(contents.String(), "link "), "\n"), destination); err != nil {
			return err
		}
		client.notify(notify.Notify{Action: notify.ActionUpdateAdd, Path: destination, Kind: kind})
		return nil
	}
	flag := os.O_WRONLY | os.O_CREATE
	if options.Force {
		if dst, err := os.Lstat(destination); err == nil && !dst.Mode().IsRegular() {
			return svn.ErrWCObstructedUpdate
		}
		flag |= os.O_TRUNC
	} else {
		flag |= os.O_EXCL
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0755); err != nil {
		return err
	}
	output, err := os.OpenFile(destination, flag, 0o644)
	if err != nil {
		return err
	}
	keywords := props.KeywordValues(nil)
	if !options.IgnoreKeywords {
		entry, err := target.session.Stat(ctx, repositoryPath, target.revision)
		if err != nil {
			_ = output.Close()
			return err
		}
		if entry == nil {
			_ = output.Close()
			return fmt.Errorf("%w: %s", svn.ErrFSNotFound, repositoryPath)
		}
		keywords = props.ParseKeywords(string(properties[props.Keywords]), props.KeywordContext{
			Author: entry.LastAuthor, Basename: path.Base(nodeURL), Date: entry.Time, Revision: entry.CreatedRev, Path: strings.TrimPrefix(nodeURL, target.repositoryRoot+"/"),
			RootURL: target.repositoryRoot, URL: nodeURL,
		})
	}
	eol := string(properties[props.EOLStyle])
	if eol == "native" && options.NativeEOL != "" {
		eol = options.NativeEOL
	}
	writeErr := props.Translate(&contents, output, eol, keywords, true, true)
	closeErr := output.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if _, ok := properties[props.Executable]; ok {
		if err := os.Chmod(destination, 0o755); err != nil {
			return err
		}
	}
	client.notify(notify.Notify{Action: notify.ActionUpdateAdd, Path: destination, Kind: kind})
	return nil
}

func makeExportDirectory(destination string, force bool) error {
	if force {
		if st, err := os.Lstat(destination); err == nil && !st.IsDir() {
			return svn.ErrWCObstructedUpdate
		}
		return os.MkdirAll(destination, 0o755)
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0755); err != nil {
		return err
	}
	return os.Mkdir(destination, 0o755)
}

func exportChild(depth *svn.Depth, nested, dir bool) bool {
	if depth == nil || *depth == svn.DepthInfinity || *depth == svn.DepthUnknown {
		return true
	}
	return !nested && (*depth == svn.DepthImmediates || *depth == svn.DepthFiles && !dir)
}

func exportFileDestination(destination, basename string) string {
	if st, err := os.Stat(destination); err == nil && st.IsDir() {
		if filepath.IsLocal(basename) && !strings.ContainsAny(basename, "/\\") && basename != "." {
			return filepath.Join(destination, basename)
		}
	}
	return destination
}

// export.c:export_node. Never export unversioned files from disk.
func (client *Client) exportWorkingTree(ctx context.Context, db *wc.Database, root *wc.Info, destination string, options ExportOptions) error {
	depth := svn.DepthInfinity
	if options.Depth != nil && *options.Depth != svn.DepthUnknown {
		depth = *options.Depth
	}
	if root.Kind == svn.NodeFile {
		destination = exportFileDestination(destination, filepath.Base(root.Path))
	}
	err := db.WalkInfo(ctx, root.Path, depth, func(node *wc.Info) error {
		if node.Schedule == wc.ScheduleDelete || node.Presence != wc.PresenceNormal || options.IgnoreExternals && node.FileExternal {
			return nil
		}
		rel, err := filepath.Rel(root.Path, node.Path)
		if err != nil {
			return err
		}
		out := filepath.Join(destination, rel)
		stat, err := os.Lstat(node.Path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if node.Kind == svn.NodeDir {
			if !stat.IsDir() {
				return svn.ErrWCObstructedUpdate
			}
			if err := makeExportDirectory(out, options.Force); err != nil {
				return err
			}
			if rel == "." {
				return nil
			}
		} else {
			var keywords props.KeywordValues
			if spec := string(node.WorkingProperties[props.Keywords]); spec != "" {
				kw := props.KeywordContext{Author: node.ChangedAuthor, Basename: filepath.Base(node.Path), Date: node.ChangedDate, Path: node.RepositoryPath, Revision: node.ChangedRevision, RootURL: node.RepositoryRoot, URL: node.URL}
				keywords = props.ParseKeywords(spec, kw)
				if !options.IgnoreKeywords {
					err := db.Status(ctx, node.Path, wc.StatusOptions{Depth: svn.DepthEmpty}, func(s *wc.Status) error {
						if s.TextStatus != wc.StatusNormal {
							kw.Date = stat.ModTime()
							keywords = props.ParseModifiedKeywords(spec, kw)
						}
						return nil
					})
					if err != nil {
						return err
					}
				}
			}
			if err := copyExportPath(node.Path, out, stat, options, node.WorkingProperties, keywords); err != nil {
				return err
			}
		}
		client.notify(notify.Notify{Action: notify.ActionUpdateAdd, Path: out, Kind: node.Kind})
		return nil
	})
	if err != nil || options.IgnoreExternals || depth != svn.DepthInfinity || root.Kind != svn.NodeDir {
		return err
	}
	externals, err := db.Externals(ctx)
	if err != nil {
		return err
	}
	for _, ext := range externals {
		if ext.Kind != svn.NodeDir {
			continue
		}
		src, err := db.ExternalPath(ext.LocalPath)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root.Path, src)
		if err != nil {
			return err
		}
		if !filepath.IsLocal(rel) || rel == "." {
			continue
		}
		nested, err := wc.Open(ctx, src, wc.Options{Callbacks: client.Callbacks})
		if errors.Is(err, svn.ErrWCNotWorkingCopy) {
			continue
		}
		if err != nil {
			return err
		}
		if nested.RootPath() != src {
			nested.Close()
			continue
		}
		info, err := nested.Info(ctx, src)
		if err == nil {
			err = client.exportWorkingTree(ctx, nested, info, filepath.Join(destination, rel), options)
		}
		nested.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func resolveExportExternalURL(repositoryRoot, definingURL, value string) (string, error) {
	root, err := url.Parse(repositoryRoot)
	if err != nil {
		return "", err
	}
	switch {
	case strings.HasPrefix(value, "^/"):
		return url.JoinPath(repositoryRoot, strings.TrimPrefix(value, "^/"))
	case strings.HasPrefix(value, "//"):
		return root.Scheme + ":" + value, nil
	case strings.HasPrefix(value, "/"):
		return root.Scheme + "://" + root.Host + path.Clean(value), nil
	case strings.Contains(value, "://"):
		return value, nil
	default:
		base, err := url.Parse(strings.TrimSuffix(definingURL, "/") + "/")
		if err != nil {
			return "", err
		}
		reference, err := url.Parse(value)
		if err != nil {
			return "", err
		}
		return base.ResolveReference(reference).String(), nil
	}
}

func copyExportPath(source, destination string, info os.FileInfo, options ExportOptions, properties svn.Props, keywords props.KeywordValues) error {
	force := options.Force
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(source)
		if err != nil {
			return err
		}
		if force {
			_ = os.Remove(destination)
		}
		return os.Symlink(target, destination)
	}
	if !info.Mode().IsRegular() {
		return svn.ErrWCObstructedUpdate
	}
	if dst, err := os.Lstat(destination); err == nil && (os.SameFile(info, dst) || !dst.Mode().IsRegular()) {
		return svn.ErrWCObstructedUpdate
	}
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	flag := os.O_WRONLY | os.O_CREATE
	if force {
		flag |= os.O_TRUNC
	} else {
		flag |= os.O_EXCL
	}
	output, err := os.OpenFile(destination, flag, info.Mode().Perm())
	if err != nil {
		return err
	}
	eol := string(properties[props.EOLStyle])
	if eol == "native" && options.NativeEOL != "" {
		eol = options.NativeEOL
	}
	var copyErr error
	if eol == "" && len(keywords) == 0 {
		_, copyErr = io.Copy(output, input)
	} else {
		copyErr = props.Translate(input, output, eol, keywords, !options.IgnoreKeywords, false)
		if errors.Is(copyErr, svn.ErrIOInconsistentEol) {
			copyErr = svn.ErrIOInconsistentEol
		}
	}
	closeErr := output.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}
