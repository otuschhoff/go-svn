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
	"sync"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/editcleanup"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	aprEINVAL              svn.Code = 22 // APR_EINVAL (svnsync.c:491,809,818,853,1366,1486,1524,1654).
	prefix                          = "svn:sync-"
	fromURL                         = prefix + "from-url"
	fromUUID                        = prefix + "from-uuid"
	last                            = prefix + "last-merged-rev"
	copying                         = prefix + "currently-copying"
	lock                            = prefix + "lock"
	maxLockAcquireAttempts          = 10
	lockReleaseTimeout              = 30 * time.Second
	lockRetryDelay                  = time.Second

	revParseBase       = 10
	revParseBitSize    = 63
	revBufSize         = 24
	uuidByteLen        = 16
	uuidVersionByte    = 6
	uuidVariantByte    = 8
	uuidVersionMask    = 0x0f
	uuidVersion4       = 0x40
	uuidVariantMask    = 0x3f
	uuidVariantRFC4122 = 0x80
)

//nolint:gochecknoglobals // cached process hostname for svnsync operational lock tokens
var cachedLockHostname = sync.OnceValues(os.Hostname)

func nonNilContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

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
	n, err := strconv.ParseUint(string(v), revParseBase, revParseBitSize)
	if err != nil {
		return 0, svn.NewError(svn.ErrMalformedFile, fmt.Sprintf("invalid synchronization revision %q", v))
	}
	return svn.Revnum(n), nil
}

// Info reads the revision-zero metadata without opening the source (info_cmd).
func Info(ctx context.Context, dst ra.Session) (Metadata, error) {
	if dst == nil {
		return Metadata{}, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	p, err := dst.RevProps(ctx, 0)
	if err != nil {
		return Metadata{}, err
	}
	if len(p[fromURL]) == 0 || len(p[fromUUID]) == 0 || len(p[last]) == 0 {
		return Metadata{}, svn.NewError(svn.ErrBadURL, fmt.Sprintf("Repository '%s' is not initialized for synchronization", dst.URL()))
	}
	rev, err := revision(p[last])
	return Metadata{string(p[fromURL]), string(p[fromUUID]), rev}, err
}

func (m Mirror) notify(format string, args ...any) {
	if m.Notify != nil {
		m.Notify(fmt.Sprintf(format, args...))
	}
}

func newLockToken() ([]byte, error) {
	host, err := cachedLockHostname()
	if err != nil {
		return nil, fmt.Errorf("determine lock owner: %w", err)
	}
	var id [uuidByteLen]byte
	if _, err = rand.Read(id[:]); err != nil {
		return nil, fmt.Errorf("generate lock token: %w", err)
	}
	id[uuidVersionByte] = id[uuidVersionByte]&uuidVersionMask | uuidVersion4
	id[uuidVariantByte] = id[uuidVariantByte]&uuidVariantMask | uuidVariantRFC4122
	return fmt.Appendf(nil, "%s:%x-%x-%x-%x-%x", host, id[:4], id[4:6], id[6:8], id[8:10], id[10:]), nil
}

func waitLockRetry(ctx context.Context) error {
	timer := time.NewTimer(lockRetryDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// get_lock and libsvn_ra/util.c: svn_ra__get_operational_lock.
func (m Mirror) acquire(ctx context.Context) ([]byte, error) {
	token, err := newLockToken()
	if err != nil {
		return nil, err
	}
	for attempt := range maxLockAcquireAttempts {
		locked, err := m.tryLock(ctx, token)
		if err != nil {
			return nil, err
		}
		if locked {
			return token, nil
		}
		// Only sleep between attempts; never sleep after the final failed attempt.
		if attempt+1 < maxLockAcquireAttempts {
			if err := waitLockRetry(ctx); err != nil {
				return nil, err
			}
		}
	}
	return nil, svn.NewError(aprEINVAL, fmt.Sprintf("Couldn't get lock on destination repos after %d attempts", maxLockAcquireAttempts))
}

// tryLock makes one attempt to claim the destination lock, returning (false, nil)
// when another process currently holds it or won a concurrent CAS race.
func (m Mirror) tryLock(ctx context.Context, token []byte) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	old, found, err := m.Destination.RevProp(ctx, 0, lock)
	if err != nil {
		return false, err
	}
	if found && !m.StealLock {
		m.notify("Failed to get lock on destination repos, currently held by '%s'\n", old)
		return false, nil
	}
	if found && old == nil {
		old = []byte{}
	}
	err = m.Destination.ChangeRevProp(ctx, 0, lock, token, old, false)
	if errors.Is(err, svn.ErrFSPropBasevalueMismatch) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if found {
		m.notify("Stole lock previously held by '%s'\n", old)
	}
	return true, nil
}

// release retries on a fresh connection when cancellation has interrupted an svn:// stream.
// Only the token-guarded deletion is retried.
func (m Mirror) release(ctx context.Context, token []byte) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), lockReleaseTimeout)
	defer cancel()
	err := m.Destination.ChangeRevProp(cleanup, 0, lock, nil, token, false)
	if err == nil || ctx.Err() == nil {
		return err
	}
	reopen, ok := m.Destination.(interface {
		Reopen(context.Context) (ra.Session, error)
	})
	if !ok {
		return err
	}
	fresh, reopenErr := reopen.Reopen(cleanup)
	if reopenErr != nil {
		return errors.Join(err, reopenErr)
	}
	defer func() { _ = fresh.Close() }()
	return fresh.ChangeRevProp(cleanup, 0, lock, nil, token, false)
}

