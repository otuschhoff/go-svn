package client

import (
	"context"
	"errors"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/ra"
	_ "github.com/otuschhoff/go-svn/ra/ralocal" // Register file:// repository access.
	"github.com/otuschhoff/go-svn/radav"
	_ "github.com/otuschhoff/go-svn/rasvn" // Register svn:// and tunneled svn+* schemes.
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

// Client coordinates working copy and repository operations using shared callbacks.
type Client struct {
	Callbacks *ra.Callbacks
}

// New creates a client with optional repository access and notification callbacks.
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
		return nil, errctx.Wrap("open readable child", err)
	}
	if err := session.Reparent(ctx, anchor); err != nil {
		_ = session.Close()
		return nil, errctx.Wrap("reparent session to editor anchor", err)
	}
	return session, nil
}

func (client *Client) openWorkingCopy(ctx context.Context, targetPath string) (*wc.Database, ra.Session, error) {
	database, err := wc.Open(ctx, targetPath, wc.Options{Callbacks: client.Callbacks, Writable: true})
	if err != nil {
		return nil, nil, errctx.Wrap("open writable working copy", err)
	}
	info, err := database.Info(ctx, database.RootPath())
	if err != nil {
		_ = database.Close()
		return nil, nil, errctx.Wrap("read working copy root", err)
	}
	session, _, err := ra.Open(ctx, info.URL, client.Callbacks)
	if errors.Is(err, svn.ErrRADAVForbidden) {
		if target, infoErr := database.Info(ctx, targetPath); infoErr == nil && svnpath.URIIsAncestor(info.URL, target.URL) {
			session, err = client.openBelow(ctx, info.URL, svnpath.URIDirname(target.URL))
		}
	}
	if err != nil {
		_ = database.Close()
		return nil, nil, err
	}
	return database, session, nil
}
