package svnproto

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"

	"github.com/otuschhoff/go-svn/internal/editcleanup"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

const (
	legacyDiffParamCount = 5
	wireAbortReport      = "abort-report"
	wireFinishReport     = "finish-report"
	reportSetPath        = "set-path"
	reportDeletePath     = "delete-path"
	reportLinkPath       = "link-path"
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
	case cmdUpdate:
		err = rasvn.ParseTuple(params, "(?r)cb?w3?3", &r.rev, &r.target, &recurse, &depth, &copyfrom, &ignore)
		r.ignore = ignore == rasvn.TriStateTrue
	case cmdSwitch:
		err = rasvn.ParseTuple(params, "(?r)cbc?w?33", &r.rev, &r.target, &recurse, &r.url, &depth, &copyfrom, &ignore)
		r.ignore = ignore != rasvn.TriStateFalse
	case cmdStatus:
		err = rasvn.ParseTuple(params, "cb?(?r)?w", &r.target, &recurse, &r.rev, &depth)
	case cmdDiff:
		if len(params) == legacyDiffParamCount {
			err = rasvn.ParseTuple(params, "(?r)cbbc", &r.rev, &r.target, &recurse, &r.ignore, &r.url)
			r.text = true
		} else {
			err = rasvn.ParseTuple(params, "(?r)cbbcb?w", &r.rev, &r.target, &recurse, &r.ignore, &r.url, &r.text, &depth)
		}
	}
	if err != nil {
		return r, err
	}
	r.copyfrom = copyfrom == rasvn.TriStateTrue
	if r.target, err = readName(r.target); err != nil {
		return r, err
	}
	if command == cmdSwitch || command == cmdDiff {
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
	case command == cmdStatus:
		r.depth = svn.DepthEmpty
	default:
		r.depth = svn.DepthFiles
	}
	return r, nil
}

// get_fs_path: ralocal validates the decoded repository-relative path.
func (c *connection) illegalURL(url string) error {
	if server.HasAmbiguousUserinfo(url) || server.HasAmbiguousUserinfo(c.root) {
		return svn.NewError(svn.ErrRAIllegalURL, "Illegal repository URL")
	}
	target, _ := svnpath.URIDecode(server.RedactURLPassword(url))
	root, _ := svnpath.URIDecode(server.RedactURLPassword(c.root))
	return svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("'%s' is not the same repository as '%s'", target, root))
}

