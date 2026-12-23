// Command tar-repo archives a repository directory with fixed owners and timestamps.
package main

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const normalizedTime = 1577836800 // 2020-01-01T00:00:00Z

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
		return fmt.Errorf("resolve source: %w", err)
	}
	temporary, err := os.CreateTemp(filepath.Dir(output), ".archive-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary archive: %w", err)
	}
	defer func() { _ = os.Remove(temporary.Name()) }()
	if err = errors.Join(compressTree(temporary, source), temporary.Close()); err != nil {
		return err
	}
	if err = os.Rename(temporary.Name(), output); err != nil {
		return fmt.Errorf("install archive: %w", err)
	}
	return nil
}

func compressTree(output io.Writer, source string) error {
	gzipWriter, err := gzip.NewWriterLevel(output, gzip.BestCompression)
	if err != nil {
		return fmt.Errorf("create gzip writer: %w", err)
	}
	gzipWriter.ModTime = time.Unix(0, 0)
	gzipWriter.OS = 255
	tarWriter := tar.NewWriter(gzipWriter)

	err = filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		return archiveEntry(tarWriter, source, path, entry)
	})
	if err != nil {
		return fmt.Errorf("archive %s: %w", source, err)
	}
	if err = tarWriter.Close(); err != nil {
		return fmt.Errorf("finish tar stream: %w", err)
	}
	if err = gzipWriter.Close(); err != nil {
		return fmt.Errorf("finish gzip stream: %w", err)
	}
	return nil
}

func archiveEntry(tarWriter *tar.Writer, source, path string, entry fs.DirEntry) error {
	info, err := entry.Info()
	if err != nil {
		return fmt.Errorf("inspect entry: %w", err)
	}
	link := ""
	if info.Mode()&os.ModeSymlink != 0 {
		link, err = os.Readlink(path)
		if err != nil {
			return fmt.Errorf("read link: %w", err)
		}
	}
	header, err := tar.FileInfoHeader(info, link)
	if err != nil {
		return fmt.Errorf("describe %s: %w", path, err)
	}
	relative, err := filepath.Rel(filepath.Dir(source), path)
	if err != nil {
		return fmt.Errorf("name entry: %w", err)
	}
	header.Name = filepath.ToSlash(relative)
	if entry.IsDir() && !strings.HasSuffix(header.Name, "/") {
		header.Name += "/"
	}
	header.Uid = 0
	header.Gid = 0
	header.Uname = ""
	header.Gname = ""
	header.ModTime = time.Unix(normalizedTime, 0)
	header.AccessTime = time.Time{}
	header.ChangeTime = time.Time{}
	header.PAXRecords = nil
	header.Format = tar.FormatPAX
	if err = tarWriter.WriteHeader(header); err != nil {
		return fmt.Errorf("write header of %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	file, err := os.Open(path) //nolint:gosec // Archives the tree named on the command line.
	if err != nil {
		return fmt.Errorf("open entry: %w", err)
	}
	defer file.Close()
	_, err = io.Copy(tarWriter, file)
	return err
}

func fatalf(format string, values ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", values...)
	os.Exit(1)
}
