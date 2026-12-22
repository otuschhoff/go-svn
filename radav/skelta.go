package radav

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/spillbuf"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	headerDeltaBase       = "SVN-Delta-Base"
	headerAcceptEncoding  = "Accept-Encoding"
	encodingSvndiff       = "svndiff"
	skeltaPrefetchWorkers = 4
	maxSkeltaFileBytes    = 4 << 30
	fetchChunkSize        = 32 << 10
	skeltaTempPattern     = "gosvn-skelta-*"
)

//nolint:gochecknoglobals // process-wide sync.Pool for skelta GET scratch buffers
var fetchBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, fetchChunkSize)
		return &buf
	},
}

func applyEncodedDelta(ctx context.Context, file delta.FileEditor, baseChecksum, encoded string) error {
	base, err := parseOptionalChecksum(baseChecksum)
	if err != nil {
		return err
	}
	handler, err := file.ApplyTextDelta(ctx, base)
	if err != nil {
		return fmt.Errorf("apply inline text delta: %w", err)
	}
	reader := base64.NewDecoder(base64.StdEncoding, strings.NewReader(strings.TrimSpace(encoded)))
	return streamSvndiffDelta(ctx, reader, handler)
}

func parseOptionalChecksum(raw string) (*svn.Checksum, error) {
	if raw == "" {
		return nil, nil
	}
	parsed, err := svn.ParseChecksum(raw)
	if err != nil {
		return nil, fmt.Errorf("parse base checksum: %w", err)
	}
	return &parsed, nil
}

func (session *Session) openDeltaResponse(ctx context.Context, href, deltaBase string) (*http.Response, error) {
	if href == "" {
		return nil, malformed("fetch-file without href")
	}
	resource, err := resolveURL(session.url, href)
	if err != nil {
		return nil, err
	}
	headers := make(http.Header)
	if deltaBase != "" {
		headers.Set(headerDeltaBase, deltaBase)
		headers.Set(headerAcceptEncoding, encodingSvndiff)
	}
	response, err := session.transport.request(ctx, http.MethodGet, resource, nil, headers)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		defer drainAndClose(response)
		return nil, responseError(response)
	}
	if returnedBase := response.Header.Get(headerDeltaBase); returnedBase != "" && returnedBase != deltaBase {
		defer drainAndClose(response)
		return nil, fmt.Errorf("%w: unexpected delta base %q", svn.ErrRADAVRequestFailed, returnedBase)
	}
	return response, nil
}

func (session *Session) fetchDelta(ctx context.Context, file delta.FileEditor, href, deltaBase, baseChecksum string) error {
	response, err := session.openDeltaResponse(ctx, href, deltaBase)
	if err != nil {
		return err
	}
	defer drainAndClose(response)
	return applyDeltaBody(ctx, file, baseChecksum, response.Header.Get("Content-Type"), response.Body)
}

func applyDeltaBody(ctx context.Context, file delta.FileEditor, baseChecksum, contentType string, body io.Reader) error {
	base, err := parseOptionalChecksum(baseChecksum)
	if err != nil {
		return err
	}
	handler, err := file.ApplyTextDelta(ctx, base)
	if err != nil {
		return fmt.Errorf("apply text delta: %w", err)
	}
	mediaType, _, _ := strings.Cut(contentType, ";")
	if !strings.EqualFold(strings.TrimSpace(mediaType), davxml.Svndiff) {
		return streamPlainDelta(ctx, body, handler)
	}
	return streamSvndiffDelta(ctx, body, handler)
}

type prefetchedSkelta struct {
	done        chan struct{}
	contentType string
	buf         spillbuf.Buffer
	err         error
}

func (p *prefetchedSkelta) close() {
	_ = p.buf.Close()
}

func (session *Session) startPrefetchWorkers(fetchCtx context.Context, batch []editorNode, slots []prefetchedSkelta, wg *sync.WaitGroup) {
	var nextIdx atomic.Int32
	workers := min(skeltaPrefetchWorkers, len(batch))
	for range workers {
		wg.Go(func() {
			for {
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(batch) {
					return
				}
				session.runPrefetchSlot(fetchCtx, &slots[idx], batch[idx].checkedIn, batch[idx].deltaBase)
			}
		})
	}
}

