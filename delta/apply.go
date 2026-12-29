package delta

import (
	"bytes"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/otuschhoff/go-svn/svn"
)

// WindowReader streams windows. It returns io.EOF after the final window.
type WindowReader interface {
	NextWindow() (*Window, error)
}

// WindowHandler consumes a text delta and is closed at the end of the stream.
type WindowHandler interface {
	Window(*Window) error
	Close() error
}

// WindowHandlerFunc adapts a function to a WindowHandler.
type WindowHandlerFunc func(*Window) error

// Window passes a delta window to the function.
func (handler WindowHandlerFunc) Window(window *Window) error {
	if handler == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil delta window handler")
	}
	return handler(window)
}

// Close signals the end of the delta by passing nil to the function.
func (handler WindowHandlerFunc) Close() error {
	if handler == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil delta window handler")
	}
	return handler(nil)
}

func isNilWindowHandler(handler WindowHandler) bool {
	if handler == nil {
		return true
	}
	fn, ok := handler.(WindowHandlerFunc)
	return ok && fn == nil
}

// Apply streams reconstructed target data to target and returns its MD5.
func Apply(source io.ReadSeeker, target io.Writer, windows WindowReader, expectedMD5 *svn.Checksum) (svn.Checksum, error) {
	if windows == nil {
		return svn.Checksum{}, svn.NewError(svn.ErrIncorrectParams, "nil window reader")
	}
	if expectedMD5 != nil && expectedMD5.Kind != svn.ChecksumMD5 {
		return svn.Checksum{}, svn.NewError(svn.ErrBadChecksumKind, expectedMD5.Kind.String())
	}
	if source == nil {
		source = bytes.NewReader(nil)
	}
	if target == nil {
		target = io.Discard
	}
	digest := md5.New()
	sourceBuf := acquireWindowBuffer()
	defer windowBuffers.Put(sourceBuf)
	targetBuf := acquireWindowBuffer()
	defer windowBuffers.Put(targetBuf)

	srcState := sourceViewState{buf: sourceBuf[:]}
	for {
		window, err := windows.NextWindow()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return svn.Checksum{}, err
		}
		sourceView, err := srcState.readView(source, window)
		if err != nil {
			return svn.Checksum{}, err
		}
		targetView, err := ApplyWindowInto(targetBuf[:0], sourceView, *window)
		if err != nil {
			return svn.Checksum{}, err
		}
		if _, err := target.Write(targetView); err != nil {
			return svn.Checksum{}, fmt.Errorf("write target view: %w", err)
		}
		_, _ = digest.Write(targetView)
	}

	var sumBuf [md5.Size]byte
	actual := svn.Checksum{Kind: svn.ChecksumMD5, Digest: digest.Sum(sumBuf[:0])}
	if expectedMD5 != nil && !actual.Equal(*expectedMD5) {
		return actual, svn.NewError(svn.ErrChecksumMismatch, fmt.Sprintf("expected %s, got %s", expectedMD5.Hex(), actual.Hex()))
	}
	return actual, nil
}

type sourceViewState struct {
	buf    []byte
	offset int64
	length int
	cursor int64
	seeked bool
}

func validateApplyWindowBounds(window *Window) error {
	if window == nil {
		return svn.NewError(svn.ErrSvndiffCorruptWindow, "nil window before end of stream")
	}
	if window.SourceOffset < 0 || window.SourceLength < 0 || window.TargetLength < 0 {
		return svn.NewError(svn.ErrSvndiffInvalidOps, "negative window offset or length")
	}
	if window.SourceLength > MaxWindowSize || window.TargetLength > MaxWindowSize {
		return svn.NewError(svn.ErrSvndiffCorruptWindow, fmt.Sprintf("window view exceeds maximum size %d", MaxWindowSize))
	}
	if window.SourceOffset > math.MaxInt64-int64(window.SourceLength) {
		return svn.NewError(svn.ErrSvndiffInvalidOps, "source view offset and length overflow int64")
	}
	return nil
}

func (s *sourceViewState) readView(source io.ReadSeeker, window *Window) ([]byte, error) {
	if err := validateApplyWindowBounds(window); err != nil {
		return nil, err
	}
	if window.SourceLength == 0 {
		return s.buf[:0], nil
	}

	// Apache Subversion 1.15.0 subversion/libsvn_delta/text_delta.c:650-686:
	// non-empty source views must advance monotonically in both start and end
	// offset, and overlapping prefixes already buffered in s.buf are reused
	// in place without re-seeking or re-reading from source.
	lastEnd := s.offset + int64(s.length)
	if s.length > 0 && (window.SourceOffset < s.offset || window.SourceOffset+int64(window.SourceLength) < lastEnd) {
		return nil, svn.NewError(
			svn.ErrSvndiffBackwardView,
			fmt.Sprintf(
				"source view [%d,%d) slides backward from [%d,%d)",
				window.SourceOffset,
				window.SourceOffset+int64(window.SourceLength),
				s.offset,
				lastEnd,
			),
		)
	}

	keep, err := s.prepareViewPrefix(source, window.SourceOffset, lastEnd)
	if err != nil {
		return nil, err
	}
	view := s.buf[:window.SourceLength]
	if keep < window.SourceLength {
		n, readErr := io.ReadFull(source, view[keep:])
		s.cursor += int64(n)
		if readErr != nil {
			if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
				return nil, svn.Wrap(svn.ErrIncompleteData, "delta source ended unexpectedly", io.ErrUnexpectedEOF)
			}
			return nil, fmt.Errorf("read source view: %w", readErr)
		}
	}
	s.offset = window.SourceOffset
	s.length = window.SourceLength
	return view, nil
}

func (s *sourceViewState) prepareViewPrefix(source io.ReadSeeker, wantOffset, lastEnd int64) (int, error) {
	if s.length > 0 && wantOffset < lastEnd {
		shift := int(wantOffset - s.offset)
		keep := s.length - shift
		if shift > 0 {
			copy(s.buf[:keep], s.buf[shift:s.length])
		}
		return keep, nil
	}
	if !s.seeked || s.cursor != wantOffset {
		if _, err := source.Seek(wantOffset, io.SeekStart); err != nil {
			return 0, fmt.Errorf("seek source view: %w", err)
		}
		s.seeked = true
		s.cursor = wantOffset
	}
	return 0, nil
}

type sliceWindowReader struct {
	windows []Window
	index   int
}

// Windows returns a WindowReader over a slice.
func Windows(windows ...Window) WindowReader {
	return &sliceWindowReader{windows: windows}
}

func (reader *sliceWindowReader) NextWindow() (*Window, error) {
	if reader == nil || reader.index >= len(reader.windows) {
		return nil, io.EOF
	}
	window := &reader.windows[reader.index]
	reader.index++
	return window, nil
}
