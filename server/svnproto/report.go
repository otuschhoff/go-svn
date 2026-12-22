package svnproto

import (
	"context"
	"errors"
	"fmt"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

type reportRequest struct {
	rev                    svn.Revnum
	target, url            string
	depth                  svn.Depth
	copyfrom, ignore, text bool
}

// svnserve/serve.c (1.15.0): update, switch_cmd, status, diff.
func parseReport(command string, params []rasvn.Item) (reportRequest, error) {
	var r reportRequest
	var err error
	var recurse bool
	var depth string
	var copyfrom, ignore rasvn.TriState
	switch command {
	case "update":
		err = rasvn.ParseTuple(params, "(?r)cb?w3?3", &r.rev, &r.target, &recurse, &depth, &copyfrom, &ignore)
		r.ignore = ignore == rasvn.TriStateTrue
	case "switch":
		err = rasvn.ParseTuple(params, "(?r)cbc?w?33", &r.rev, &r.target, &recurse, &r.url, &depth, &copyfrom, &ignore)
		r.ignore = ignore != rasvn.TriStateFalse
	case "status":
		err = rasvn.ParseTuple(params, "cb?(?r)?w", &r.target, &recurse, &r.rev, &depth)
	case "diff":
		if len(params) == 5 {
			err = rasvn.ParseTuple(params, "(?r)cbbc", &r.rev, &r.target, &recurse, &r.ignore, &r.url)
			r.text = true
		} else {
			err = rasvn.ParseTuple(params, "(?r)cbbcb?w", &r.rev, &r.target, &recurse, &r.ignore, &r.url, &r.text, &depth)
		}
	}
	if err != nil {
		return r, errctx.Wrap("parse report request", err)
	}
	r.copyfrom = copyfrom == rasvn.TriStateTrue
	if r.target, err = readName(r.target); err != nil {
		return r, err
	}
	if command == "switch" || command == "diff" {
		r.url = svnpath.URICanonicalize(r.url)
		if !svnpath.URIIsCanonical(r.url) {
			return r, svn.ErrBadURL
		}
	}
	switch {
	case depth != "":
		r.depth, _ = svn.ParseDepth(depth) // svn_depth_from_word returns unknown for unrecognized words.
	case recurse:
		r.depth = svn.DepthInfinity
	case command == "status":
		r.depth = svn.DepthEmpty
	default:
		r.depth = svn.DepthFiles
	}
	return r, nil
}

// get_fs_path: ralocal validates the decoded repository-relative path.
func (c *connection) illegalURL(url string) error {
	target, _ := svnpath.URIDecode(url)
	root, _ := svnpath.URIDecode(c.root)
	return &svn.Error{Code: svn.ErrRAIllegalURL, Message: fmt.Sprintf("'%s' is not the same repository as '%s'", target, root)}
}

func reportCommand(command string) func(*connection, context.Context, []rasvn.Item) error {
	return func(c *connection, ctx context.Context, params []rasvn.Item) error {
		r, err := parseReport(command, params)
		if err != nil {
			return err
		}
		if err = c.reportAccess(ctx, command, r.target); err != nil {
			return err
		}

		peer := &editPeer{c: c}
		editor := rasvn.NewCompressedEditor(c.writer, c.svndiff, c.compression, peer.pending)
		var reporter ra.Reporter
		switch command {
		case "update":
			reporter, err = c.session.DoUpdate(ctx, r.rev, r.target, r.depth, r.copyfrom, r.ignore, editor)
		case "switch":
			reporter, err = c.session.DoSwitch(ctx, r.rev, r.target, r.depth, r.url, r.copyfrom, r.ignore, editor)
		case "status":
			reporter, err = c.session.DoStatus(ctx, r.target, r.rev, r.depth, editor)
		case "diff":
			reporter, err = c.session.DoDiff(ctx, r.rev, r.target, r.depth, r.ignore, r.text, r.url, editor)
		}
		if errors.Is(err, svn.ErrRAIllegalURL) {
			err = c.illegalURL(r.url)
		}
		if err != nil {
			return c.failure(err)
		}
		return c.acceptReport(ctx, reporter, peer)
	}
}

func (c *connection) reportAccess(ctx context.Context, command, target string) error {
	if command != "update" {
		return c.trivialAuthRequest()
	}
	full, err := c.fullPath(target)
	if err != nil {
		return err
	}
	return c.mustHaveAccess(ctx, full, false, false)
}

// serve.c: accept_report, report_commands. Parse the entire pipeline even
// after a reporter failure, but never apply another entry after that failure.
func (c *connection) acceptReport(ctx context.Context, reporter ra.Reporter, peer *editPeer) error {
	defer func() {
		if reporter != nil {
			_ = reporter.AbortReport(ctx)
		}
	}()
	var first error
	var finish bool
	for {
		name, entry, err := c.nextReportEntry()
		if err != nil {
			return err
		}
		if name == "finish-report" || name == "abort-report" {
			finish = name == "finish-report"
			break
		}
		if first == nil {
			first = c.applyReportEntry(ctx, reporter, name, entry)
		}
	}
	if finish && first == nil {
		first = reporter.FinishReport(ctx)
		reporter = nil
		return peer.finish(ctx, first)
	}
	if err := reporter.AbortReport(ctx); first == nil {
		first = err
	}
	reporter = nil
	if first != nil {
		return c.failure(first)
	}
	return c.reply("w()", "success")
}

func (c *connection) nextReportEntry() (string, reportEntry, error) {
	for {
		var name string
		var params []rasvn.Item
		if err := c.read("wl", &name, &params); err != nil {
			return "", reportEntry{}, err
		}
		switch name {
		case "finish-report":
			// The auth response precedes even a previously recorded failure.
			return name, reportEntry{}, c.trivialAuthRequest()
		case "abort-report":
			return name, reportEntry{}, nil
		}
		entry, err := parseReportEntry(name, params)
		if !errors.Is(err, svn.ErrRASvnUnknownCmd) {
			return name, entry, err
		}
		if err = c.failure(svn.NewError(svn.ErrRASvnUnknownCmd, fmt.Sprintf("Unknown editor command '%s'", name))); err != nil {
			return "", reportEntry{}, err
		}
	}
}

func (c *connection) applyReportEntry(ctx context.Context, reporter ra.Reporter, name string, entry reportEntry) error {
	var err error
	switch name {
	case "set-path":
		err = reporter.SetPath(ctx, entry.path, entry.rev, entry.depth, entry.empty, entry.token)
	case "delete-path":
		err = reporter.DeletePath(ctx, entry.path)
	case "link-path":
		err = reporter.LinkPath(ctx, entry.path, entry.url, entry.rev, entry.depth, entry.empty, entry.token)
		if errors.Is(err, svn.ErrRAIllegalURL) {
			return c.illegalURL(entry.url)
		}
	}
	return errctx.Wrap(name, err)
}

type reportEntry struct {
	path, url, token string
	rev              svn.Revnum
	depth            svn.Depth
	empty            bool
}

func parseReportEntry(name string, params []rasvn.Item) (reportEntry, error) {
	var e reportEntry
	var err error
	var depth string
	switch name {
	case "set-path":
		err = rasvn.ParseTuple(params, "crb?(?c)?w", &e.path, &e.rev, &e.empty, &e.token, &depth)
	case "delete-path":
		err = rasvn.ParseTuple(params, "c", &e.path)
	case "link-path":
		err = rasvn.ParseTuple(params, "ccrb?(?c)?w", &e.path, &e.url, &e.rev, &e.empty, &e.token, &depth)
	default:
		return e, svn.ErrRASvnUnknownCmd
	}
	if err != nil {
		return e, errctx.Wrap("parse report entry", err)
	}
	if name == "link-path" {
		e.url = svnpath.URICanonicalize(e.url)
		if !svnpath.URIIsCanonical(e.url) {
			return e, svn.ErrBadURL
		}
	}
	e.depth = svn.DepthInfinity
	if depth != "" {
		e.depth, _ = svn.ParseDepth(depth)
	}
	e.path, err = readName(e.path)
	return e, err
}

// libsvn_ra_svn/editorp.c: check_for_error, ra_svn_close_edit and
// ra_svn_abort_edit. Read exactly one status concurrently with the drive,
// starting only when there is an editor command for the client to answer.
type editPeer struct {
	c      *connection
	status chan error
	early  bool
}

func (p *editPeer) pending() error {
	if p.status == nil {
		p.status = make(chan error, 1)
		p.c.readers.Go(func() { p.status <- p.readStatus() })
	}
	select {
	case err := <-p.status:
		p.early = true
		if err == nil {
			return svn.ErrRASvnMalformedData
		}
		return err
	default:
		return nil
	}
}

func (p *editPeer) readStatus() (err error) {
	// This read runs outside ServeConn's recovery frame.
	defer func() {
		if recover() != nil {
			err = svn.ErrRASvnConnectionClosed
		}
	}()
	var status string
	var params []rasvn.Item
	if err := p.c.read("wl", &status, &params); err != nil {
		return err
	}
	switch status {
	case "success":
		return nil
	case "abort-edit":
		return svn.ErrCancelled
	case "failure":
		var child error
		for i := len(params) - 1; i >= 0; i-- {
			var code, line uint64
			var message, file string
			if params[i].Kind != rasvn.ListKind || rasvn.ParseTuple(params[i].List, "nccn", &code, &message, &file, &line) != nil || code > 1<<31-1 {
				return svn.ErrRASvnMalformedData
			}
			child = &svn.Error{Code: svn.Code(code), Message: message, Child: child}
		}
		if child != nil {
			return child
		}
	}
	return svn.ErrRASvnMalformedData
}

// A peer can report the same code in an *svn.Error without exhausting our reader's budget.
func requestLimitExceeded(err error) bool {
	code, ok := errors.AsType[svn.Code](err)
	return ok && code == svn.ErrRASvnRequestSize
}

func (p *editPeer) finish(ctx context.Context, driveErr error) error {
	c := p.c
	if errors.Is(driveErr, svn.ErrRASvnRequestSize) {
		return svn.ErrRASvnRequestSize
	}
	if err := c.writer.Flush(); err != nil {
		return errctx.Wrap("flush editor commands", err)
	}
	var peerErr error
	if !p.early && p.status != nil {
		select {
		case <-ctx.Done():
			return errctx.Wrap("wait for editor status", ctx.Err())
		case peerErr = <-p.status:
		}
	}
	if requestLimitExceeded(peerErr) {
		return peerErr
	}
	if peerErr != nil && driveErr == nil {
		// The failure raced close-edit. The peer may still be draining.
		if err := c.reply("w()", "abort-edit"); err != nil {
			return err
		}
		driveErr = peerErr
	}
	if driveErr != nil {
		return c.failure(driveErr)
	}
	return c.reply("w()", "success")
}
