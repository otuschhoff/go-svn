package repos

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/otuschhoff/go-svn/svn"
)

// libsvn_repos/reporter.c (1.15.0): svn_repos_begin_report3 uses a
// 1,000,000-byte svn_spillbuf. Keep the prefix in memory and spill the tail.
type reportStream struct {
	memory    bytes.Buffer
	file      *os.File
	writer    *bufio.Writer
	reader    *bufio.Reader
	remaining int64
	maxField  uint64
	lookahead *pathInfo
}

func (s *reportStream) Write(p []byte) (int, error) {
	if s.file == nil {
		if len(p) <= 1_000_000-s.memory.Len() {
			n, _ := s.memory.Write(p) // bytes.Buffer.Write always returns a nil error.
			return n, nil
		}
		f, err := os.CreateTemp("", "svn-report-*")
		if err != nil {
			return 0, fmt.Errorf("create report spill file: %w", err)
		}
		s.file = f
	}
	n, err := s.file.Write(p)
	if err != nil {
		return n, fmt.Errorf("write report spill file: %w", err)
	}
	return n, nil
}

func (s *reportStream) close() error {
	f := s.file
	*s = reportStream{}
	if f == nil {
		return nil
	}
	return errors.Join(f.Close(), os.Remove(f.Name()))
}

// reporter.c: write_path_info. This private stream uses binary varints
// instead of decimal lengths and markers; strings are still length-prefixed.
func (s *reportStream) append(p pathInfo) error {
	if s.writer == nil {
		s.writer = bufio.NewWriter(s)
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
	s.reader = bufio.NewReader(r)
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
		data := make([]byte, n)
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
