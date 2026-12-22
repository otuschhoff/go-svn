// Command tar-repo writes a reproducible gzip-compressed tarball of a repository.
package main

import (
	"archive/tar"
	"compress/gzip"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/internal/errctx"
)

func normalizedTime() time.Time { return time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC) }

func main() {
	var source string
	var output string
	flag.StringVar(&source, "source", "", "repository directory to archive")
	flag.StringVar(&output, "output", "", "output .tar.gz path")
	flag.Parse()
	if source == "" || output == "" {
		fatalf("-source and -output are required")
	}
	if err := writeArchive(source, output); err != nil {
		fatalf("write archive: %v", err)
	}
}

func writeArchive(source, output string) error {
	source, err := filepath.Abs(source)
	if err != nil {
		return errctx.Wrap("resolve repository path", err)
	}
	temporary, err := os.CreateTemp(filepath.Dir(output), ".archive-*.tmp")
	if err != nil {
		return errctx.Wrap("create temporary archive", err)
	}
	temporaryPath := temporary.Name()
	defer func() { _ = os.Remove(temporaryPath) }()

	gzipWriter, err := gzip.NewWriterLevel(temporary, gzip.BestCompression)
	if err != nil {
		_ = temporary.Close()
		return errctx.Wrap("initialize gzip writer", err)
	}
	gzipWriter.ModTime = time.Unix(0, 0)
	gzipWriter.OS = 255
	tarWriter := tar.NewWriter(gzipWriter)

	base := filepath.Dir(source)
	modTime := normalizedTime()
	walkErr := filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		return writeArchiveEntry(tarWriter, base, modTime, path, entry)
	})
	if walkErr != nil {
		_ = tarWriter.Close()
		_ = gzipWriter.Close()
		_ = temporary.Close()
		return errctx.Wrap("walk repository", walkErr)
	}
	if err := tarWriter.Close(); err != nil {
		_ = gzipWriter.Close()
		_ = temporary.Close()
		return errctx.Wrap("finish tar archive", err)
	}
	if err := gzipWriter.Close(); err != nil {
		_ = temporary.Close()
		return errctx.Wrap("finish gzip stream", err)
	}
	if err := temporary.Close(); err != nil {
		return errctx.Wrap("close temporary archive", err)
	}
	return errctx.Wrap("publish archive", os.Rename(temporaryPath, output))
}

func writeArchiveEntry(tarWriter *tar.Writer, base string, modTime time.Time, path string, entry fs.DirEntry) error {
	info, err := entry.Info()
	if err != nil {
		return errctx.Wrap("read entry metadata", err)
	}
	link := ""
	if info.Mode()&os.ModeSymlink != 0 {
		link, err = os.Readlink(path)
		if err != nil {
			return errctx.Wrap("read symlink target", err)
		}
	}
	header, err := tar.FileInfoHeader(info, link)
	if err != nil {
		return errctx.Wrap("create tar header", err)
	}
	relative, err := filepath.Rel(base, path)
	if err != nil {
		return errctx.Wrap("compute archive path", err)
	}
	header.Name = filepath.ToSlash(relative)
	if entry.IsDir() && !strings.HasSuffix(header.Name, "/") {
		header.Name += "/"
	}
	header.Uid = 0
	header.Gid = 0
	header.Uname = ""
	header.Gname = ""
	header.ModTime = modTime
	header.AccessTime = time.Time{}
	header.ChangeTime = time.Time{}
	header.PAXRecords = nil
	header.Format = tar.FormatPAX
	if writeErr := tarWriter.WriteHeader(header); writeErr != nil {
		return errctx.Wrap("write tar header", writeErr)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	file, err := os.Open(path) //nolint:gosec // WalkDir selected this regular file under the operator-specified repository.
	if err != nil {
		return errctx.Wrap("open repository file", err)
	}
	_, copyErr := io.Copy(tarWriter, file)
	closeErr := file.Close()
	if copyErr != nil {
		return errctx.Wrap("copy repository file", copyErr)
	}
	return errctx.Wrap("close repository file", closeErr)
}

func fatalf(format string, values ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", values...)
	os.Exit(1)
}
