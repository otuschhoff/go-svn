package rasvn

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func sendTree(t *testing.T, editor delta.Editor) {
	t.Helper()
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(editor.SetTargetRevision(ctx, 8))
	root, err := editor.OpenRoot(ctx, svn.InvalidRevnum)
	check(err)
	check(root.AbsentDirectory(ctx, "hidden"))
	check(root.AbsentFile(ctx, "secret"))
	check(root.AbsentFile(ctx, "removed"))
	check(root.DeleteEntry(ctx, "removed", 7))
	dir, err := root.AddDirectory(ctx, "dir", &delta.CopySource{Path: "/trunk", Rev: 5})
	check(err)
	check(dir.ChangeProp(ctx, "empty", []byte{}))
	check(dir.ChangeProp(ctx, "old", []byte("gone")))
	check(dir.ChangeProp(ctx, "old", nil))
	for _, size := range []int{0, 1, 128 << 10} {
		file, err := dir.AddFile(ctx, fmt.Sprintf("dir/%d", size), nil)
		check(err)
		check(file.ChangeProp(ctx, "binary", []byte{1, 0, 2}))
		check(file.ChangeProp(ctx, "old", []byte("gone")))
		check(file.ChangeProp(ctx, "old", nil))
		handler, err := file.ApplyTextDelta(ctx, &svn.EmptyMD5)
		check(err)
		sum, err := delta.SendContents(bytes.Repeat([]byte("x"), size), handler)
		check(err)
		check(file.Close(ctx, &sum))
	}
	check(dir.Close(ctx))
	check(root.Close(ctx))
	check(editor.CloseEdit(ctx))
}

func TestEditorCodecRoundTrip(t *testing.T) {
	want := delta.NewTreeBuilder()
	sendTree(t, want)
	for version := 0; version <= 2; version++ {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			r, w := io.Pipe()
			defer testutil.Close(t, w)
			got := delta.NewTreeBuilder()
			var replies bytes.Buffer
			done := make(chan error, 1)
			go func() {
				err := DriveEditor(t.Context(), NewReader(r), NewWriter(&replies), got, false)
				if closeErr := r.CloseWithError(err); closeErr != nil {
					t.Error(closeErr)
				}
				done <- err
			}()
			sendTree(t, NewEditor(NewWriter(w), version, nil))
			testutil.Close(t, w)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatal("wire edit differs from direct edit")
			}
			if replies.String() != "( success ( ) ) " {
				t.Fatalf("reply %q", &replies)
			}
		})
	}
}

func TestEditorCodecRejectsNegativeRequiredRevisions(t *testing.T) {
	ctx := t.Context()
	var wire bytes.Buffer
	editor := NewEditor(NewWriter(&wire), 0, nil)
	if err := editor.SetTargetRevision(ctx, svn.InvalidRevnum); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("target revision: %v", err)
	}
	root, err := editor.OpenRoot(ctx, svn.InvalidRevnum)
	if err != nil {
		t.Fatal(err)
	}
	source := &delta.CopySource{Path: "/trunk", Rev: -2}
	if _, err := root.AddDirectory(ctx, "dir", source); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("directory copy: %v", err)
	}
	if _, err := root.AddFile(ctx, "file", source); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("file copy: %v", err)
	}
	if got := wire.String(); got != "( open-root ( ( ) 2:d0 ) ) " {
		t.Fatalf("expected only open-root with omitted revision, got %q", got)
	}
}

