package delta

import (
	"bytes"
	"crypto/md5"
	"errors"
	"fmt"
	"hash"
	"io"
	"sync"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
)

// TxDeltaStream generates windows that transform a source stream into a target stream.
type TxDeltaStream struct {
	source       io.Reader
	target       io.Reader
	digest       hash.Hash
	sourceOffset int64
	done         bool
	checksum     *svn.Checksum
}

// NewTxDeltaStream reads source and target on demand, treating nil readers as empty.
func NewTxDeltaStream(source, target io.Reader) WindowReader {
	return newTxDeltaStream(source, target)
}

func newTxDeltaStream(source, target io.Reader) *TxDeltaStream {
	if source == nil {
		source = bytes.NewReader(nil)
	}
	if target == nil {
		target = bytes.NewReader(nil)
	}
	return &TxDeltaStream{source: source, target: target, digest: md5.New()}
}

func acquireWindowBuffer() *[MaxWindowSize]byte {
	if buf, ok := windowBuffers.Get().(*[MaxWindowSize]byte); ok {
		return buf
	}
	return new([MaxWindowSize]byte)
}

// NextWindow returns the next delta window or io.EOF when the target is exhausted.
func (stream *TxDeltaStream) NextWindow() (*Window, error) {
	if stream.done {
		return nil, io.EOF
	}
	// buildWindow copies literals; neither scratch buffer escapes into the window.
	targetBuf := acquireWindowBuffer()
	defer windowBuffers.Put(targetBuf)
	target, targetErr := readWindowChunk(stream.target, targetBuf[:])
	if targetErr != nil && !errors.Is(targetErr, io.EOF) {
		return nil, fmt.Errorf("read delta target: %w", targetErr)
	}
	if len(target) == 0 {
		stream.done = true
		digest := append([]byte(nil), stream.digest.Sum(nil)...)
		stream.checksum = &svn.Checksum{Kind: svn.ChecksumMD5, Digest: digest}
		return nil, io.EOF
	}
	sourceBuf := acquireWindowBuffer()
	defer windowBuffers.Put(sourceBuf)
	source, sourceErr := readWindowChunk(stream.source, sourceBuf[:])
	if sourceErr != nil && !errors.Is(sourceErr, io.EOF) {
		return nil, fmt.Errorf("read delta source: %w", sourceErr)
	}
	_, _ = stream.digest.Write(target)
	window := buildWindow(source, target, stream.sourceOffset)
	stream.sourceOffset += int64(len(source))
	return &window, nil
}

// MD5 returns a copy of the target checksum, or nil until NextWindow returns io.EOF.
func (stream *TxDeltaStream) MD5() *svn.Checksum {
	if stream.checksum == nil {
		return nil
	}
	checksum := *stream.checksum
	checksum.Digest = append([]byte(nil), checksum.Digest...)
	return &checksum
}

// SendStream delivers the delta between source and target to handler.
// It closes handler after the last window and returns the target checksum.
func SendStream(source, target io.Reader, handler WindowHandler) (svn.Checksum, error) {
	stream := newTxDeltaStream(source, target)
	for {
		window, err := stream.NextWindow()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return svn.Checksum{}, err
		}
		if err := handler.Window(window); err != nil {
			return svn.Checksum{}, err //nolint:wrapcheck // Propagate the window callback sentinel unchanged.
		}
	}
	if err := handler.Close(); err != nil {
		return svn.Checksum{}, err //nolint:wrapcheck // Close delivers the final nil window to WindowHandlerFunc.
	}
	return *stream.MD5(), nil
}

// SendString sends the delta between two strings and returns the target checksum.
func SendString(source, target string, handler WindowHandler) (svn.Checksum, error) {
	return SendStream(bytes.NewBufferString(source), bytes.NewBufferString(target), handler)
}

// SendContents sends contents as a delta against an empty source.
func SendContents(contents []byte, handler WindowHandler) (svn.Checksum, error) {
	return SendStream(nil, bytes.NewReader(contents), handler)
}

//nolint:gochecknoglobals // share scratch buffers across streams without retaining two full windows per reader
var windowBuffers = sync.Pool{New: func() any { return new([MaxWindowSize]byte) }}

func readWindowChunk(reader io.Reader, buffer []byte) ([]byte, error) {
	// ReadFull would turn a clean short final window into ErrUnexpectedEOF,
	// indistinguishable from a truncated input reported by the reader itself.
	count := 0
	for count < len(buffer) {
		n, err := reader.Read(buffer[count:])
		count += n
		if err != nil {
			return buffer[:count], errctx.Wrap("read window chunk", err)
		}
	}
	return buffer, nil
}
