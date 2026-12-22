package wc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

// OpenTextBase opens the pristine contents of a file or symlink.
func (database *Database) OpenTextBase(ctx context.Context, targetPath string) (io.ReadCloser, error) {
	info, err := database.Info(ctx, targetPath)
	if err != nil {
		return nil, err
	}
	return database.openTextBaseForInfo(ctx, targetPath, info)
}

func (database *Database) openTextBaseForInfo(ctx context.Context, targetPath string, info *Info) (io.ReadCloser, error) {
	if info.Kind != svn.NodeFile && info.Kind != svn.NodeSymlink {
		return nil, fmt.Errorf("%w: %s", svn.ErrWCNotFile, targetPath)
	}
	if info.Checksum == nil {
		return nil, fmt.Errorf("%w: %s has no pristine text", svn.ErrWCPathNotFound, targetPath)
	}
	return database.OpenPristine(ctx, *info.Checksum)
}

// OpenTranslatedTextBase applies base properties to present pristine text in working form.
func (database *Database) OpenTranslatedTextBase(ctx context.Context, targetPath string) (io.ReadCloser, error) {
	info, err := database.Info(ctx, targetPath)
	if err != nil {
		return nil, err
	}
	base, err := database.openTextBaseForInfo(ctx, targetPath, info)
	if err != nil {
		return nil, err
	}
	if len(info.BaseProperties[props.Special]) != 0 {
		data, readErr := io.ReadAll(base)
		_ = base.Close()
		if readErr != nil {
			return nil, errctx.Wrap("read special file text base", readErr)
		}
		target, decodeErr := props.DecodeSpecial(data)
		if decodeErr != nil {
			return nil, errctx.Wrap("decode special file text base", decodeErr)
		}
		return io.NopCloser(strings.NewReader(target)), nil
	}
	reader, writer := io.Pipe()
	go func() {
		var translateErr error
		defer func() {
			_ = base.Close()
			if recover() != nil {
				translateErr = errors.New("wc: textbase translate panic")
			}
			_ = writer.CloseWithError(translateErr)
		}()
		keywords := props.ParseKeywords(string(info.BaseProperties[props.Keywords]), props.KeywordContext{
			Author: info.ChangedAuthor, Basename: filepath.Base(info.Path), Date: info.ChangedDate,
			Path: info.RepositoryPath, Revision: info.ChangedRevision, RootURL: info.RepositoryRoot, URL: info.URL,
		})
		translateErr = props.Translate(base, writer, string(info.BaseProperties[props.EOLStyle]), keywords, true, true)
	}()
	return reader, nil
}
