package client

import (
	"context"
	"strings"

	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/wc"
)

// LayoutItem describes a BASE node relative to the nearest reported ancestor.
type LayoutItem struct {
	Path, URL, RepositoryRoot                           string
	Revision                                            svn.Revnum
	Depth                                               svn.Depth
	Switched, NotPresent, RevisionChanged, DepthChanged bool
}

// Layout reports the checkout and the exceptions needed to reproduce it.
func (c *Client) Layout(ctx context.Context, target string, visit func(LayoutItem) error) error {
	db, err := wc.Open(ctx, target, wc.Options{Callbacks: c.Callbacks})
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	root, err := db.BaseInfo(ctx, target)
	if err != nil {
		return err
	}
	report := &layoutReporter{root: root, visit: visit}
	return db.Crawl(ctx, target, svn.DepthInfinity, report)
}

type layoutReporter struct {
	root  *wc.Info
	visit func(LayoutItem) error
	stack []LayoutItem
}

func (r *layoutReporter) SetPath(ctx context.Context, name string, rev svn.Revnum, depth svn.Depth, empty bool, lock string) error {
	return r.LinkPath(ctx, name, "", rev, depth, empty, lock)
}

func (r *layoutReporter) LinkPath(_ context.Context, name, url string, rev svn.Revnum, depth svn.Depth, _ bool, _ string) error {
	item := LayoutItem{Path: name, URL: url, RepositoryRoot: r.root.RepositoryRoot, Revision: rev, Depth: depth, Switched: url != ""}
	if name == "" {
		item.URL = r.root.URL
	} else {
		for len(r.stack) > 1 && !strings.HasPrefix(name, r.stack[len(r.stack)-1].Path+"/") {
			r.stack = r.stack[:len(r.stack)-1]
		}
		parent := r.stack[len(r.stack)-1]
		expected := svn.DepthEmpty
		if parent.Depth == svn.DepthInfinity {
			expected = svn.DepthInfinity
		}
		item.RevisionChanged = parent.Revision != rev
		item.DepthChanged = expected != depth
		if !item.Switched && !item.DepthChanged && !item.RevisionChanged {
			return nil
		}
	}
	r.stack = append(r.stack, item)
	return r.visit(item)
}

func (r *layoutReporter) DeletePath(_ context.Context, name string) error {
	return r.visit(LayoutItem{Path: name, NotPresent: true})
}
func (r *layoutReporter) FinishReport(context.Context) error { return nil }
func (r *layoutReporter) AbortReport(context.Context) error  { return nil }
