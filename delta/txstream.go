package delta

import (
	"bytes"
	"crypto/md5"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"
	"sync"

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
	if buf, ok := windowBuffers.Get().(*[MaxWindowSize]byte); ok && buf != nil {
		return buf
	}
	return new([MaxWindowSize]byte)
}

// NextWindow returns the next delta window or io.EOF when the target is exhausted.
func (stream *TxDeltaStream) NextWindow() (*Window, error) {
	if stream == nil || stream.digest == nil {
		return nil, svn.NewError(svn.ErrIncorrectParams, "nil delta stream")
	}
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
		var sumBuf [md5.Size]byte
		stream.checksum = &svn.Checksum{Kind: svn.ChecksumMD5, Digest: stream.digest.Sum(sumBuf[:0])}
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
	if stream == nil || stream.checksum == nil {
		return nil
	}
	checksum := *stream.checksum
	checksum.Digest = bytes.Clone(checksum.Digest)
	return &checksum
}

// SendStream delivers the delta between source and target to handler.
// It closes handler after the last window and returns the target checksum.
func SendStream(source, target io.Reader, handler WindowHandler) (svn.Checksum, error) {
	if isNilWindowHandler(handler) {
		return svn.Checksum{}, svn.NewError(svn.ErrIncorrectParams, "nil delta window handler")
	}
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
			return svn.Checksum{}, err
		}
	}
	if err := handler.Close(); err != nil {
		return svn.Checksum{}, err
	}
	return svn.Checksum{Kind: svn.ChecksumMD5, Digest: bytes.Clone(stream.checksum.Digest)}, nil
}

// SendString sends the delta between two strings without copying them to
// intermediate byte buffers and returns the target checksum.
func SendString(source, target string, handler WindowHandler) (svn.Checksum, error) {
	return SendStream(strings.NewReader(source), strings.NewReader(target), handler)
}

// SendContents sends contents as MaxWindowSize literal windows against an empty
// source (matching Apache Subversion 1.15.0 libsvn_delta/text_delta.c:845
// svn_txdelta_send_contents) without double-buffering through TxDeltaStream.
func SendContents(contents []byte, handler WindowHandler) (svn.Checksum, error) {
	if isNilWindowHandler(handler) {
		return svn.Checksum{}, svn.NewError(svn.ErrIncorrectParams, "nil delta window handler")
	}
	sum := svn.Sum(svn.ChecksumMD5, contents)
	for rest := contents; len(rest) > 0; {
		chunkLen := min(len(rest), MaxWindowSize)
		chunk := bytes.Clone(rest[:chunkLen])
		rest = rest[chunkLen:]
		window := Window{
			TargetLength: chunkLen,
			Ops:          []Op{{Kind: OpNew, Offset: 0, Length: chunkLen}},
			NewData:      chunk,
		}
		if err := handler.Window(&window); err != nil {
			return svn.Checksum{}, err
		}
	}
	if err := handler.Close(); err != nil {
		return svn.Checksum{}, err
	}
	return sum, nil
}

//nolint:gochecknoglobals // share scratch buffers across streams without retaining two full windows per reader
var windowBuffers = sync.Pool{New: func() any { return new([MaxWindowSize]byte) }}

// maxConsecutiveEmptyReads matches bufio's no-progress threshold so a broken
// io.Reader returning (0, nil) cannot spin forever.
const maxConsecutiveEmptyReads = 100

func readWindowChunk(reader io.Reader, buffer []byte) ([]byte, error) {
	// ReadFull would turn a clean short final window into ErrUnexpectedEOF,
	// indistinguishable from a truncated input reported by the reader itself.
	count := 0
	emptyReads := 0
	for count < len(buffer) {
		n, err := reader.Read(buffer[count:])
		count += n
		if err != nil {
			return buffer[:count], err
		}
		if n == 0 {
			emptyReads++
			if emptyReads >= maxConsecutiveEmptyReads {
				return buffer[:count], io.ErrNoProgress
			}
			continue
		}
		emptyReads = 0
	}
	return buffer, nil
}