// with_locked. Never release another process's lock.
func (m Mirror) withLock(ctx context.Context, fn func() error) (err error) {
	token, err := m.acquire(ctx)
	if err != nil {
		return err
	}
	stolen := false
	defer func() {
		if !stolen {
			err = errors.Join(err, m.release(ctx, token))
		}
	}()
	// Check the write as well as the CAS for older, non-atomic lock users.
	current, _, err := m.Destination.RevProp(ctx, 0, lock)
	if err != nil {
		return err
	}
	if string(current) != string(token) {
		stolen = true
		return svn.NewError(svn.ErrFSPropBasevalueMismatch, fmt.Sprintf("Lock was stolen by '%s'", current))
	}
	return fn()
}

type operation struct {
	Mirror
	normalizedRev, normalizedNode int
}

func (m Mirror) run(ctx context.Context, fn func(context.Context, *operation) error) error {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.Source == nil || m.Destination == nil {
		return svn.ErrIncorrectParams
	}
	if m.DisableLocking && m.StealLock {
		return svn.NewError(svn.ErrCLArgParsingError, "--disable-locking and --steal-lock are mutually exclusive")
	}
	op := &operation{Mirror: m}
	if _, err := op.normalize([]byte{}, &op.normalizedRev); err != nil {
		return err
	}
	if err := checkTarget(ctx, m.Destination); err != nil {
		return err
	}
	if m.DisableLocking {
		return op.perform(ctx, fn)
	}
	return m.withLock(ctx, func() error { return op.perform(ctx, fn) })
}

// open_target_session.
func checkTarget(ctx context.Context, dst ra.Session) error {
	root, err := dst.RepositoryRoot(ctx)
	if err != nil {
		return err
	}
	if root != dst.URL() {
		return svn.NewError(aprEINVAL, fmt.Sprintf("Session is rooted at '%s' but the repos root is '%s'", dst.URL(), root))
	}
	atomic, err := dst.HasCapability(ctx, ra.CapabilityAtomicRevprops)
	if err != nil {
		return err
	}
	if !atomic {
		return svn.NewError(svn.ErrUnsupportedFeature, "Target server does not support atomic revision property edits")
	}
	return nil
}

func (o *operation) perform(ctx context.Context, fn func(context.Context, *operation) error) error {
	if err := fn(ctx, o); err != nil {
		return err
	}
	if o.normalizedRev+o.normalizedNode > 0 {
		o.notify("NOTE: Normalized svn:* properties to LF line endings (%d rev-props, %d node-props).\n", o.normalizedRev, o.normalizedNode)
	}
	return nil
}

func (o *operation) setString(ctx context.Context, name, v string) error {
	return o.Destination.ChangeRevProp(ctx, 0, name, []byte(v), nil, true)
}

func (o *operation) setRev(ctx context.Context, name string, r svn.Revnum) error {
	var buf [revBufSize]byte
	return o.Destination.ChangeRevProp(ctx, 0, name, strconv.AppendInt(buf[:0], int64(r), revParseBase), nil, true)
}

// Init records the source (do_initialize). Set allowNonEmpty only for a known
// matching prefix of the source history; existing revisions aren't compared.
func (m Mirror) Init(ctx context.Context, allowNonEmpty bool) error {
	if m.Source != nil && m.Destination != nil && m.Source.URL() != "" && m.Source.URL() == m.Destination.URL() {
		return svn.NewError(aprEINVAL, "Cannot initialize a repository with itself")
	}
	return m.run(ctx, func(ctx context.Context, o *operation) error {
		head, err := o.uninitializedHead(ctx, allowNonEmpty)
		if err != nil {
			return err
		}
		if err = o.checkSource(ctx, head); err != nil {
			return err
		}
		uuid, err := m.Source.UUID(ctx)
		if err != nil {
			return err
		}
		if err = o.setString(ctx, fromURL, m.Source.URL()); err != nil {
			return err
		}
		if err = o.setString(ctx, fromUUID, uuid); err != nil {
			return err
		}
		if err = o.setRev(ctx, last, head); err != nil {
			return err
		}
		return o.copyProps(ctx, head, false)
	})
}

