// Package svnsync mirrors Subversion repositories using caller-owned RA sessions.
// Ported from Apache Subversion 1.15.0, subversion/svnsync/svnsync.c.
package svnsync

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/editcleanup"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	aprEINVAL svn.Code = 22 // APR_EINVAL (svnsync.c:491,809,818,853,1366,1486,1524,1654).
	prefix             = "svn:sync-"
	fromURL            = prefix + "from-url"
	fromUUID           = prefix + "from-uuid"
	last               = prefix + "last-merged-rev"
	copying            = prefix + "currently-copying"
	lock               = prefix + "lock"
)

// Mirror binds two distinct sessions. Only svnsync should write to Destination,
// which must be rooted at the repository root and permit revprop changes.
type Mirror struct {
	Source, Destination ra.Session
	// SourcePropEncoding defaults to UTF-8. ISO-8859-1 and ISO-8859-3 are also supported.
	SourcePropEncoding string
	// Notify receives synchronous svnsync progress text, including partial lines.
	Notify func(string)
	// DisableLocking requires external serialization. StealLock is for stale locks only.
	DisableLocking, StealLock bool
	// SkipUnchanged avoids rewriting identical properties in CopyRevProps and recovery.
	SkipUnchanged bool
}

// Metadata describes the mirror's recorded source and synchronization checkpoint.
type Metadata struct {
	URL, UUID  string
	LastMerged svn.Revnum
}

func revision(v []byte) (svn.Revnum, error) {
	n, err := strconv.ParseUint(string(v), 10, 63)
	if err != nil {
		return 0, fmt.Errorf("invalid synchronization revision %q", v)
	}
	return svn.Revnum(n), nil
}

// Info reads the revision-zero metadata without opening the source (info_cmd).
func Info(ctx context.Context, dst ra.Session) (Metadata, error) {
	p, err := dst.RevProps(ctx, 0)
	if err != nil {
		return Metadata{}, errctx.Wrap("read synchronization metadata", err)
	}
	if len(p[fromURL]) == 0 || len(p[fromUUID]) == 0 || len(p[last]) == 0 {
		return Metadata{}, &svn.Error{Code: svn.ErrBadURL, Message: fmt.Sprintf("Repository '%s' is not initialized for synchronization", dst.URL())}
	}
	rev, err := revision(p[last])
	return Metadata{string(p[fromURL]), string(p[fromUUID]), rev}, err
}

func (m Mirror) notify(format string, args ...any) {
	if m.Notify != nil {
		m.Notify(fmt.Sprintf(format, args...))
	}
}

// get_lock and libsvn_ra/util.c: svn_ra__get_operational_lock.
func (m Mirror) acquire(ctx context.Context) ([]byte, error) {
	host, err := os.Hostname()
	if err != nil {
		return nil, errctx.Wrap("get host for synchronization lock", err)
	}
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&15 | 64
	id[8] = id[8]&63 | 128
	token := fmt.Appendf(nil, "%s:%x-%x-%x-%x-%x", host, id[:4], id[4:6], id[6:8], id[8:10], id[10:])
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	wait := func() error {
		if timer == nil {
			timer = time.NewTimer(time.Second)
		} else {
			timer.Reset(time.Second)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}
	for range 10 {
		acquired, claimErr := m.tryAcquire(ctx, token, wait)
		if claimErr != nil {
			return nil, claimErr
		}
		if acquired {
			return token, nil
		}
	}
	return nil, &svn.Error{Code: aprEINVAL, Message: "Couldn't get lock on destination repos after 10 attempts"}
}

// Wait only for a held lock. A lost compare-and-swap retries immediately.
func (m Mirror) tryAcquire(ctx context.Context, token []byte, wait func() error) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, errctx.Wrap("start lock attempt", err)
	}
	old, found, err := m.Destination.RevProp(ctx, 0, lock)
	if err != nil {
		return false, errctx.Wrap("read destination lock", err)
	}
	if found && !m.StealLock {
		m.notify("Failed to get lock on destination repos, currently held by '%s'\n", old)
		return false, wait()
	}
	if found && old == nil {
		old = []byte{}
	}
	err = m.Destination.ChangeRevProp(ctx, 0, lock, token, old, false)
	if errors.Is(err, svn.ErrFSPropBasevalueMismatch) {
		return false, nil
	}
	if err != nil {
		return false, errctx.Wrap("claim destination lock", err)
	}
	if found {
		m.notify("Stole lock previously held by '%s'\n", old)
	}
	return true, nil
}

