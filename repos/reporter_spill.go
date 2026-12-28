package repos

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/otuschhoff/go-svn/svn"
)

// libsvn_repos/reporter.c (1.15.0): svn_repos_begin_report3 uses a
// 1,000,000-byte svn_spillbuf. Keep the prefix in memory and spill the tail.
const (
	reportSpillLimit = 1_000_000
	// maxReportSpillBytes caps total report stream bytes (memory + spill file)
	// so a misbehaving client cannot exhaust server temporary storage.
	maxReportSpillBytes int64 = 256 << 20
	reportSpillPattern        = "svn-report-*"
	inlineScratchBytes        = 256
)

//nolint:gochecknoglobals // immutable zero-length io.Reader used to detach pooled bufio.Reader references
var emptyReportReader = bytes.NewReader(nil)

//nolint:gochecknoglobals // process-wide sync.Pool reusing 4 KiB report stream writers across reports
var reportWriterPool = sync.Pool{
	New: func() any { return bufio.NewWriter(io.Discard) },
}

//nolint:gochecknoglobals // process-wide sync.Pool reusing 4 KiB report stream readers across reports
var reportReaderPool = sync.Pool{
	New: func() any { return bufio.NewReader(emptyReportReader) },
}

type reportStream struct {
	memory        bytes.Buffer
	file          *os.File
	writer        *bufio.Writer
	reader        *bufio.Reader
	scratch       []byte
	inlineScratch [inlineScratchBytes]byte
	written       int64
	maxBytes      int64 // zero defaults to maxReportSpillBytes; tests may override
	remaining     int64
	maxField      uint64
	lookahead     *pathInfo
}

func (s *reportStream) Write(p []byte) (int, error) {
	limit := s.maxBytes
	if limit <= 0 {
		limit = maxReportSpillBytes
	}
	if int64(len(p)) > limit-s.written {
		return 0, svn.NewError(svn.ErrReposBadRevisionReport, "revision report exceeds maximum size")
	}
	if s.file == nil {
		if len(p) <= reportSpillLimit-s.memory.Len() {
			n, _ := s.memory.Write(p) // bytes.Buffer.Write always returns a nil error.
			s.written += int64(n)
			return n, nil
		}
		f, err := os.CreateTemp("", reportSpillPattern)
		if err != nil {
			return 0, fmt.Errorf("create report spill file: %w", err)
		}
		s.file = f
	}
	n, err := s.file.Write(p)
	s.written += int64(n)
	if err != nil {
		return n, fmt.Errorf("write report spill file: %w", err)
	}
	return n, nil
}

func (s *reportStream) close() error {
	f := s.file
	bw := s.writer
	br := s.reader
	*s = reportStream{}
	if bw != nil {
		bw.Reset(io.Discard)
		reportWriterPool.Put(bw)
	}
	if br != nil {
		br.Reset(emptyReportReader)
		reportReaderPool.Put(br)
	}
	if f == nil {
		return nil
	}
	closeErr := f.Close()
	removeErr := os.Remove(f.Name())
	if errors.Is(removeErr, os.ErrNotExist) {
		removeErr = nil
	}
	return errors.Join(closeErr, removeErr)
}

// reporter.c: write_path_info. This private stream uses binary varints
// instead of decimal lengths and markers; strings are still length-prefixed.
func (s *reportStream) append(p pathInfo) error {
	if s.writer == nil {
		if bw, ok := reportWriterPool.Get().(*bufio.Writer); ok && bw != nil {
			bw.Reset(s)
			s.writer = bw
		} else {
			s.writer = bufio.NewWriter(s)
		}
	}
	w := s.writer
	header := binary.AppendVarint(w.AvailableBuffer(), int64(p.rev))
	header = append(header, byte(p.depth), 0) //nolint:gosec // G115: preserve the signed depth byte, including DepthExclude (-1).
	if p.empty {
		header[len(header)-1] = 1
	}
	if _, err := w.Write(header); err != nil {
		return err
	}
	for _, value := range [...]string{p.name, p.link, p.token} {
		s.maxField = max(s.maxField, uint64(len(value)))
		if _, err := w.Write(binary.AppendUvarint(w.AvailableBuffer(), uint64(len(value)))); err != nil {
			return err
		}
		if _, err := w.WriteString(value); err != nil {
			return err
		}
	}
	s.remaining++
	return nil
}

func (s *reportStream) rewind() error {
	if s.writer == nil {
		return nil
	}
	if err := s.writer.Flush(); err != nil {
		return err
	}
	var r io.Reader = &s.memory
	if s.file != nil {
		if _, err := s.file.Seek(0, io.SeekStart); err != nil {
			return fmt.Errorf("rewind report spill file: %w", err)
		}
		r = io.MultiReader(r, s.file)
	}
	if br, ok := reportReaderPool.Get().(*bufio.Reader); ok && br != nil {
		br.Reset(r)
		s.reader = br
	} else {
		s.reader = bufio.NewReader(r)
	}
	return s.advance()
}

// reporter.c: read_path_info, fetch_path_info. Count records so even a
// truncation exactly between records fails rather than shortening the report.
func (s *reportStream) advance() error {
	if s.remaining == 0 {
		s.lookahead = nil
		return nil
	}
	r := s.reader
	rev, err := binary.ReadVarint(r)
	if err != nil {
		return reportVarintError("revision", err)
	}
	depth, err := r.ReadByte()
	if err != nil {
		return err
	}
	empty, err := r.ReadByte()
	if err != nil {
		return err
	}
	p := &pathInfo{rev: svn.Revnum(rev), depth: svn.Depth(depth), empty: empty != 0} //nolint:gosec // G115: restore the signed depth byte written by append.
	for _, field := range [...]*string{&p.name, &p.link, &p.token} {
		n, err := binary.ReadUvarint(r)
		if err != nil {
			return reportVarintError("field length", err)
		}
		if n == 0 {
			continue
		}
		if n > s.maxField {
			return svn.ErrReposBadRevisionReport
		}
		size := int(n) //nolint:gosec // G115: bounded by s.maxField, which tracks Go string lengths written to this stream.
		var data []byte
		if size <= len(s.inlineScratch) {
			data = s.inlineScratch[:size]
		} else {
			if cap(s.scratch) < size {
				s.scratch = make([]byte, size)
			}
			data = s.scratch[:size]
		}
		if _, err := io.ReadFull(r, data); err != nil {
			return err
		}
		*field = string(data)
	}
	s.lookahead = p
	s.remaining--
	return nil
}

func reportVarintError(field string, err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return err
	}
	return fmt.Errorf("read report %s: %w", field, err)
}
