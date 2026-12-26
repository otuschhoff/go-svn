package rasvn

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/url"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func TestEncoderAndProtocolErrorNilGuards(t *testing.T) {
	t.Parallel()
	var nilEnc *Encoder
	if err := nilEnc.Encode(Number(1)); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil.Encode = %v, want ErrIncorrectParams", err)
	}
	if err := nilEnc.Flush(); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil.Flush = %v, want ErrIncorrectParams", err)
	}
	if err := nilEnc.WriteTuple("n", uint64(1)); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil.WriteTuple = %v, want ErrIncorrectParams", err)
	}
	if err := (&Encoder{}).Encode(Number(1)); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("zero.Encode = %v, want ErrIncorrectParams", err)
	}
	var nilProtoErr *ProtocolError
	if msg := nilProtoErr.Error(); msg == "" {
		t.Fatal("(*ProtocolError)(nil).Error() returned empty string")
	}
	if !errors.Is(nilProtoErr, svn.ErrRASvnMalformedData) {
		t.Fatalf("(*ProtocolError)(nil).Unwrap() = %v, want ErrRASvnMalformedData", nilProtoErr.Unwrap())
	}
}

func TestDecodeFailureCapsChainDepth(t *testing.T) {
	t.Parallel()
	items := make([]Item, maxFailureChainDepth+25)
	for i := range items {
		items[i] = List(Number(uint64(svn.ErrFSGeneral)), String([]byte("e")), String(nil), Number(0))
	}
	err := decodeFailure(items)
	if err == nil {
		t.Fatal("decodeFailure returned nil")
	}
	depth := 0
	for cur := err; cur != nil; {
		depth++
		var se *svn.Error
		if !errors.As(cur, &se) {
			break
		}
		cur = se.Child
	}
	if depth != maxFailureChainDepth {
		t.Fatalf("failure chain depth = %d, want %d", depth, maxFailureChainDepth)
	}
}

func TestTunnelNilCallbackStreamAndCRLFEnvResolution(t *testing.T) {
	t.Parallel()
	u, err := url.Parse("svn+custom://example.com/repo")
	if err != nil {
		t.Fatal(err)
	}
	var nilCtx context.Context
	cb := &ra.Callbacks{
		Tunnel: func(context.Context, string, string, int, string) (io.ReadWriteCloser, error) {
			return nil, nil //nolint:nilnil // tests defensive guard against nil stream from custom callback
		},
	}
	if _, err = tunnelConnection(nilCtx, u, cb); !errors.Is(err, svn.ErrRACannotCreateTunnel) {
		t.Fatalf("nil tunnel stream = %v, want ErrRACannotCreateTunnel", err)
	}

	got, err := resolveTunnelCommand("$GOSVN_UNSET_TUNNEL_VAR_XYZ\r\n  ssh -q  ")
	if err != nil || got != "ssh -q" {
		t.Fatalf("resolveTunnelCommand(CRLF) = (%q, %v), want (\"ssh -q\", nil)", got, err)
	}
}

func TestConnectionCloseNilStreamAndEmptyListDecode(t *testing.T) {
	t.Parallel()
	conn := &connection{}
	if err := conn.Close(); err != nil {
		t.Fatalf("Close(nil stream) = %v, want nil", err)
	}
	item, err := NewDecoder(strings.NewReader("( ) ")).Decode()
	if err != nil || item.Kind != ListKind || len(item.List) != 0 {
		t.Fatalf("Decode empty list = (%+v, %v)", item, err)
	}
	var buf bytes.Buffer
	if err = NewEncoder(&buf).WriteTuple("()"); err != nil {
		t.Fatalf("WriteTuple empty: %v", err)
	}
	if buf.String() != "" && buf.String() != "( ( ) ) " {
		// Flush and verify exact framing.
		t.Fatalf("unexpected un-flushed buffer %q", buf.String())
	}
}