type operation struct {
	Mirror
	ctx                           context.Context
	normalizedRev, normalizedNode int
}

// open_target_session, with_locked. Never release another process's lock.
func (m Mirror) run(ctx context.Context, fn func(*operation) error) (err error) {
	if err = ctx.Err(); err != nil {
		return errctx.Wrap("start mirror operation", err)
	}
	if m.Source == nil || m.Destination == nil {
		return svn.ErrIncorrectParams
	}
	if m.DisableLocking && m.StealLock {
		return &svn.Error{Code: svn.ErrCLArgParsingError, Message: "--disable-locking and --steal-lock are mutually exclusive"}
	}
	op := &operation{Mirror: m, ctx: ctx}
	if err = op.validate(); err != nil {
		return err
	}
	if !m.DisableLocking {
		token, e := m.acquire(ctx)
		if e != nil {
			return e
		}
		defer func() { err = errors.Join(err, m.release(ctx, token)) }()
		// Check the write as well as the CAS for older, non-atomic lock users.
		current, _, e := m.Destination.RevProp(ctx, 0, lock)
		if e != nil {
			return errctx.Wrap("verify destination lock", e)
		}
		if string(current) != string(token) {
			return &svn.Error{Code: svn.ErrFSPropBasevalueMismatch, Message: fmt.Sprintf("Lock was stolen by '%s'", current)}
		}
	}
	if err = fn(op); err == nil && (op.normalizedRev+op.normalizedNode) > 0 {
		m.notify("NOTE: Normalized svn:* properties to LF line endings (%d rev-props, %d node-props).\n", op.normalizedRev, op.normalizedNode)
	}
	return err
}

func (o *operation) validate() error {
	if _, normalizeErr := o.normalize([]byte{}, &o.normalizedRev); normalizeErr != nil {
		return normalizeErr
	}
	dst, ctx := o.Destination, o.ctx
	root, err := dst.RepositoryRoot(ctx)
	if err != nil {
		return errctx.Wrap("get destination repository root", err)
	}
	if root != dst.URL() {
		return &svn.Error{Code: aprEINVAL, Message: fmt.Sprintf("Session is rooted at '%s' but the repos root is '%s'", dst.URL(), root)}
	}
	atomic, err := dst.HasCapability(ctx, ra.CapabilityAtomicRevprops)
	if err != nil {
		return errctx.Wrap("check atomic revprop support", err)
	}
	if !atomic {
		return &svn.Error{Code: svn.ErrUnsupportedFeature, Message: "Target server does not support atomic revision property edits"}
	}
	return nil
}

func (m Mirror) release(ctx context.Context, token []byte) error {
	dst := m.Destination
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	releaseErr := dst.ChangeRevProp(cleanup, 0, lock, nil, token, false)
	// svn:// cancellation interrupts the stream. Retry only the token-guarded deletion.
	if reopen, ok := dst.(interface {
		Reopen(context.Context) (ra.Session, error)
	}); ok && ctx.Err() != nil && releaseErr != nil {
		fresh, e := reopen.Reopen(cleanup)
		if e == nil {
			defer func() { _ = fresh.Close() }()
			releaseErr = fresh.ChangeRevProp(cleanup, 0, lock, nil, token, false)
		} else {
			releaseErr = errors.Join(releaseErr, e)
		}
	}
	return releaseErr
}

func (o *operation) set(name string, v any) error {
	return errctx.Wrap("record synchronization metadata", o.Destination.ChangeRevProp(o.ctx, 0, name, fmt.Append(nil, v), nil, true))
}

// Init records the source (do_initialize). Set allowNonEmpty only for a known
// matching prefix of the source history; existing revisions aren't compared.
func (m Mirror) Init(ctx context.Context, allowNonEmpty bool) error {
	return m.run(ctx, func(o *operation) error {
		return o.initialize(allowNonEmpty)
	})
}

