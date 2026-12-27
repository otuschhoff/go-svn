package radav

import (
	"bufio"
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
	headerDeltaBase          = "SVN-Delta-Base"
	headerAcceptEncoding     = "Accept-Encoding"
	encodingSvndiff          = "svndiff"
	skeltaPrefetchWorkers    = 8
	maxSkeltaFileBytes       = 4 << 30
	fetchChunkSize           = 32 << 10
	skeltaTempPattern        = "gosvn-skelta-*"
	maxConsecutiveEmptyReads = 100
)

var errSkeltaPrefetchPanic = errors.New("radav: skelta prefetch panic")

//nolint:gochecknoglobals // process-wide sync.Pool for skelta GET scratch buffers
var fetchBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, fetchChunkSize)
		return &buf
	},
}

func applyEncodedDeltaBytes(ctx context.Context, file delta.FileEditor, baseChecksum string, encoded []byte) error {
	base, err := parseOptionalChecksum(baseChecksum)
	if err != nil {
		return err
	}
	handler, err := file.ApplyTextDelta(ctx, base)
	if err != nil {
		return err
	}
	reader := base64.NewDecoder(base64.StdEncoding, bytes.NewReader(bytes.TrimSpace(encoded)))
	return streamSvndiffDelta(ctx, reader, handler)
}

func parseOptionalChecksum(raw string) (*svn.Checksum, error) {
	if raw == "" {
		return nil, nil
	}
	parsed, err := svn.ParseChecksum(raw)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func (session *Session) openDeltaResponse(ctx context.Context, href, deltaBase string) (*http.Response, error) {
	if href == "" {
		return nil, malformed("fetch-file without href")
	}
	resource, err := session.resolveRepositoryResource(session.url, href)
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
		return nil, svn.NewError(svn.ErrRADAVRequestFailed, fmt.Sprintf("unexpected delta base %q", returnedBase))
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
		return err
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
			// Use a static sentinel so panic payloads never leak credentials or URLs.
			slot.err = errSkeltaPrefetchPanic
		}
		close(slot.done)
	}()
	if err := fetchCtx.Err(); err != nil {
		slot.err = err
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
		if err := ctx.Err(); err != nil {
			return err
		}
		if slots[i].err != nil {
			return slots[i].err
		}
		if err := slots[i].apply(ctx, node); err != nil {
			return err
		}
	}
	return nil
}

func (p *prefetchedSkelta) apply(ctx context.Context, node editorNode) error {
	reader, err := p.buf.Reader()
	if err != nil {
		p.close()
		return fmt.Errorf("open prefetched skelta: %w", err)
	}
	var src io.Reader = reader
	if p.buf.Spilled() {
		src = bufio.NewReader(reader)
	}
	err = applyDeltaBody(ctx, node.file, node.baseChecksum, p.contentType, src)
	p.close()
	if err != nil {
		return err
	}
	return node.file.Close(ctx, nil)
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
			p.err = svn.NewError(svn.ErrRADAVMalformedData, fmt.Sprintf("skelta response exceeds %d bytes", int64(maxSkeltaFileBytes)))
			return
		}
		p.err = readErr
	}
}

func streamPlainDelta(ctx context.Context, body io.Reader, handler delta.WindowHandler) error {
	// A FileEditor may return (nil, nil) from ApplyTextDelta when ignoring text.
	if handler == nil {
		_, err := io.Copy(io.Discard, body)
		if err != nil {
			return fmt.Errorf("drain fetched file: %w", err)
		}
		return nil
	}
	bufPtr, ok := fetchBufPool.Get().(*[]byte)
	if !ok || bufPtr == nil {
		b := make([]byte, fetchChunkSize)
		bufPtr = &b
	}
	defer fetchBufPool.Put(bufPtr)
	buffer := *bufPtr
	var ops [1]delta.Op
	window := delta.Window{Ops: ops[:]}
	emptyReads := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		count, readErr := body.Read(buffer)
		if count > 0 {
			emptyReads = 0
			ops[0] = delta.Op{Kind: delta.OpNew, Length: count}
			window.TargetLength = count
			window.NewData = buffer[:count]
			if winErr := handler.Window(&window); winErr != nil {
				return winErr
			}
		}
		switch {
		case errors.Is(readErr, io.EOF):
			return handler.Close()
		case readErr != nil:
			return fmt.Errorf("read fetched file: %w", readErr)
		case count == 0:
			emptyReads++
			if emptyReads >= maxConsecutiveEmptyReads {
				return fmt.Errorf("read fetched file: %w", io.ErrNoProgress)
			}
		}
	}
}

func streamSvndiffDelta(ctx context.Context, body io.Reader, handler delta.WindowHandler) error {
	windows, err := delta.NewSvndiffReader(body)
	if err != nil {
		return err
	}
	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		window, winErr := windows.NextWindow()
		if errors.Is(winErr, io.EOF) {
			break
		}
		if winErr != nil {
			return winErr
		}
		if handler != nil {
			if applyErr := handler.Window(window); applyErr != nil {
				return applyErr
			}
		}
	}
	if handler == nil {
		return nil
	}
	return handler.Close()
}
