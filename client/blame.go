package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	internaldiff "github.com/otuschhoff/go-svn/internal/diff"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	"github.com/otuschhoff/go-svn/wc"
)

// BlameOptions selects the revision range and the line comparison of Client.Blame.
type BlameOptions struct {
	InfoOptions
	Start         svn.Revision
	End           svn.Revision
	IncludeMerged bool
	Force         bool
	DiffOptions   internaldiff.Options
}

// BlameLine is one line of a file with the revision that last changed it.
type BlameLine struct {
	LineNumber               int
	Revision                 svn.Revnum
	Author                   string
	Date                     time.Time
	Line                     string
	Merged                   bool
	MergedRevision           svn.Revnum
	MergedAuthor, MergedPath string
	MergedDate               time.Time
}

type blameRevision struct {
	revision svn.Revnum
	author   string
	date     time.Time
	path     string
}

// blameRun tracks the origin of each line while revisions arrive.
type blameRun struct {
	client      *Client
	targetValue string
	options     BlameOptions
	start       svn.Revnum
	backward    bool

	current, mainText    []byte // the text with, and without, merged revisions
	origins, mainOrigins []int  // for each line, an index of metadata
	metadata             []blameRevision
	properties           svn.Props
	textBufs             [3]bytes.Buffer
	curBuf, mainBuf      int // the buffers of current and mainText
	previous             int
}

// Blame reports each line of a file with the revision that last changed it.
func (client *Client) Blame(ctx context.Context, targetValue string, options BlameOptions, callback func(BlameLine) error) error {
	if callback == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil blame callback")
	}
	_, peg, err := SplitPegTarget(targetValue)
	if err != nil {
		return err
	}
	options.setDefaults(peg)
	target, err := client.resolveTarget(ctx, targetValue, options.InfoOptions)
	if err != nil {
		return err
	}
	defer func() {
		if target != nil {
			target.close()
		}
	}()
	start, end, err := blameRange(ctx, target, options)
	if err != nil {
		return err
	}
	var working *wc.Info
	if options.End.Kind == svn.RevisionUnspecified || options.End.Kind == svn.RevisionWorking {
		working = target.workingInfo
	}
	if youngest := max(start, end); youngest != target.revision {
		target.close()
		opts := options.InfoOptions
		opts.Revision = numericRevision(youngest)
		target, err = client.resolveTarget(ctx, targetValue, opts)
		if err != nil {
			return err
		}
		if working != nil {
			working = target.workingInfo
		}
	}
	b := &blameRun{client: client, targetValue: targetValue, options: options, start: start, backward: start > end, metadata: []blameRevision{{revision: svn.InvalidRevnum}}, properties: make(svn.Props), curBuf: -1, mainBuf: -1}
	// libsvn_client/blame.c: seed forward attribution with the preceding text.
	first := max(0, start-1)
	if b.backward {
		first = start
	}
	err = target.session.GetFileRevs(ctx, target.path, first, end, options.IncludeMerged, func(_ context.Context, revision ra.FileRevision) error {
		return b.addRevision(ctx, revision)
	})
	if errors.Is(err, svn.ErrFSNotFile) && target.workingInfo == nil && !options.Force && start < end {
		// svn reads the properties of a URL first if start < end, which tells a missing path from a directory.
		if _, _, fileErr := target.session.GetFile(ctx, target.path, end, nil, true); fileErr != nil {
			err = fileErr
		}
	}
	if err != nil {
		return err
	}
	return b.finish(ctx, working, callback)
}

func (options *BlameOptions) setDefaults(peg svn.Revision) {
	if options.PegRevision.Kind != svn.RevisionUnspecified {
		peg = options.PegRevision
	}
	if options.End.Kind == svn.RevisionUnspecified {
		options.End = options.Revision
		if options.End.Kind == svn.RevisionUnspecified {
			options.End = peg
		}
	}
	if options.Revision.Kind == svn.RevisionUnspecified {
		options.Revision = peg
	}
}

func blameRange(ctx context.Context, target *resolvedTarget, options BlameOptions) (svn.Revnum, svn.Revnum, error) {
	resolve := func(r svn.Revision) (svn.Revnum, error) {
		if target.workingInfo != nil {
			return resolveWCRevision(ctx, target.session, target.workingInfo, r)
		}
		return resolveRARevision(ctx, target.session, r)
	}
	start := svn.Revnum(1)
	if options.Start.Kind != svn.RevisionUnspecified {
		var err error
		if start, err = resolve(options.Start); err != nil {
			return 0, 0, err
		}
	}
	end, err := resolve(options.End)
	return start, end, err
}