func (o *operation) initialize(allowNonEmpty bool) error {
	head, err := o.Destination.LatestRevision(o.ctx)
	if err != nil {
		return errctx.Wrap("get initial destination revision", err)
	}
	if head != 0 && !allowNonEmpty {
		return &svn.Error{Code: aprEINVAL, Message: "Destination repository already contains revision history; consider using --allow-non-empty if the repository's revisions are known to mirror their respective revisions in the source repository"}
	}
	old, found, err := o.Destination.RevProp(o.ctx, 0, fromURL)
	if err != nil {
		return errctx.Wrap("check recorded source URL", err)
	}
	if found && !allowNonEmpty {
		return &svn.Error{Code: aprEINVAL, Message: fmt.Sprintf("Destination repository is already synchronizing from '%s'", old)}
	}
	if err = o.checkSource(head); err != nil {
		return err
	}
	uuid, err := o.Source.UUID(o.ctx)
	if err != nil {
		return errctx.Wrap("get source UUID", err)
	}
	if err = o.set(fromURL, o.Source.URL()); err != nil {
		return err
	}
	if err = o.set(fromUUID, uuid); err != nil {
		return err
	}
	if err = o.set(last, head); err != nil {
		return err
	}
	return o.copyProps(head, false)
}

func (o *operation) checkSource(head svn.Revnum) error {
	root, err := o.Source.RepositoryRoot(o.ctx)
	if err != nil {
		return errctx.Wrap("get source repository root", err)
	}
	if root != o.Source.URL() {
		ok, capabilityErr := o.Source.HasCapability(o.ctx, ra.CapabilityPartialReplay)
		if capabilityErr != nil {
			return errctx.Wrap("check partial replay support", capabilityErr)
		}
		if !ok {
			return svn.ErrRAPartialReplayNotSupported
		}
	}
	if head != 0 {
		latest, err := o.Source.LatestRevision(o.ctx)
		if err != nil {
			return errctx.Wrap("check source history length", err)
		}
		if latest < head {
			return &svn.Error{Code: aprEINVAL, Message: "Destination repository has more revisions than source repository"}
		}
	}
	return nil
}

// open_source_session: an explicit alternate source URL must have the recorded UUID.
func (o *operation) checkpoint() (svn.Revnum, error) {
	info, err := Info(o.ctx, o.Destination)
	if err != nil {
		return 0, err
	}
	uuid, err := o.Source.UUID(o.ctx)
	if err != nil {
		return 0, errctx.Wrap("verify source UUID", err)
	}
	if uuid != info.UUID {
		return 0, &svn.Error{Code: svn.ErrRAUUIDMismatch, Message: fmt.Sprintf("Repository UUID '%s' doesn't match expected UUID '%s'", uuid, info.UUID)}
	}
	return info.LastMerged, nil
}

// CopyRevProps refreshes an inclusive range in either direction (do_copy_revprops).
// Pass the same revision twice for one revision; svn.InvalidRevnum means last merged.
func (m Mirror) CopyRevProps(ctx context.Context, start, end svn.Revnum) error {
	return m.run(ctx, func(o *operation) error {
		merged, err := o.checkpoint()
		if err != nil {
			return err
		}
		return o.copyRange(start, end, merged)
	})
}

func (o *operation) copyRange(start, end, merged svn.Revnum) error {
	for _, r := range []*svn.Revnum{&start, &end} {
		if *r == svn.InvalidRevnum {
			*r = merged
		}
		if !r.IsValid() {
			return svn.ErrIncorrectParams
		}
		if *r > merged {
			return &svn.Error{Code: aprEINVAL, Message: fmt.Sprintf("Cannot copy revprops for a revision (%d) that has not been synchronized yet", *r)}
		}
	}
	step := svn.Revnum(1)
	if start > end {
		step = -1
	}
	for i := start; ; i += step {
		if err := o.ctx.Err(); err != nil {
			return errctx.Wrap("copy revision properties", err)
		}
		if err := o.copyProps(i, true); err != nil {
			return err
		}
		if i == end {
			return nil
		}
	}
}

func (o *operation) complete(r svn.Revnum) error {
	if err := o.set(last, r); err != nil {
		return err
	}
	return errctx.Wrap("clear copying marker", o.Destination.ChangeRevProp(o.ctx, 0, copying, nil, fmt.Append(nil, r), false))
}

// Sync replays through source HEAD, resuming interrupted revisions (do_synchronize).
func (m Mirror) Sync(ctx context.Context) error { return m.run(ctx, (*operation).sync) }

