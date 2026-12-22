package rasvn

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func TestGetFileRevsDrainsDeltaAndReadsFinalFailure(t *testing.T) {
	stream := &bufferStream{new(bytes.Buffer)}
	writer := NewWriter(stream)
	for _, item := range []Item{
		response("success", List(), String(nil)),
		List(String([]byte("file")), Number(1), List(), List()),
		String([]byte("SVN\x00")), String([]byte("unread")), String(nil),
		List(String([]byte("file")), Number(2), List(), List()), String(nil),
		Word("done"),
	} {
		if err := writeTestItem(writer, item); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.writeFailure(svn.ErrFSNoSuchRevision); err != nil {
		t.Fatal(err)
	}
	session := &Session{conn: newConnection(stream, nil, "", "", false)}
	var revisions []svn.Revnum
	err := session.GetFileRevs(t.Context(), "file", 1, 2, false, func(_ context.Context, rev ra.FileRevision) error {
		revisions = append(revisions, rev.Revision)
		if (rev.Delta != nil) != (rev.Revision == 1) {
			t.Errorf("unexpected delta presence for r%d", rev.Revision)
		}
		return nil
	})
	if !errors.Is(err, svn.ErrFSNoSuchRevision) || !slices.Equal(revisions, []svn.Revnum{1, 2}) {
		t.Fatalf("GetFileRevs: revisions=%v error=%v", revisions, err)
	}
}
