package wc

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

var errTextbaseTranslatePanic = errors.New("wc: textbase translate panic")

// OpenTextBase opens the pristine contents of a file or symlink.
// The caller must close the returned reader.
func (database *Database) OpenTextBase(ctx context.Context, targetPath string) (io.ReadCloser, error) {
	info, err := database.Info(ctx, targetPath)
	if err != nil {
		return nil, err
	}
	return database.openTextBaseForInfo(ctx, targetPath, info)
}

func (database *Database) openTextBaseForInfo(ctx context.Context, targetPath string, info *Info) (io.ReadCloser, error) {
	if info.Kind != svn.NodeFile && info.Kind != svn.NodeSymlink {
		return nil, svn.NewError(svn.ErrWCNotFile, targetPath)
	}
	if info.Checksum == nil {
		return nil, svn.NewError(svn.ErrWCPathNotFound, targetPath+" has no pristine text")
	}
	return database.OpenPristine(ctx, *info.Checksum)
}

// OpenTranslatedTextBase applies base properties to present pristine text in working form.
// The caller must close the returned reader.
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
			return nil, readErr
		}
		target, decodeErr := props.DecodeSpecial(data)
		if decodeErr != nil {
			return nil, decodeErr
		}
		return io.NopCloser(strings.NewReader(target)), nil
	}
	reader, writer := io.Pipe()
	go func() {
		var translateErr error
		defer func() {
			_ = base.Close()
			if recover() != nil {
				translateErr = errTextbaseTranslatePanic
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
