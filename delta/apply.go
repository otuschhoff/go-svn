package delta

import (
	"bytes"
	"crypto/md5"
	"errors"
	"fmt"
	"io"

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
func (handler WindowHandlerFunc) Window(window *Window) error { return handler(window) }

// Close signals the end of the delta by passing nil to the function.
func (handler WindowHandlerFunc) Close() error { return handler(nil) }

// Apply streams reconstructed target data to target and returns its MD5.
func Apply(source io.ReadSeeker, target io.Writer, windows WindowReader, expectedMD5 *svn.Checksum) (svn.Checksum, error) {
	if windows == nil {
		return svn.Checksum{}, svn.NewError(svn.ErrIncorrectParams, "nil window reader")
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

	for {
		window, err := windows.NextWindow()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return svn.Checksum{}, err
		}
		targetView, err := reconstructWindow(source, sourceBuf[:], targetBuf[:0], window)
		if err != nil {
			return svn.Checksum{}, err
		}
		if _, err := target.Write(targetView); err != nil {
			return svn.Checksum{}, fmt.Errorf("write target view: %w", err)
		}
		_, _ = digest.Write(targetView)
	}

	actual := svn.Checksum{Kind: svn.ChecksumMD5, Digest: digest.Sum(nil)}
	if expectedMD5 != nil && !actual.Equal(*expectedMD5) {
		return actual, svn.NewError(svn.ErrChecksumMismatch, fmt.Sprintf("expected %s, got %s", expectedMD5.Hex(), actual.Hex()))
	}
	return actual, nil
}

func reconstructWindow(source io.ReadSeeker, sourceBuf, target []byte, window *Window) ([]byte, error) {
	sourceView, err := readSourceView(source, sourceBuf, window)
	if err != nil {
		return nil, err
	}
	return applyWindowInto(target, sourceView, *window)
}

func readSourceView(source io.ReadSeeker, buffer []byte, window *Window) ([]byte, error) {
	if window == nil {
		return nil, svn.NewError(svn.ErrSvndiffCorruptWindow, "nil window before end of stream")
	}
	if window.SourceOffset < 0 || window.SourceLength < 0 || window.TargetLength < 0 {
		return nil, invalidOps("negative window offset or length")
	}
	if window.SourceLength > MaxWindowSize || window.TargetLength > MaxWindowSize {
		return nil, svn.NewError(svn.ErrSvndiffCorruptWindow, fmt.Sprintf("window view exceeds maximum size %d", MaxWindowSize))
	}
	if cap(buffer) < window.SourceLength {
		buffer = make([]byte, window.SourceLength)
	} else {
		buffer = buffer[:window.SourceLength]
	}
	if len(buffer) == 0 {
		return buffer, nil
	}
	if _, err := source.Seek(window.SourceOffset, io.SeekStart); err != nil {
		return nil, fmt.Errorf("seek source view: %w", err)
	}
	if _, err := io.ReadFull(source, buffer); err != nil {
		return nil, fmt.Errorf("read source view: %w", err)
	}
	return buffer, nil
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
	if reader.index == len(reader.windows) {
		return nil, io.EOF
	}
	window := &reader.windows[reader.index]
	reader.index++
	return window, nil
}
