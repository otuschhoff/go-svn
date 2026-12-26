package radav

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/spillbuf"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

// GetFileRevs streams file history. A delta is valid only during its handler call.
func (session *Session) GetFileRevs(ctx context.Context, name string, startRevision, endRevision svn.Revnum, includeMerged bool, handler ra.FileRevHandler) error {
	var err error
	ctx, err = session.prepareNetwork(ctx)
	if err != nil {
		return err
	}
	if err = validateRelpath(name); err != nil {
		return err
	}
	rawURL, err := session.reportURL(ctx, max(startRevision, endRevision))
	if err != nil {
		return err
	}
	var body strings.Builder
	body.WriteString(`<S:file-revs-report xmlns:S="svn:">`)
	xmlText(&body, "S:start-revision", strconv.FormatInt(int64(startRevision), 10))
	xmlText(&body, "S:end-revision", strconv.FormatInt(int64(endRevision), 10))
	if includeMerged {
		body.WriteString(`<S:include-merged-revisions/>`)
	}
	xmlText(&body, "S:path", name)
	body.WriteString(`</S:file-revs-report>`)
	return session.report(ctx, rawURL, []byte(body.String()), func(decoder *xml.Decoder) error {
		return decodeFileRevisions(ctx, decoder, handler)
	})
}

func decodeFileRevisions(ctx context.Context, decoder *xml.Decoder, handler ra.FileRevHandler) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read file revisions report at byte %d: %w", decoder.InputOffset(), err)
		}
		start, ok := token.(xml.StartElement)
		if !ok || start.Name.Space != nsSVN || start.Name.Local != "file-rev" {
			continue
		}
		if err := decodeFileRevision(ctx, decoder, start, handler); err != nil {
			return err
		}
	}
}

func decodeFileRevision(ctx context.Context, decoder *xml.Decoder, start xml.StartElement, handler ra.FileRevHandler) error {
	number := revisionAttribute(start, "rev")
	if !number.IsValid() {
		return malformed("invalid file revision")
	}
	revision := ra.FileRevision{Path: attribute(start, "path"), Revision: number, RevProps: make(svn.Props), PropDiffs: make(svn.Props)}
	deliverMetadata := handler
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		token, err := decoder.Token()
		if err != nil {
			return fmt.Errorf("read file revision %d: %w", number, err)
		}
		if end, ok := token.(xml.EndElement); ok && end.Name == start.Name {
			break
		}
		child, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		if child.Name == (xml.Name{Space: nsSVN, Local: "txdelta"}) {
			err = deliverFileRevisionDelta(ctx, decoder, child, revision, handler)
			deliverMetadata = nil // The delta handler already received this revision.
		} else {
			err = decodeFileRevisionMetadata(decoder, child, &revision)
		}
		if err != nil {
			return err
		}
	}
	if deliverMetadata != nil {
		return deliverMetadata(ctx, revision)
	}
	return nil
}

func decodeFileRevisionMetadata(decoder *xml.Decoder, value xml.StartElement, revision *ra.FileRevision) error {
	if value.Name.Space != nsSVN {
		if err := decoder.Skip(); err != nil {
			return fmt.Errorf("skip file revision extension at byte %d: %w", decoder.InputOffset(), err)
		}
		return nil
	}
	switch value.Name.Local {
	case "rev-prop", "set-prop":
		data, err := decodePropertyElement(decoder, value)
		if err != nil {
			return err
		}
		if value.Name.Local == "rev-prop" {
			revision.RevProps[attribute(value, "name")] = data
		} else {
			revision.PropDiffs[attribute(value, "name")] = data
		}
	case "remove-prop":
		revision.PropDiffs[attribute(value, "name")] = nil
	case "merged-revision":
		revision.Merged = true
	}
	return nil
}

func decodePropertyElement(decoder *xml.Decoder, start xml.StartElement) ([]byte, error) {
	var text string
	if err := decoder.DecodeElement(&text, &start); err != nil {
		return nil, fmt.Errorf("decode file revision property at byte %d: %w", decoder.InputOffset(), err)
	}
	if encoding := attribute(start, "encoding"); encoding != "" {
		if encoding != encodingBase64 {
			return nil, malformed("unsupported property encoding %q", encoding)
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(text))
		if err != nil {
			return nil, malformed("invalid base64 property")
		}
		return decoded, nil
	}
	return []byte(text), nil
}

const (
	// maxFileRevDeltaSpoolBytes caps base64-encoded <S:txdelta> bodies in
	// file-revs-report responses (matching maxBulkTxdeltaBytes = 256 MiB).
	maxFileRevDeltaSpoolBytes = 256 << 20
)

func deliverFileRevisionDelta(ctx context.Context, decoder *xml.Decoder, start xml.StartElement, revision ra.FileRevision, handler ra.FileRevHandler) (resultErr error) {
	if handler == nil {
		if err := decoder.Skip(); err != nil {
			return fmt.Errorf("skip file revision %d delta: %w", revision.Revision, err)
		}
		return nil
	}
	spool := spillbuf.New("go-svn-file-rev-*.b64")
	defer func() {
		if closeErr := spool.Close(); closeErr != nil && resultErr == nil {
			resultErr = fmt.Errorf("close file revision %d delta spool: %w", revision.Revision, closeErr)
		}
	}()
	if err := spoolFileDelta(ctx, decoder, start.Name, spool); err != nil {
		return err
	}
	reader, err := spool.Reader()
	if err != nil {
		return fmt.Errorf("open file revision %d delta spool: %w", revision.Revision, err)
	}
	var src io.Reader = reader
	if spool.Spilled() {
		src = bufio.NewReader(reader)
	}
	windowReader, err := delta.NewSvndiffReader(base64.NewDecoder(base64.StdEncoding, src))
	if err != nil {
		return svn.Wrap(svn.ErrRADAVMalformedData, "", err)
	}
	revision.Delta = windowReader
	return handler(ctx, revision)
}

func spoolFileDelta(ctx context.Context, decoder *xml.Decoder, name xml.Name, dst *spillbuf.Buffer) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		token, err := decoder.Token()
		if err != nil {
			return fmt.Errorf("read file revision delta at byte %d: %w", decoder.InputOffset(), err)
		}
		switch value := token.(type) {
		case xml.CharData:
			if int64(len(value)) > maxFileRevDeltaSpoolBytes-dst.Size() {
				return malformed("file revision delta exceeds %d bytes", maxFileRevDeltaSpoolBytes)
			}
			if _, err := dst.Write(value); err != nil {
				return fmt.Errorf("spool file revision delta at byte %d: %w", decoder.InputOffset(), err)
			}
		case xml.EndElement:
			if value.Name == name {
				return nil
			}
		}
	}
}