// uninitializedHead returns the destination HEAD unless existing history or metadata forbids
// initializing it.
func (o *operation) uninitializedHead(ctx context.Context, allowNonEmpty bool) (svn.Revnum, error) {
	head, err := o.Destination.LatestRevision(ctx)
	if err != nil {
		return 0, err
	}
	if head != 0 && !allowNonEmpty {
		return 0, svn.NewError(aprEINVAL, "Destination repository already contains revision history; consider using --allow-non-empty if the repository's revisions are known to mirror their respective revisions in the source repository")
	}
	old, found, err := o.Destination.RevProp(ctx, 0, fromURL)
	if err != nil {
		return 0, err
	}
	if found && !allowNonEmpty {
		return 0, svn.NewError(aprEINVAL, fmt.Sprintf("Destination repository is already synchronizing from '%s'", old))
	}
	return head, nil
}

func (o *operation) checkSource(ctx context.Context, head svn.Revnum) error {
	root, err := o.Source.RepositoryRoot(ctx)
	if err != nil {
		return err
	}
	if root != o.Source.URL() {
		partial, capErr := o.Source.HasCapability(ctx, ra.CapabilityPartialReplay)
		if capErr != nil {
			return capErr
		}
		if !partial {
			return svn.ErrRAPartialReplayNotSupported
		}
	}
	if head == 0 {
		return nil
	}
	latest, err := o.Source.LatestRevision(ctx)
	if err != nil {
		return err
	}
	if latest < head {
		return svn.NewError(aprEINVAL, "Destination repository has more revisions than source repository")
	}
	return nil
}

// open_source_session: an explicit alternate source URL must have the recorded UUID.
func (o *operation) checkpoint(ctx context.Context) (svn.Revnum, error) {
	info, err := Info(ctx, o.Destination)
	if err != nil {
		return 0, err
	}
	uuid, err := o.Source.UUID(ctx)
	if err != nil {
		return 0, err
	}
	if uuid != info.UUID {
		return 0, svn.NewError(svn.ErrRAUUIDMismatch, fmt.Sprintf("Repository UUID '%s' doesn't match expected UUID '%s'", uuid, info.UUID))
	}
	return info.LastMerged, nil
}

// CopyRevProps refreshes an inclusive range in either direction (do_copy_revprops).
// Pass the same revision twice for one revision; svn.InvalidRevnum means last merged.
func (m Mirror) CopyRevProps(ctx context.Context, start, end svn.Revnum) error {
	return m.run(ctx, func(ctx context.Context, o *operation) error {
		merged, err := o.checkpoint(ctx)
		if err != nil {
			return err
		}
		first, err := syncedRevision(start, merged)
		if err != nil {
			return err
		}
		final, err := syncedRevision(end, merged)
		if err != nil {
			return err
		}
		return o.copyRange(ctx, first, final)
	})
}

func syncedRevision(r, merged svn.Revnum) (svn.Revnum, error) {
	if r == svn.InvalidRevnum {
		r = merged
	}
	if !r.IsValid() {
		return 0, svn.ErrIncorrectParams
	}
	if r > merged {
		return 0, svn.NewError(aprEINVAL, fmt.Sprintf("Cannot copy revprops for a revision (%d) that has not been synchronized yet", r))
	}
	return r, nil
}

func (o *operation) copyRange(ctx context.Context, start, end svn.Revnum) error {
	step := svn.Revnum(1)
	if start > end {
		step = -1
	}
	for r := start; ; r += step {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := o.copyProps(ctx, r, true); err != nil {
			return err
		}
		if r == end {
			return nil
		}
	}
}

func (o *operation) complete(ctx context.Context, r svn.Revnum) error {
	if err := o.setRev(ctx, last, r); err != nil {
		return err
	}
	var buf [revBufSize]byte
	return o.Destination.ChangeRevProp(ctx, 0, copying, nil, strconv.AppendInt(buf[:0], int64(r), revParseBase), false)
}

// Sync replays through source HEAD, resuming interrupted revisions (do_synchronize).
func (m Mirror) Sync(ctx context.Context) error {
	return m.run(ctx, func(ctx context.Context, o *operation) error { return o.sync(ctx) })
}