func (o *operation) sync() error {
	merged, err := o.checkpoint()
	if err != nil {
		return err
	}
	merged, err = o.resume(merged)
	if err != nil {
		return err
	}
	latest, err := o.Source.LatestRevision(o.ctx)
	if err != nil || latest <= merged {
		return errctx.Wrap("get source replay limit", err)
	}
	commitProps, err := o.Destination.HasCapability(o.ctx, ra.CapabilityCommitRevprops)
	if err != nil {
		return errctx.Wrap("check commit revprop support", err)
	}
	p := replay{operation: o, next: merged + 1, commitProps: commitProps}
	err = o.Source.ReplayRange(o.ctx, p.next, latest, 0, true, p.begin, p.finish)
	if p.active != nil {
		err = errors.Join(err, editcleanup.Abort(o.ctx, p.active))
	}
	if err == nil && p.next != latest+1 {
		return fmt.Errorf("incomplete replay at r%d", p.next)
	}
	return err
}

// resume finishes a committed revision before replay starts. A marker ahead of
// destination HEAD means the commit itself still needs to be replayed.
func (o *operation) resume(merged svn.Revnum) (svn.Revnum, error) {
	v, found, err := o.Destination.RevProp(o.ctx, 0, copying)
	if err != nil {
		return 0, errctx.Wrap("read copying marker", err)
	}
	head, err := o.Destination.LatestRevision(o.ctx)
	if err != nil {
		return 0, errctx.Wrap("get destination revision for recovery", err)
	}
	if !found {
		if head != merged {
			return 0, &svn.Error{Code: aprEINVAL, Message: fmt.Sprintf("Destination HEAD (%d) is not the last merged revision (%d); have you committed to the destination without using svnsync?", head, merged)}
		}
		return merged, nil
	}
	r, err := revision(v)
	if err != nil {
		return 0, err
	}
	if r < merged || r-merged > 1 || head != merged && head != r {
		return 0, &svn.Error{Code: aprEINVAL, Message: fmt.Sprintf("Revision being currently copied (%d), last merged revision (%d), and destination HEAD (%d) are inconsistent; have you committed to the destination without using svnsync?", r, merged, head)}
	}
	if r != head {
		return merged, nil
	}
	if r > merged {
		if err = o.copyProps(r, true); err != nil {
			return 0, err
		}
	}
	return r, o.complete(r)
}

type replay struct {
	*operation
	next, committed svn.Revnum
	commitProps     bool
	active          delta.Editor
}

// replay_rev_started and commit_callback.
func (p *replay) begin(r svn.Revnum, props svn.Props) (delta.Editor, error) {
	if err := p.ctx.Err(); err != nil {
		return nil, errctx.Wrap("start revision replay", err)
	}
	if p.active != nil || r != p.next {
		return nil, fmt.Errorf("unexpected replay revision %d, expected %d", r, p.next)
	}
	if err := p.set(copying, r); err != nil {
		return nil, err
	}
	filtered := filter(props, p.commitProps, true)
	if _, ok := filtered["svn:log"]; !ok {
		filtered["svn:log"] = []byte{}
	}
	if err := p.normalizeRevProps(filtered); err != nil {
		return nil, err
	}
	p.committed = svn.InvalidRevnum
	ed, err := p.Destination.GetCommitEditor(p.ctx, filtered, nil, false, func(i *ra.CommitInfo) error {
		p.committed = i.Revision
		p.notify("Committed revision %d.\n", i.Revision)
		return nil
	})
	if err != nil {
		return nil, errctx.Wrap("open destination commit editor", err)
	}
	p.active = delta.Cancel(p.ctx, &editor{Editor: ed, operation: p.operation, base: r - 1})
	return p.active, nil
}

// replay_rev_finished. Never advance the checkpoint before revprops are durable.
func (p *replay) finish(r svn.Revnum, props svn.Props, ed delta.Editor) error {
	if r != p.next || p.active == nil {
		return fmt.Errorf("unexpected end of replay revision %d", r)
	}
	if err := ed.CloseEdit(p.ctx); err != nil {
		return err //nolint:wrapcheck // Replay must see the original commit callback error.
	}
	p.active = nil
	if p.committed != r {
		return &svn.Error{Code: aprEINVAL, Message: fmt.Sprintf("Commit created r%d but should have created r%d", p.committed, r)}
	}
	if err := p.ctx.Err(); err != nil {
		return errctx.Wrap("finish revision replay", err)
	}
	if props == nil {
		props = svn.Props{}
	}
	if err := p.writeProps(r, filter(props, p.commitProps, false), props, false); err != nil {
		return err
	}
	if err := p.complete(r); err != nil {
		return err
	}
	p.next++
	p.copied(r, props)
	return nil
}