func (b *blameRun) addRevision(ctx context.Context, revision ra.FileRevision) error {
	for name, value := range revision.PropDiffs {
		if value == nil {
			delete(b.properties, name)
		} else {
			b.properties[name] = bytes.Clone(value)
		}
	}
	next, nextBuf, err := b.applyDelta(revision)
	if err != nil {
		return err
	}
	entry := blameRevision{revision: revision.Revision, author: string(revision.RevProps[props.Author]), path: revision.Path}
	entry.date, _ = svn.ParseDate(string(revision.RevProps[props.Date]))
	origin := len(b.metadata)
	b.metadata = append(b.metadata, entry)
	if b.backward {
		origin, b.previous = b.previous, origin
	} else if revision.Revision < b.start && !revision.Merged {
		origin = 0
	}
	b.origins, err = internaldiff.CarryOriginsContext(ctx, b.current, next, b.origins, origin, b.options.DiffOptions)
	if err != nil {
		return err
	}
	if b.options.IncludeMerged && !revision.Merged {
		if err = b.addMainline(ctx, next, origin); err != nil {
			return err
		}
		b.mainBuf = nextBuf
	}
	b.current, b.curBuf = next, nextBuf
	b.client.notify(notify.Notify{Action: notify.ActionBlameRevision, Path: b.targetValue, Revision: revision.Revision})
	return nil
}

// applyDelta returns the text of revision and its buffer, which current and mainText do not use.
func (b *blameRun) applyDelta(revision ra.FileRevision) ([]byte, int, error) {
	if revision.Delta == nil {
		return b.current, b.curBuf, nil
	}
	free := 0
	for free == b.curBuf || free == b.mainBuf {
		free++
	}
	buffer := &b.textBufs[free]
	buffer.Reset()
	if _, err := delta.Apply(bytes.NewReader(b.current), buffer, revision.Delta, nil); err != nil {
		return nil, 0, fmt.Errorf("apply blame delta: %w", err)
	}
	return buffer.Bytes(), free, nil
}

func (b *blameRun) addMainline(ctx context.Context, next []byte, origin int) error {
	var err error
	b.mainOrigins, err = internaldiff.CarryOriginsContext(ctx, b.mainText, next, b.mainOrigins, origin, b.options.DiffOptions)
	b.mainText = next
	return err
}

// finish applies the local changes of working, unless it is nil, and reports the lines.
func (b *blameRun) finish(ctx context.Context, working *wc.Info, callback func(BlameLine) error) error {
	if working != nil {
		b.properties = working.WorkingProperties
	}
	if !b.options.Force && props.IsBinaryMIMEType(string(b.properties[props.MIMEType])) {
		return svn.NewError(svn.ErrClientIsBinaryFile, b.targetValue)
	}
	if working != nil {
		if err := b.addWorking(ctx, working); err != nil {
			return err
		}
	}
	for i, line := range internaldiff.Lines(b.current) {
		if err := callback(b.line(i, line)); err != nil {
			return err
		}
	}
	return nil
}

func (b *blameRun) addWorking(ctx context.Context, working *wc.Info) error {
	next, err := canonicalDiffWorking(ctx, working)
	if err != nil {
		return err
	}
	b.origins, err = internaldiff.CarryOriginsContext(ctx, b.current, next, b.origins, 0, b.options.DiffOptions)
	if err != nil {
		return err
	}
	if b.options.IncludeMerged {
		b.mainOrigins, err = internaldiff.CarryOriginsContext(ctx, b.mainText, next, b.mainOrigins, 0, b.options.DiffOptions)
	}
	b.current = next
	return err
}

func (b *blameRun) line(i int, text string) BlameLine {
	entry, _ := b.origin(b.origins, i)
	result := BlameLine{LineNumber: i + 1, Line: text, MergedRevision: svn.InvalidRevnum}
	if main, ok := b.origin(b.mainOrigins, i); ok && b.options.IncludeMerged {
		result.MergedRevision, result.MergedAuthor, result.MergedDate, result.MergedPath = entry.revision, entry.author, entry.date, entry.path
		entry = main
		result.Merged = result.MergedRevision.IsValid() && result.MergedRevision < entry.revision
	}
	result.Revision, result.Author, result.Date = entry.revision, entry.author, entry.date
	return result
}

// origin returns the revision of line i. It reports false, with the unknown revision, if there is none.
func (b *blameRun) origin(origins []int, i int) (blameRevision, bool) {
	if i < len(origins) && origins[i] >= 0 && origins[i] < len(b.metadata) {
		return b.metadata[origins[i]], true
	}
	return b.metadata[0], false
}
