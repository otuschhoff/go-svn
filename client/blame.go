package client

import (
	"bytes"
	"context"
	"fmt"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	internaldiff "github.com/otuschhoff/go-svn/internal/diff"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
)

type BlameOptions struct {
	InfoOptions
	Start         svn.Revision
	End           svn.Revision
	IncludeMerged bool
	Force         bool
	DiffOptions   internaldiff.Options
}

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

func (client *Client) Blame(ctx context.Context, targetValue string, options BlameOptions, callback func(BlameLine) error) error {
	if callback == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil blame callback")
	}
	_, peg, err := SplitPegTarget(targetValue)
	if err != nil {
		return err
	}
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
	target, err := client.resolveTarget(ctx, targetValue, options.InfoOptions)
	if err != nil {
		return err
	}
	defer func() {
		if target != nil {
			target.close()
		}
	}()
	resolve := func(r svn.Revision) (svn.Revnum, error) {
		if target.workingInfo != nil {
			return resolveWCRevision(ctx, target.session, target.workingInfo, r)
		}
		return resolveRARevision(ctx, target.session, r)
	}
	start := svn.Revnum(1)
	if options.Start.Kind != svn.RevisionUnspecified {
		start, err = resolve(options.Start)
		if err != nil {
			return err
		}
	}
	end, err := resolve(options.End)
	if err != nil {
		return err
	}
	working := target.workingInfo != nil && (options.End.Kind == svn.RevisionUnspecified || options.End.Kind == svn.RevisionWorking)
	if youngest := max(start, end); youngest != target.revision {
		target.close()
		opts := options.InfoOptions
		opts.Revision = numericRevision(youngest)
		target, err = client.resolveTarget(ctx, targetValue, opts)
		if err != nil {
			return err
		}
	}
	var current, mainText []byte
	var origins, mainOrigins []int
	metadata := []blameRevision{{revision: svn.InvalidRevnum}}
	properties := make(svn.Props)
	// libsvn_client/blame.c: seed forward attribution with the preceding text.
	first := max(0, start-1)
	backward := start > end
	if backward {
		first = start
	}
	var textBufs [3]bytes.Buffer
	curBuf, mainBuf := -1, -1
	previous := 0
	err = target.session.GetFileRevs(ctx, target.path, first, end, options.IncludeMerged, func(_ context.Context, revision ra.FileRevision) error {
		for name, value := range revision.PropDiffs {
			if value == nil {
				delete(properties, name)
			} else {
				properties[name] = append([]byte(nil), value...)
			}
		}
		next := current
		nextBuf := curBuf
		if revision.Delta != nil {
			for idx := range textBufs {
				if idx != curBuf && idx != mainBuf {
					nextBuf = idx
					break
				}
			}
			textBufs[nextBuf].Reset()
			if _, applyErr := delta.Apply(bytes.NewReader(current), &textBufs[nextBuf], revision.Delta, nil); applyErr != nil {
				return fmt.Errorf("apply blame delta: %w", applyErr)
			}
			next = textBufs[nextBuf].Bytes()
		}
		entry := blameRevision{revision: revision.Revision, author: string(revision.RevProps["svn:author"]), path: revision.Path}
		entry.date, _ = svn.ParseDate(string(revision.RevProps["svn:date"]))
		origin := len(metadata)
		metadata = append(metadata, entry)
		if backward {
			origin, previous = previous, origin
		} else if revision.Revision < start && !options.IncludeMerged {
			origin = 0
		}
		var matchErr error
		origins, matchErr = internaldiff.CarryOriginsContext(ctx, current, next, origins, origin, options.DiffOptions)
		if matchErr != nil {
			return matchErr
		}
		if options.IncludeMerged && !revision.Merged {
			if revision.Revision < start && !backward {
				origin = 0
			}
			mainOrigins, matchErr = internaldiff.CarryOriginsContext(ctx, mainText, next, mainOrigins, origin, options.DiffOptions)
			if matchErr != nil {
				return matchErr
			}
			mainText = next
			mainBuf = nextBuf
		}
		current = next
		curBuf = nextBuf
		client.notify(notify.Notify{Action: notify.ActionBlameRevision, Path: targetValue, Revision: revision.Revision})
		return nil
	})
	if err != nil {
		return err
	}
	if working {
		properties = target.workingInfo.WorkingProperties
	}
	if !options.Force && props.IsBinaryMIMEType(string(properties[props.MIMEType])) {
		return svn.NewError(svn.ErrClientIsBinaryFile, targetValue)
	}
	if working {
		next, err := canonicalDiffWorking(target.workingInfo)
		if err != nil {
			return err
		}
		origins, err = internaldiff.CarryOriginsContext(ctx, current, next, origins, 0, options.DiffOptions)
		if err != nil {
			return err
		}
		if options.IncludeMerged {
			mainOrigins, err = internaldiff.CarryOriginsContext(ctx, mainText, next, mainOrigins, 0, options.DiffOptions)
			if err != nil {
				return err
			}
		}
		current = next
	}
	for i, line := range internaldiff.Lines(current) {
		originIdx := 0
		if i < len(origins) && origins[i] >= 0 && origins[i] < len(metadata) {
			originIdx = origins[i]
		}
		entry := metadata[originIdx]
		result := BlameLine{LineNumber: i + 1, Line: line, MergedRevision: svn.InvalidRevnum}
		if options.IncludeMerged && i < len(mainOrigins) && mainOrigins[i] >= 0 && mainOrigins[i] < len(metadata) {
			result.MergedRevision, result.MergedAuthor, result.MergedDate, result.MergedPath = entry.revision, entry.author, entry.date, entry.path
			entry = metadata[mainOrigins[i]]
			result.Merged = result.MergedRevision.IsValid() && result.MergedRevision < entry.revision
		}
		result.Revision, result.Author, result.Date = entry.revision, entry.author, entry.date
		if err := callback(result); err != nil {
			return err
		}
	}
	return nil
}