func (session *Session) runPrefetchSlot(fetchCtx context.Context, slot *prefetchedSkelta, href, deltaBase string) {
	defer func() {
		if recover() != nil {
			slot.err = errors.New("radav: skelta prefetch panic")
		}
		close(slot.done)
	}()
	if err := fetchCtx.Err(); err != nil {
		slot.err = fmt.Errorf("prefetch canceled: %w", err)
		return
	}
	slot.prefetch(fetchCtx, session, href, deltaBase)
}

func (session *Session) flushBatchConcurrently(ctx context.Context, batch []editorNode) error {
	fetchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	slots := make([]prefetchedSkelta, len(batch))
	for i := range slots {
		slots[i].done = make(chan struct{})
		slots[i].buf.Pattern = skeltaTempPattern
	}
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
		for i := range slots {
			slots[i].close()
		}
	}()
	session.startPrefetchWorkers(fetchCtx, batch, slots, &wg)

	for i, node := range batch {
		<-slots[i].done
		if slots[i].err != nil {
			return slots[i].err
		}
		reader, err := slots[i].buf.Reader()
		if err != nil {
			slots[i].close()
			return fmt.Errorf("open prefetched skelta: %w", err)
		}
		err = applyDeltaBody(ctx, node.file, node.baseChecksum, slots[i].contentType, reader)
		slots[i].close()
		if err != nil {
			return err
		}
		if closeErr := node.file.Close(ctx, nil); closeErr != nil {
			return fmt.Errorf("close fetched file: %w", closeErr)
		}
	}
	return nil
}

func (p *prefetchedSkelta) prefetch(ctx context.Context, session *Session, href, deltaBase string) {
	response, err := session.openDeltaResponse(ctx, href, deltaBase)
	if err != nil {
		p.err = err
		return
	}
	defer drainAndClose(response)
	p.contentType = response.Header.Get("Content-Type")

	if readErr := p.buf.ReadFromLimit(response.Body, response.ContentLength, maxSkeltaFileBytes); readErr != nil {
		if errors.Is(readErr, spillbuf.ErrMaxBytesExceeded) {
			p.err = fmt.Errorf("%w: skelta response exceeds %d bytes", svn.ErrRADAVMalformedData, int64(maxSkeltaFileBytes))
			return
		}
		p.err = readErr
	}
}

func streamPlainDelta(ctx context.Context, body io.Reader, handler delta.WindowHandler) error {
	bufPtr, ok := fetchBufPool.Get().(*[]byte)
	if !ok || bufPtr == nil {
		b := make([]byte, fetchChunkSize)
		bufPtr = &b
	}
	defer fetchBufPool.Put(bufPtr)
	buffer := *bufPtr
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("fetch file canceled: %w", err)
		}
		count, readErr := body.Read(buffer)
		if count > 0 {
			window := &delta.Window{TargetLength: count, Ops: []delta.Op{{Kind: delta.OpNew, Length: count}}, NewData: bytes.Clone(buffer[:count])}
			if winErr := handler.Window(window); winErr != nil {
				return fmt.Errorf("write plain delta window: %w", winErr)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return fmt.Errorf("read fetched file: %w", readErr)
		}
	}
	if closeErr := handler.Close(); closeErr != nil {
		return fmt.Errorf("close plain delta handler: %w", closeErr)
	}
	return nil
}

func streamSvndiffDelta(ctx context.Context, body io.Reader, handler delta.WindowHandler) error {
	windows, err := delta.NewSvndiffReader(body)
	if err != nil {
		return fmt.Errorf("decode svndiff: %w", err)
	}
	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("svndiff canceled: %w", ctxErr)
		}
		window, winErr := windows.NextWindow()
		if errors.Is(winErr, io.EOF) {
			break
		}
		if winErr != nil {
			return fmt.Errorf("read svndiff window: %w", winErr)
		}
		if applyErr := handler.Window(window); applyErr != nil {
			return fmt.Errorf("apply svndiff window: %w", applyErr)
		}
	}
	if err := handler.Close(); err != nil {
		return fmt.Errorf("close svndiff delta handler: %w", err)
	}
	return nil
}
