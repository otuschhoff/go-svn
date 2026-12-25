package client

import (
	"context"
	"errors"

	"github.com/otuschhoff/go-svn/ra"
	_ "github.com/otuschhoff/go-svn/ra/ralocal" // registers its URL schemes
	"github.com/otuschhoff/go-svn/radav"
	_ "github.com/otuschhoff/go-svn/rasvn" // registers its URL schemes
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

// Client runs Subversion operations on working copies and repositories.
type Client struct {
	Callbacks *ra.Callbacks
}

// New returns a client that uses callbacks, which may be nil.
func New(callbacks *ra.Callbacks) *Client { return &Client{Callbacks: callbacks} }

func (client *Client) notify(event notify.Notify) {
	if client.Callbacks != nil && client.Callbacks.Notify != nil {
		client.Callbacks.Notify(event)
	}
}

func redirectedURL(session ra.Session) string {
	if dav, ok := session.(*radav.Session); ok {
		return dav.RedirectedURL()
	}
	return ""
}

// Discover via a readable child when DAV denies OPTIONS on the editor anchor.
func (client *Client) openBelow(ctx context.Context, anchor, child string) (ra.Session, error) {
	if _, ok := svnpath.URIIsChild(anchor, child); !ok {
		return nil, svn.ErrRADAVForbidden
	}
	session, _, err := ra.Open(ctx, child, client.Callbacks)
	if err != nil {
		return nil, err
	}
	if err := session.Reparent(ctx, anchor); err != nil {
		_ = session.Close()
		return nil, err
	}
	return session, nil
}

func (client *Client) openWorkingCopy(ctx context.Context, targetPath string) (*wc.Database, ra.Session, error) {
	database, err := wc.Open(ctx, targetPath, wc.Options{Callbacks: client.Callbacks, Writable: true})
	if err != nil {
		return nil, nil, err
	}
	session, err := client.openRootSession(ctx, database, targetPath)
	if err != nil {
		_ = database.Close()
		return nil, nil, err
	}
	return database, session, nil
}

// openRootSession opens a session for the root of a working copy, or for the parent of targetPath if the root is forbidden.
func (client *Client) openRootSession(ctx context.Context, database *wc.Database, targetPath string) (ra.Session, error) {
	info, err := database.Info(ctx, database.RootPath())
	if err != nil {
		return nil, err
	}
	session, _, err := ra.Open(ctx, info.URL, client.Callbacks)
	if errors.Is(err, svn.ErrRADAVForbidden) {
		if target, infoErr := database.Info(ctx, targetPath); infoErr == nil && svnpath.URIIsAncestor(info.URL, target.URL) {
			session, err = client.openBelow(ctx, info.URL, svnpath.URIDirname(target.URL))
		}
	}
	return session, err
}
