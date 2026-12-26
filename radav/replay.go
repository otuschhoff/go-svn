package radav

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/editcleanup"
	"github.com/otuschhoff/go-svn/svn"
)

// Replay drives editor with the changes made in one revision.
// Ported from Apache Subversion 1.15.0 subversion/libsvn_ra_serf/replay.c: svn_ra_serf__replay.
func (session *Session) Replay(ctx context.Context, revision, lowWaterMark svn.Revnum, sendDeltas bool, editor delta.Editor) error {
	var err error
	ctx, err = session.prepareNetwork(ctx)
	if err != nil {
		return err
	}
	if !revision.IsValid() || !lowWaterMark.IsValid() || editor == nil {
		return svn.NewError(svn.ErrIncorrectParams, "invalid replay arguments")
	}
	return session.replay(ctx, revision, lowWaterMark, sendDeltas, editor, nil)
}

// ReplayRange replays revisions from start through end, inclusive.
// svn_ra_serf__replay_range: keep PROPFIND/REPORT pairs sequential rather
// than pipelined. Begin only once the server opens a valid editor report.
func (session *Session) ReplayRange(ctx context.Context, start, end, lowWaterMark svn.Revnum, sendDeltas bool, startRevision func(svn.Revnum, svn.Props) (delta.Editor, error), finishRevision func(svn.Revnum, svn.Props, delta.Editor) error) error {
	var err error
	ctx, err = session.prepareNetwork(ctx)
	if err != nil {
		return err
	}
	if !start.IsValid() || end < start || !lowWaterMark.IsValid() || startRevision == nil || finishRevision == nil {
		return svn.NewError(svn.ErrIncorrectParams, "invalid replay range")
	}
	for revision := start; ; revision++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		props, err := session.RevProps(ctx, revision)
		if err != nil {
			return err
		}
		var editor delta.Editor
		begin := func() (delta.Editor, error) {
			var err error
			editor, err = startRevision(revision, props.Clone())
			return editor, err
		}
		if err := session.replay(ctx, revision, lowWaterMark, sendDeltas, nil, begin); err != nil {
			return err
		}
		if err := finishRevision(revision, props, editor); err != nil {
			return err
		}
		if revision == end {
			return nil
		}
	}
}

func (session *Session) replayRequest(ctx context.Context, revision, lowWaterMark svn.Revnum, sendDeltas, ranged bool) (string, []byte, error) {
	target := session.url
	var body strings.Builder
	body.WriteString(`<S:replay-report xmlns:S="svn:">`)
	if ranged && session.info.Capabilities["replay-rev-resource"] && session.info.RevStub != "" {
		anchor, anchorErr := session.sessionAnchor()
		if anchorErr != nil {
			return "", nil, anchorErr
		}
		var err error
		target, err = session.revisionPropURL(ctx, revision)
		if err != nil {
			return "", nil, err
		}
		xmlText(&body, "S:include-path", anchor)
	} else {
		xmlText(&body, "S:revision", strconv.FormatInt(int64(revision), 10))
	}
	xmlText(&body, "S:low-water-mark", strconv.FormatInt(int64(lowWaterMark), 10))
	if sendDeltas {
		xmlText(&body, "S:send-deltas", "1")
	} else {
		xmlText(&body, "S:send-deltas", "0")
	}
	body.WriteString(`</S:replay-report>`)
	return target, []byte(body.String()), nil
}

// create_replay_body, replay_opened and replay_closed. The caller owns
// close_edit; finishing a REPORT only closes the nodes it opened.
func (session *Session) replay(ctx context.Context, revision, lowWaterMark svn.Revnum, sendDeltas bool, editor delta.Editor, begin func() (delta.Editor, error)) error {
	target, body, err := session.replayRequest(ctx, revision, lowWaterMark, sendDeltas, begin != nil)
	if err != nil {
		return err
	}
	err = session.report(ctx, target, body, func(decoder *xml.Decoder) error {
		if tagErr := readReplayRoot(decoder); tagErr != nil {
			return tagErr
		}
		if begin != nil {
			opened, beginErr := begin()
			if beginErr != nil {
				return beginErr
			}
			if opened == nil {
				return svn.NewError(svn.ErrIncorrectParams, "nil replay editor")
			}
			editor = opened
		}
		return session.driveEditor(ctx, decoder, editor, opReplay, true)
	})
	if err != nil && editor != nil {
		if abortErr := editcleanup.Abort(ctx, editor); abortErr != nil {
			return errors.Join(err, fmt.Errorf("abort edit: %w", abortErr))
		}
	}
	return err
}

func readReplayRoot(decoder *xml.Decoder) error {
	token, err := replayTag(decoder)
	if err != nil {
		return err
	}
	root, ok := token.(xml.StartElement)
	if !ok || root.Name != (xml.Name{Space: nsSVN, Local: "editor-report"}) {
		return malformed("expected editor-report")
	}
	return nil
}

func replayTag(decoder *xml.Decoder) (xml.Token, error) {
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return nil, malformed("missing replay tag")
		}
		if err != nil {
			return nil, fmt.Errorf("read replay tag: %w", err)
		}
		switch v := token.(type) {
		case xml.StartElement, xml.EndElement:
			return token, nil
		case xml.CharData:
			if strings.TrimSpace(string(v)) != "" {
				return nil, malformed("unexpected replay text")
			}
		}
	}
}

// libsvn_ra_serf/replay.c: replay_ttable and replay_closed. Unlike update,
// replay commands are siblings, with required attributes and explicit closes.
func validateReplayCommand(decoder *xml.Decoder, cmd xml.StartElement, stack []editorNode) error {
	op := cmd.Name.Local
	name := attribute(cmd, "name")
	switch op {
	case "open-root", "target-revision", "open-directory", "open-file", "delete-entry":
		if _, err := strconv.ParseInt(attribute(cmd, "rev"), 10, 64); err != nil {
			return malformed("%s without valid rev", op)
		}
	case "add-directory", "add-file":
		if !validReplayCopySource(cmd) {
			return malformed("invalid %s copy source", op)
		}
	case "change-dir-prop", "change-file-prop":
		return validateReplayProp(cmd, stack)
	case "apply-textdelta":
		return nil
	case "close-directory", "close-file":
	default:
		return malformed("unexpected replay operation %s", op)
	}
	switch op {
	case "open-directory", "open-file", "add-directory", "add-file", "delete-entry":
		if name == "" || validateRelpath(name) != nil {
			return malformed("%s without valid name", op)
		}
	}
	token, err := replayTag(decoder)
	if err != nil {
		return err
	}
	if _, ok := token.(xml.EndElement); !ok {
		return malformed("expected empty %s", op)
	}
	return nil
}

func validReplayCopySource(cmd xml.StartElement) bool {
	if attribute(cmd, "copyfrom-path") == "" {
		return attribute(cmd, "copyfrom-rev") == ""
	}
	return revisionAttribute(cmd, "copyfrom-rev").IsValid()
}

func validateReplayProp(cmd xml.StartElement, stack []editorNode) error {
	op := cmd.Name.Local
	// send-deltas=0 uses name="" as a property-change marker.
	if len(stack) == 0 || (stack[len(stack)-1].file != nil) != (op == "change-file-prop") {
		return malformed("invalid %s", op)
	}
	for _, a := range cmd.Attr {
		if a.Name == (xml.Name{Local: "name"}) {
			return nil
		}
	}
	return malformed("%s without name", op)
}