func (o *operation) sync(ctx context.Context) error {
	merged, err := o.checkpoint(ctx)
	if err != nil {
		return err
	}
	merged, err = o.resume(ctx, merged)
	if err != nil {
		return err
	}
	latest, err := o.Source.LatestRevision(ctx)
	if err != nil || latest <= merged {
		return err
	}
	commitProps, err := o.Destination.HasCapability(ctx, ra.CapabilityCommitRevprops)
	if err != nil {
		return err
	}
	p := replay{operation: o, next: merged + 1, latest: latest, commitProps: commitProps}
	err = o.Source.ReplayRange(ctx, p.next, latest, 0, true,
		func(r svn.Revnum, props svn.Props) (delta.Editor, error) { return p.begin(ctx, r, props) },
		func(r svn.Revnum, props svn.Props, ed delta.Editor) error { return p.finish(ctx, r, props, ed) },
	)
	if p.active != nil {
		abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lockReleaseTimeout)
		err = errors.Join(err, editcleanup.Abort(abortCtx, p.active))
		cancel()
	}
	if err == nil && !p.done {
		return svn.NewError(svn.ErrIncompleteData, fmt.Sprintf("incomplete replay at r%d", p.next))
	}
	return err
}

// resume finishes a revision whose commit succeeded before an interruption and returns the
// resulting last merged revision.
func (o *operation) resume(ctx context.Context, merged svn.Revnum) (svn.Revnum, error) {
	v, found, err := o.Destination.RevProp(ctx, 0, copying)
	if err != nil {
		return 0, err
	}
	head, err := o.Destination.LatestRevision(ctx)
	if err != nil {
		return 0, err
	}
	if !found {
		if head != merged {
			return 0, svn.NewError(aprEINVAL, fmt.Sprintf("Destination HEAD (%d) is not the last merged revision (%d); have you committed to the destination without using svnsync?", head, merged))
		}
		return merged, nil
	}
	r, err := revision(v)
	if err != nil {
		return 0, err
	}
	if r < merged || r-merged > 1 || head != merged && head != r {
		return 0, svn.NewError(aprEINVAL, fmt.Sprintf("Revision being currently copied (%d), last merged revision (%d), and destination HEAD (%d) are inconsistent; have you committed to the destination without using svnsync?", r, merged, head))
	}
	if r != head {
		return merged, nil
	}
	if r > merged {
		if err = o.copyProps(ctx, r, true); err != nil {
			return 0, err
		}
	}
	return r, o.complete(ctx, r)
}

type replay struct {
	*operation
	next, latest, committed svn.Revnum
	commitProps, done       bool
	active                  delta.Editor
}

// replay_rev_started and commit_callback.
func (p *replay) begin(ctx context.Context, r svn.Revnum, props svn.Props) (delta.Editor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.done {
		return nil, svn.NewError(svn.ErrIncompleteData, fmt.Sprintf("unexpected replay revision %d after r%d", r, p.latest))
	}
	if p.active != nil || r != p.next {
		return nil, svn.NewError(svn.ErrIncompleteData, fmt.Sprintf("unexpected replay revision %d, expected %d", r, p.next))
	}
	if err := p.setRev(ctx, copying, r); err != nil {
		return nil, err
	}
	filtered := filter(props, p.commitProps, true)
	if _, ok := filtered[svnprops.Log]; !ok {
		filtered[svnprops.Log] = []byte{}
	}
	if err := p.normalizeRevProps(filtered); err != nil {
		return nil, err
	}
	p.committed = svn.InvalidRevnum
	ed, err := p.Destination.GetCommitEditor(ctx, filtered, nil, false, func(i *ra.CommitInfo) error {
		if i != nil {
			p.committed = i.Revision
			p.notify("Committed revision %d.\n", i.Revision)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	p.active = delta.Cancel(ctx, &editor{Editor: ed, operation: p.operation, base: r - 1})
	return p.active, nil
}

// replay_rev_finished. Never advance the checkpoint before revprops are durable.
func (p *replay) finish(ctx context.Context, r svn.Revnum, props svn.Props, ed delta.Editor) error {
	if p.done || r != p.next || p.active == nil || ed == nil {
		return svn.NewError(svn.ErrIncompleteData, fmt.Sprintf("unexpected end of replay revision %d", r))
	}
	if err := ed.CloseEdit(ctx); err != nil {
		return err
	}
	p.active = nil
	if p.committed != r {
		return svn.NewError(aprEINVAL, fmt.Sprintf("Commit created r%d but should have created r%d", p.committed, r))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if props == nil {
		props = svn.Props{}
	}
	if err := p.writeProps(ctx, r, filter(props, p.commitProps, false), props, false); err != nil {
		return err
	}
	if err := p.complete(ctx, r); err != nil {
		return err
	}
	if r == p.latest {
		p.done = true
	} else {
		p.next++
	}
	p.copied(r, props)
	return nil
}