func TestEditorCodecPendingFailure(t *testing.T) {
	ctx := t.Context()
	r, w := io.Pipe()
	defer testutil.Close(t, w)
	responses, replies := io.Pipe()
	defer testutil.Close(t, responses)
	receiver := &failingEditor{err: svn.ErrIncorrectParams}
	done := make(chan error, 1)
	go func() {
		err := DriveEditor(ctx, NewReader(r), NewWriter(replies), receiver, false)
		if closeErr := r.CloseWithError(err); closeErr != nil {
			t.Error(closeErr)
		}
		testutil.Close(t, replies)
		done <- err
	}()
	var pending error
	sender := NewEditor(NewWriter(w), 0, func() error { return pending })
	if err := sender.SetTargetRevision(ctx, 7); err != nil {
		t.Fatal(err)
	}
	reply, err := NewReader(responses).Decode()
	if err != nil || reply.List[0].Word != "failure" {
		t.Fatalf("reply %v: %v", reply, err)
	}
	pending = fmt.Errorf("pending: %w", decodeFailure(reply.List[1].List))
	if !errors.Is(pending, svn.ErrIncorrectParams) {
		t.Fatal(pending)
	}
	if _, err := sender.OpenRoot(ctx, 6); !errors.Is(err, pending) {
		t.Fatalf("pending error: %v", err)
	}
	if err := sender.AbortEdit(ctx); err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, w)
	if err := <-done; !errors.Is(err, receiver.err) || receiver.aborts != 1 {
		t.Fatalf("receiver: %v, aborts %d", err, receiver.aborts)
	}
}

func TestEditorCodecDrainsThroughClose(t *testing.T) {
	ctx := t.Context()
	var wire, replies bytes.Buffer
	w := NewWriter(&wire)
	sender := NewEditor(w, 0, nil)
	if err := sender.SetTargetRevision(ctx, 7); err != nil {
		t.Fatal(err)
	}
	if _, err := sender.OpenRoot(ctx, 6); err != nil {
		t.Fatal(err)
	}
	if err := sender.CloseEdit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := writeTestItem(w, commandResponse("abort-edit")); err != nil {
		t.Fatal(err)
	}
	if err := writeTestItem(w, Word("next")); err != nil {
		t.Fatal(err)
	}
	r := NewReader(&wire)
	receiver := &failingEditor{err: svn.ErrIncorrectParams}
	if err := DriveEditor(ctx, r, NewWriter(&replies), receiver, false); !errors.Is(err, receiver.err) {
		t.Fatal(err)
	}
	if item, err := r.Decode(); err != nil || item.Word != "next" {
		t.Fatalf("next item %v: %v", item, err)
	}
}

func TestEditorCodecDisconnectDuringDrain(t *testing.T) {
	var wire, replies bytes.Buffer
	if err := NewEditor(NewWriter(&wire), 0, nil).SetTargetRevision(t.Context(), 7); err != nil {
		t.Fatal(err)
	}
	receiver := &failingEditor{err: svn.ErrIncorrectParams}
	if err := DriveEditor(t.Context(), NewReader(&wire), NewWriter(&replies), receiver, false); !errors.Is(err, receiver.err) {
		t.Fatal(err)
	}
}

func TestEditorCodecPeerFailure(t *testing.T) {
	var wire, replies bytes.Buffer
	if err := NewWriter(&wire).writeFailure(svn.ErrIncorrectParams); err != nil {
		t.Fatal(err)
	}
	receiver := &failingEditor{}
	err := DriveEditor(t.Context(), NewReader(&wire), NewWriter(&replies), receiver, false)
	if !errors.Is(err, svn.ErrIncorrectParams) || receiver.aborts != 1 || replies.Len() != 0 {
		t.Fatalf("error %v, aborts %d, replies %q", err, receiver.aborts, &replies)
	}
}

func TestEditorCodecReplay(t *testing.T) {
	var wire, replies bytes.Buffer
	if err := writeTestItem(NewWriter(&wire), commandResponse("finish-replay")); err != nil {
		t.Fatal(err)
	}
	tree := delta.NewTreeBuilder()
	if err := DriveEditor(t.Context(), NewReader(&wire), NewWriter(&replies), tree, true); err != nil {
		t.Fatal(err)
	}
	if replies.Len() != 0 || !reflect.DeepEqual(tree, delta.NewTreeBuilder()) {
		t.Fatal("finish-replay should not close or acknowledge the edit")
	}
}
