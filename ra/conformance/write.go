package conformance

import (
	"bytes"
	"context"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

// WriteFixture supplies an empty, writable repository. Open follows the same
// convention as Fixture.Open and must allow revision property changes.
type WriteFixture struct {
	Open    any
	RootURL string
}

const (
	largePayloadSize    = 96 * 1024
	largePayloadModulus = 251
)

// RunWrites checks commits, aborts, revision properties, and locks in one session.
func RunWrites(t *testing.T, fixture WriteFixture) {
	t.Helper()
	session := open(t, Fixture{Open: fixture.Open})
	defer testutil.Close(t, session)
	ctx := t.Context()
	large := make([]byte, largePayloadSize)
	for index := range large {
		large[index] = byte(index % largePayloadModulus)
	}

	var firstInfo *ra.CommitInfo
	commit(ctx, t, session, 0, svn.Props{"svn:log": []byte("write conformance add"), "custom:revision": []byte("one")}, nil, false, func(root delta.DirEditor) error {
		return addProject(ctx, root, large)
	}, func(info *ra.CommitInfo) error { firstInfo = info; return nil })
	if firstInfo == nil || firstInfo.Revision != 1 || firstInfo.ReposRoot != fixture.RootURL {
		t.Fatalf("first commit info=%#v", firstInfo)
	}
	assertFile(ctx, t, session, "project/data.bin", 1, large)
	_, _, directoryProps, err := session.GetDir(ctx, "project", 1, 0)
	if err != nil || string(directoryProps["custom:directory"]) != "set" {
		t.Fatalf("directory props=%v error=%v", directoryProps, err)
	}
	_, fileProps, err := session.GetFile(ctx, "project/data.bin", 1, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	for name, properties := range map[string]svn.Props{"directory": directoryProps, "file": fileProps} {
		if value, ok := properties["custom:empty"]; !ok || len(value) != 0 {
			t.Fatalf("empty %s property=%q present=%v", name, value, ok)
		}
	}

	commit(ctx, t, session, 1, svn.Props{"svn:log": []byte("write conformance changes")}, nil, false, func(root delta.DirEditor) error {
		return fixture.changeProject(ctx, root)
	}, nil)
	assertFile(ctx, t, session, "project/moved.bin", 2, large)
	assertFile(ctx, t, session, "project/replace.txt", 2, []byte("new"))
	if kind, pathErr := session.CheckPath(ctx, "project/data.bin", 2); pathErr != nil || kind != svn.NodeNone {
		t.Fatalf("deleted path kind=%v error=%v", kind, pathErr)
	}

	checkAbort(ctx, t, session)
	checkRevProps(ctx, t, session)
	checkLocks(ctx, t, session, large)
}

func addProject(ctx context.Context, root delta.DirEditor, large []byte) error {
	directory, err := root.AddDirectory(ctx, "project", nil)
	if err != nil {
		return err
	}
	if propErr := directory.ChangeProp(ctx, "custom:directory", []byte("set")); propErr != nil {
		return propErr
	}
	if propErr := directory.ChangeProp(ctx, "custom:empty", []byte{}); propErr != nil {
		return propErr
	}
	file, err := directory.AddFile(ctx, "project/data.bin", nil)
	if err != nil {
		return err
	}
	if propErr := file.ChangeProp(ctx, "custom:file", []byte("set")); propErr != nil {
		return propErr
	}
	if propErr := file.ChangeProp(ctx, "custom:empty", []byte{}); propErr != nil {
		return propErr
	}
	if writeErr := writeFulltext(ctx, file, nil, large); writeErr != nil {
		return writeErr
	}
	if addErr := addReplaceFile(ctx, directory, "old"); addErr != nil {
		return addErr
	}
	return directory.Close(ctx)
}

func (fixture WriteFixture) changeProject(ctx context.Context, root delta.DirEditor) error {
	directory, err := root.OpenDirectory(ctx, "project", 1)
	if err != nil {
		return err
	}
	moved, err := directory.AddFile(ctx, "project/moved.bin", &delta.CopySource{Path: fixture.RootURL + "/project/data.bin", Rev: 1})
	if err != nil {
		return err
	}
	if closeErr := moved.Close(ctx, nil); closeErr != nil {
		return closeErr
	}
	if deleteErr := directory.DeleteEntry(ctx, "project/data.bin", 1); deleteErr != nil {
		return deleteErr
	}
	if deleteErr := directory.DeleteEntry(ctx, "project/replace.txt", 1); deleteErr != nil {
		return deleteErr
	}
	if addErr := addReplaceFile(ctx, directory, "new"); addErr != nil {
		return addErr
	}
	return directory.Close(ctx)
}

func addReplaceFile(ctx context.Context, directory delta.DirEditor, content string) error {
	file, err := directory.AddFile(ctx, "project/replace.txt", nil)
	if err != nil {
		return err
	}
	return writeFulltext(ctx, file, nil, []byte(content))
}

func checkAbort(ctx context.Context, t *testing.T, session ra.Session) {
	t.Helper()
	editor, err := session.GetCommitEditor(ctx, svn.Props{"svn:log": []byte("abort")}, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	root, err := editor.OpenRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := root.AddFile(ctx, "aborted.txt", nil); err != nil {
		t.Fatal(err)
	}
	if err := editor.AbortEdit(ctx); err != nil {
		t.Fatal(err)
	}
	if latest, err := session.LatestRevision(ctx); err != nil || latest != 2 {
		t.Fatalf("latest after abort=%d error=%v", latest, err)
	}
}

func checkRevProps(ctx context.Context, t *testing.T, session ra.Session) {
	t.Helper()
	if err := session.ChangeRevProp(ctx, 2, "custom:cas", []byte("one"), nil, false); err != nil {
		t.Fatal(err)
	}
	if err := session.ChangeRevProp(ctx, 2, "custom:cas", []byte("two"), []byte("wrong"), false); err == nil {
		t.Fatal("atomic revision property mismatch succeeded")
	}
	if err := session.ChangeRevProp(ctx, 2, "custom:cas", nil, []byte("one"), false); err != nil {
		t.Fatal(err)
	}
	if err := session.ChangeRevProp(ctx, 2, "custom:empty", []byte{}, nil, true); err != nil {
		t.Fatal(err)
	}
	if value, ok, err := session.RevProp(ctx, 2, "custom:empty"); err != nil || !ok || len(value) != 0 {
		t.Fatalf("empty revision property=%q present=%v error=%v", value, ok, err)
	}
}

func checkLocks(ctx context.Context, t *testing.T, session ra.Session, large []byte) {
	t.Helper()
	var lock *svn.Lock
	if err := session.Lock(ctx, map[string]svn.Revnum{"project/moved.bin": 2}, "conformance", false, func(_ string, value *svn.Lock, callbackErr error) error {
		lock = value
		return callbackErr
	}); err != nil || lock == nil {
		t.Fatalf("lock=%#v error=%v", lock, err)
	}
	commit(ctx, t, session, 2, svn.Props{"svn:log": []byte("keep lock")}, map[string]string{"project/moved.bin": lock.Token}, true, func(root delta.DirEditor) error {
		directory, err := root.OpenDirectory(ctx, "project", 2)
		if err != nil {
			return err
		}
		file, err := directory.OpenFile(ctx, "project/moved.bin", 2)
		if err != nil {
			return err
		}
		if err := writeFulltext(ctx, file, &svn.Checksum{Kind: svn.ChecksumMD5, Digest: svn.Sum(svn.ChecksumMD5, large).Digest}, []byte("locked")); err != nil {
			return err
		}
		return directory.Close(ctx)
	}, nil)
	if current, err := session.GetLock(ctx, "project/moved.bin"); err != nil || current == nil || current.Token != lock.Token {
		t.Fatalf("kept lock=%#v error=%v", current, err)
	}
	if err := session.Unlock(ctx, map[string]string{"project/moved.bin": lock.Token}, false, nil); err != nil {
		t.Fatal(err)
	}
	if current, err := session.GetLock(ctx, "project/moved.bin"); err != nil || current != nil {
		t.Fatalf("lock after unlock=%#v error=%v", current, err)
	}
}

func commit(ctx context.Context, t *testing.T, session ra.Session, base svn.Revnum, props svn.Props, tokens map[string]string, keepLocks bool, edit func(delta.DirEditor) error, callback func(*ra.CommitInfo) error) {
	t.Helper()
	editor, err := session.GetCommitEditor(ctx, props, tokens, keepLocks, callback)
	if err != nil {
		t.Fatal(err)
	}
	root, err := editor.OpenRoot(ctx, base)
	if err == nil {
		err = edit(root)
	}
	if err == nil {
		err = root.Close(ctx)
	}
	if err == nil {
		err = editor.CloseEdit(ctx)
	} else {
		_ = editor.AbortEdit(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func writeFulltext(ctx context.Context, file delta.FileEditor, base *svn.Checksum, content []byte) error {
	windows, err := file.ApplyTextDelta(ctx, base)
	if err != nil {
		return err
	}
	for offset := 0; offset < len(content); offset += 32 * 1024 {
		end := min(offset+32*1024, len(content))
		chunk := content[offset:end]
		if err := windows.Window(&delta.Window{TargetLength: len(chunk), Ops: []delta.Op{{Kind: delta.OpNew, Length: len(chunk)}}, NewData: chunk}); err != nil {
			return err
		}
	}
	if err := windows.Close(); err != nil {
		return err
	}
	checksum := svn.Sum(svn.ChecksumMD5, content)
	return file.Close(ctx, &checksum)
}

func assertFile(ctx context.Context, t *testing.T, session ra.Session, name string, revision svn.Revnum, want []byte) {
	t.Helper()
	var content bytes.Buffer
	if _, _, err := session.GetFile(ctx, name, revision, &content, false); err != nil || !bytes.Equal(content.Bytes(), want) {
		t.Fatalf("file %s length=%d error=%v", name, content.Len(), err)
	}
}
