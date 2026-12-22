package rasvn

import (
	"bytes"
	"testing"
)

func TestMalformedSASLChallengeStopsExchange(t *testing.T) {
	for _, reply := range []string{"( step ) ", "( failure ( bad ) ) ", "( failure ( 1:a 1:b ) ) "} {
		conn := newConnection(&bufferStream{new(bytes.Buffer)}, nil, "", "", true)
		conn.reader = NewReader(bytes.NewBufferString(reply))
		retry, err := conn.exchangeSASL("EXTERNAL", nil, nil)
		if retry || err == nil {
			t.Errorf("%q: retry=%t err=%v, want protocol error without retry", reply, retry, err)
		}
	}
}
