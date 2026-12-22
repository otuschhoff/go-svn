package svnproto

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
)

func TestCommandsTruncatedInput(t *testing.T) {
	c := connection{reader: rasvn.NewReader(strings.NewReader("( get-latest-rev ( "))}
	err := c.commands(t.Context())
	if !errors.Is(err, svn.ErrRASvnMalformedData) || !errors.Is(err, io.EOF) || err.Error() != "ra_svn: unterminated list: EOF" {
		t.Fatalf("truncated command: %v", err)
	}
}

func TestRequestLimitExceeded(t *testing.T) {
	if !requestLimitExceeded(errors.Join(svn.ErrRASvnRequestSize)) {
		t.Fatal("missed wrapped reader limit")
	}
	if requestLimitExceeded(svn.NewError(svn.ErrRASvnRequestSize, "peer failure")) {
		t.Fatal("peer status treated as a local reader limit")
	}
}

func TestRequestSizeDisconnect(t *testing.T) {
	for _, cmd := range []string{"", "( replay ( 42 0 true ) ) ", "( update ( ( ) 0: true ) ) ( set-path ( 0: 0 true ) ) ( finish-report ( ) ) "} {
		s := newServer(t)
		s.MaxRequestSize = 64
		var out bytes.Buffer
		input := hello + "( ANONYMOUS ( ) ) " + cmd + strings.Repeat(" ", 64) + "( get-latest-rev ( ) ) "
		err := s.ServeConn(t.Context(), struct {
			io.Reader
			io.Writer
		}{strings.NewReader(input), &out}, "")
		if !errors.Is(err, svn.ErrRASvnRequestSize) || strings.Contains(out.String(), "failure") {
			t.Errorf("%q: %v: %s", cmd, err, &out)
		}
	}
}
