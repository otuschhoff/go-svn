package radav

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"io"

	"github.com/otuschhoff/go-svn/svn"
)

// GetFile streams a file to output, optionally fetching its properties first.
func (session *Session) GetFile(ctx context.Context, name string, revision svn.Revnum, output io.Writer, wantProps bool) (svn.Revnum, svn.Props, error) {
	var err error
	ctx, err = session.prepareNetwork(ctx)
	if err != nil {
		return svn.InvalidRevnum, nil, err
	}
	resource, resolved, err := session.revisionURL(ctx, revision, name)
	if err != nil {
		return svn.InvalidRevnum, nil, err
	}
	var props svn.Props
	if wantProps {
		props, err = session.fileProperties(ctx, resource)
		if err != nil {
			return svn.InvalidRevnum, nil, err
		}
	}
	if output == nil && wantProps {
		return resolved, props, nil
	}
	response, err := session.transport.request(ctx, "GET", resource, nil, nil)
	if err != nil {
		return svn.InvalidRevnum, nil, err
	}
	defer drainAndClose(response)
	if !isHTTPSuccess(response.StatusCode) {
		return svn.InvalidRevnum, nil, responseError(response)
	}
	if output == nil {
		output = io.Discard
	}
	expected := response.Header.Get("Content-MD5")
	if expected == "" {
		if _, err := io.Copy(output, response.Body); err != nil {
			return svn.InvalidRevnum, nil, err
		}
		return resolved, props, nil
	}
	digest := md5.New()
	if _, err := io.Copy(io.MultiWriter(output, digest), response.Body); err != nil {
		return svn.InvalidRevnum, nil, err
	}
	if !matchesContentMD5(expected, digest.Sum(nil)) {
		return svn.InvalidRevnum, nil, svn.NewError(svn.ErrChecksumMismatch, "GET "+name)
	}
	return resolved, props, nil
}

func (session *Session) fileProperties(ctx context.Context, resource string) (svn.Props, error) {
	responses, err := session.propfind(ctx, resource, "0")
	if err != nil {
		return nil, err
	}
	if len(responses) != 1 {
		return nil, malformed("file PROPFIND returned %d responses", len(responses))
	}
	return versionedProps(successfulProperties(responses[0]))
}

func matchesContentMD5(expected string, digest []byte) bool {
	decoded, err := base64.StdEncoding.DecodeString(expected)
	if err != nil {
		decoded, err = hex.DecodeString(expected)
	}
	return err == nil && bytes.Equal(decoded, digest)
}