func (c *connection) report(ctx context.Context, command string, params []rasvn.Item) error {
	r, err := parseReport(command, params)
	if err != nil {
		return err
	}
	if command == cmdUpdate {
		full, pathErr := c.fullPath(r.target)
		if pathErr != nil {
			return pathErr
		}
		if err = c.mustHaveAccess(ctx, full, false, false); err != nil {
			return err
		}
	} else if err = c.trivialAuthRequest(); err != nil {
		return err
	}

	peer := &editPeer{c: c}
	editor := rasvn.NewCompressedEditor(c.writer, c.svndiff, c.compression, peer.pending)
	var reporter ra.Reporter
	switch command {
	case cmdUpdate:
		reporter, err = c.session.DoUpdate(ctx, r.rev, r.target, r.depth, r.copyfrom, r.ignore, editor)
	case cmdSwitch:
		reporter, err = c.session.DoSwitch(ctx, r.rev, r.target, r.depth, r.url, r.copyfrom, r.ignore, editor)
	case cmdStatus:
		reporter, err = c.session.DoStatus(ctx, r.target, r.rev, r.depth, editor)
	case cmdDiff:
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

// serve.c: accept_report.
func (c *connection) acceptReport(ctx context.Context, reporter ra.Reporter, peer *editPeer) error {
	open := true
	defer func() {
		if open {
			_ = editcleanup.AbortReport(ctx, reporter)
		}
	}()
	finish, reportErr, err := c.readReport(ctx, reporter)
	if err != nil {
		return err
	}
	if finish && reportErr == nil {
		err = reporter.FinishReport(ctx)
		open = false
		return peer.finish(ctx, err)
	}
	if err = editcleanup.AbortReport(ctx, reporter); reportErr == nil {
		reportErr = err
	}
	open = false
	if reportErr != nil {
		return c.failure(reportErr)
	}
	return c.reply("w()", wireSuccess)
}

// serve.c: report_commands. Parse the entire pipeline even after a reporter failure, but never
// apply another entry after that failure. The result tells whether the client finished rather
// than aborted the report, the reporter failure, and an error that ends the connection.
func (c *connection) readReport(ctx context.Context, reporter ra.Reporter) (bool, error, error) {
	var reportErr error
	for {
		if err := ctx.Err(); err != nil {
			return false, nil, err
		}
		var name string
		var params []rasvn.Item
		if err := c.read("wl", &name, &params); err != nil {
			return false, nil, err
		}
		switch name {
		case wireAbortReport:
			return false, reportErr, nil
		case wireFinishReport:
			return true, reportErr, c.trivialAuthRequest()
		}
		entry, err := parseReportEntry(name, params)
		if errors.Is(err, svn.ErrRASvnUnknownCmd) {
			err = c.failure(svn.NewError(svn.ErrRASvnUnknownCmd, fmt.Sprintf("Unknown editor command '%s'", name)))
		} else if err == nil && reportErr == nil {
			reportErr = c.applyReportEntry(ctx, reporter, name, entry)
		}
		if err != nil {
			return false, nil, err
		}
	}
}

func (c *connection) applyReportEntry(ctx context.Context, reporter ra.Reporter, name string, entry reportEntry) error {
	switch name {
	case reportSetPath:
		return reporter.SetPath(ctx, entry.path, entry.rev, entry.depth, entry.empty, entry.token)
	case reportDeletePath:
		return reporter.DeletePath(ctx, entry.path)
	default: // link-path; parseReportEntry rejects other names.
		err := reporter.LinkPath(ctx, entry.path, entry.url, entry.rev, entry.depth, entry.empty, entry.token)
		if errors.Is(err, svn.ErrRAIllegalURL) {
			return c.illegalURL(entry.url)
		}
		return err
	}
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
	case reportSetPath:
		err = rasvn.ParseTuple(params, "crb?(?c)?w", &e.path, &e.rev, &e.empty, &e.token, &depth)
	case reportDeletePath:
		err = rasvn.ParseTuple(params, "c", &e.path)
	case reportLinkPath:
		err = rasvn.ParseTuple(params, "ccrb?(?c)?w", &e.path, &e.url, &e.rev, &e.empty, &e.token, &depth)
	default:
		return e, svn.ErrRASvnUnknownCmd
	}
	if err != nil {
		return e, err
	}
	if name == reportLinkPath {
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
		if r := recover(); r != nil {
			// Never log raw panic payloads, which could contain credentials or paths.
			p.c.logEvent(p.c.ctx, slog.LevelError, "panic in edit peer status read", int(svn.ErrRASvnConnectionClosed))
			err = svn.ErrRASvnConnectionClosed
		}
	}()
	var status string
	var params []rasvn.Item
	if err := p.c.read("wl", &status, &params); err != nil {
		return err
	}
	switch status {
	case wireSuccess:
		return nil
	case wireAbortEdit:
		return svn.ErrCancelled
	case wireFailure:
		var child error
		for _, param := range slices.Backward(params) {
			var code, line uint64
			var message, file string
			if param.Kind != rasvn.ListKind || rasvn.ParseTuple(param.List, "nccn", &code, &message, &file, &line) != nil || code > math.MaxInt32 {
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
		return err
	}
	status, err := p.wait(ctx)
	if err != nil {
		return err
	}
	if status != nil && driveErr == nil {
		// The failure raced close-edit. The peer may still be draining.
		if err = c.reply("w()", wireAbortEdit); err != nil {
			return err
		}
		driveErr = status
	}
	if driveErr != nil {
		return c.failure(driveErr)
	}
	return c.reply("w()", wireSuccess)
}

// wait returns the peer's status unless pending has already reported it, or an error that ends
// the connection.
func (p *editPeer) wait(ctx context.Context) (error, error) {
	if p.early || p.status == nil {
		return nil, nil
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case status := <-p.status:
		if requestLimitExceeded(status) {
			return nil, status
		}
		return status, nil
	}
}
