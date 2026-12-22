package radav

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"

	"github.com/otuschhoff/go-svn/svn"
)

// GetFile streams a file to output, optionally fetching its properties first.
func (session *Session) GetFile(ctx context.Context, name string, revision svn.Revnum, output io.Writer, wantProps bool) (svn.Revnum, svn.Props, error) {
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
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return svn.InvalidRevnum, nil, responseError(response)
	}
	if output == nil {
		output = io.Discard
	}
	digest := md5.New()
	if _, err := io.Copy(io.MultiWriter(output, digest), response.Body); err != nil {
		return svn.InvalidRevnum, nil, err //nolint:wrapcheck // Preserve errors returned by the caller's output writer.
	}
	if expected := response.Header.Get("Content-MD5"); expected != "" && !matchesContentMD5(expected, digest.Sum(nil)) {
		return svn.InvalidRevnum, nil, fmt.Errorf("%w: GET %s", svn.ErrChecksumMismatch, name)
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
