package ralocal

import (
	"context"
	"fmt"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/editcleanup"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

type report struct {
	*repos.Report
	rootURL string
}

// DoUpdate starts a report to update target to revision.
func (session *Session) DoUpdate(ctx context.Context, revision svn.Revnum, target string, depth svn.Depth, sendCopyfrom bool, ignoreAncestry bool, editor delta.Editor) (ra.Reporter, error) {
	if err := session.validSession(ctx); err != nil {
		return nil, err
	}
	joined, err := session.joinPath(target)
	if err != nil {
		return nil, err
	}
	// svnserve/serve.c (1.15.0): only update calls must_have_access before accept_report.
	allowed, err := session.canRead(ctx, "/"+joined)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, svn.ErrRANotAuthorized
	}
	return session.newReporter(ctx, revision, target, "", depth, true, sendCopyfrom, ignoreAncestry, editor)
}

// DoSwitch starts a report to switch target to another URL in the same repository.
func (session *Session) DoSwitch(ctx context.Context, revision svn.Revnum, target string, depth svn.Depth, switchURL string, sendCopyfrom bool, ignoreAncestry bool, editor delta.Editor) (ra.Reporter, error) {
	if err := session.validSession(ctx); err != nil {
		return nil, err
	}
	if _, err := session.joinPath(target); err != nil {
		return nil, err
	}
	source, ok := relativeURL(session.rootURL, switchURL)
	if !ok {
		return nil, svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("%q", ra.RedactURL(switchURL)))
	}
	return session.newReporter(ctx, revision, target, "/"+source, depth, true, sendCopyfrom, ignoreAncestry, editor)
}

// DoStatus starts a status report without sending text deltas.
func (session *Session) DoStatus(ctx context.Context, target string, revision svn.Revnum, depth svn.Depth, editor delta.Editor) (ra.Reporter, error) {
	if err := session.validSession(ctx); err != nil {
		return nil, err
	}
	if _, err := session.joinPath(target); err != nil {
		return nil, err
	}
	return session.newReporter(ctx, revision, target, "", depth, false, false, false, editor)
}

// DoDiff starts a report comparing target with versusURL at revision.
func (session *Session) DoDiff(ctx context.Context, revision svn.Revnum, target string, depth svn.Depth, ignoreAncestry bool, textDeltas bool, versusURL string, editor delta.Editor) (ra.Reporter, error) {
	if err := session.validSession(ctx); err != nil {
		return nil, err
	}
	if _, err := session.joinPath(target); err != nil {
		return nil, err
	}
	source, ok := relativeURL(session.rootURL, versusURL)
	if !ok {
		return nil, svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("%q", ra.RedactURL(versusURL)))
	}
	return session.newReporter(ctx, revision, target, "/"+source, depth, textDeltas, false, ignoreAncestry, editor)
}

// Ported from subversion/libsvn_ra_local/ra_plugin.c (1.15.0): make_reporter
func (session *Session) newReporter(ctx context.Context, revision svn.Revnum, target, switchPath string, depth svn.Depth, textDeltas, sendCopyfrom, ignoreAncestry bool, editor delta.Editor) (ra.Reporter, error) {
	if !revision.IsValid() {
		var err error
		revision, err = session.repository.Youngest(ctx)
		if err != nil {
			return nil, err
		}
	}
	// svnserve/serve.c (1.15.0): update, switch_cmd, status and diff share accept_report.
	r, err := session.repository.BeginReport(ctx, revision, session.base, target, switchPath, editor, textDeltas, depth, ignoreAncestry, sendCopyfrom, session.authzRead())
	if err != nil {
		return nil, err
	}
	return &report{r, session.rootURL}, nil
}

// Ported from subversion/libsvn_ra_local/ra_plugin.c (1.15.0): reporter_link_path
func (r *report) LinkPath(ctx context.Context, name, rawURL string, revision svn.Revnum, depth svn.Depth, startEmpty bool, lockToken string) error {
	if r == nil || r.Report == nil || ctx == nil {
		return svn.ErrIncorrectParams
	}
	source, ok := relativeURL(r.rootURL, rawURL)
	if !ok {
		return svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("%q", ra.RedactURL(rawURL)))
	}
	return r.Report.LinkPath(ctx, name, "/"+source, revision, depth, startEmpty, lockToken)
}

// Replay drives editor with the changes in a single revision under the session URL.
//
// Ported from subversion/libsvn_ra_local/ra_plugin.c (1.15.0): svn_ra_local__replay
func (session *Session) Replay(ctx context.Context, revision, lowWaterMark svn.Revnum, sendDeltas bool, editor delta.Editor) error {
	if err := session.validSession(ctx); err != nil {
		return err
	}
	if !revision.IsValid() || !lowWaterMark.IsValid() || editor == nil {
		return svn.NewError(svn.ErrIncorrectParams, "invalid replay arguments")
	}
	current, _, err := session.repository.Root(ctx, revision)
	if err != nil {
		return err
	}
	// svnserve/serve.c (1.15.0): replay and replay_range share replay_one_revision.
	return session.repository.Replay(ctx, current, session.base, lowWaterMark, sendDeltas, editor, session.authzRead())
}

// ReplayRange replays revisions from start through end, opening a new editor for each.
//
// Ported from subversion/libsvn_ra/ra_loader.c (1.15.0): replay_range_from_replays
// libsvn_ra_local/ra_plugin.c: svn_ra_local__replay_range selects this fallback.
func (session *Session) ReplayRange(ctx context.Context, start, end, low svn.Revnum, send bool, begin func(svn.Revnum, svn.Props) (delta.Editor, error), finish func(svn.Revnum, svn.Props, delta.Editor) error) error {
	if err := session.validSession(ctx); err != nil {
		return err
	}
	if !start.IsValid() || end < start || !low.IsValid() || begin == nil || finish == nil {
		return svn.NewError(svn.ErrIncorrectParams, "invalid replay range arguments")
	}
	history := session.history()
	for revision := start; ; revision++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		// svnserve/serve.c (1.15.0): replay_range calls svn_repos_fs_revision_proplist.
		props, err := history.RevisionProps(ctx, revision)
		if err != nil {
			return err
		}
		editor, err := begin(revision, props.Clone())
		if err != nil {
			return err
		}
		err = session.Replay(ctx, revision, low, send, editor)
		if err == nil {
			err = finish(revision, props, editor)
		}
		if err != nil {
			if editor != nil {
				_ = editcleanup.Abort(ctx, editor)
			}
			return err
		}
		if revision == end {
			break
		}
	}
	return nil
}
