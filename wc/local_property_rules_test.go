package wc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

func TestCanonicalWCPropertyRules(t *testing.T) {
	t.Parallel()
	file := &Info{Path: "file", Kind: svn.NodeFile}
	dir := &Info{Path: "dir", Kind: svn.NodeDir}
	for _, tc := range []struct {
		info        *Info
		name, value string
		force       bool
		want        string
		wantErr     error
	}{
		{dir, props.Externals, "^/one lib\r\n^/two lib", true, "", svn.ErrWCDuplicateExternalsTarget},
		{dir, props.Externals, "^/one lib\r\n^/two other", false, "^/one lib\n^/two other\n", nil},
		{dir, props.Externals, `^/repo "" local`, false, "", svn.ErrClientInvalidExternalsDescription},
		{dir, props.Externals, `"" local`, false, "", svn.ErrClientInvalidExternalsDescription},
		{dir, props.Externals, `^/repo ""''`, false, "", svn.ErrClientInvalidExternalsDescription},
		{dir, props.Externals, `^/repo ""'vendor dir'`, false, "^/repo \"\"'vendor dir'\n", nil},
		{dir, props.Ignore, "tmp\r\ncache", false, "tmp\ncache\n", nil},
		{dir, props.EOLStyle, "LF", true, "", svn.ErrIllegalTarget},
		{file, props.MIMEType, "Not a MIME type", true, "Not a MIME type", nil},
		{file, props.Keywords, "  Id   Rev  ", false, "Id   Rev", nil},
		{file, "svn:unknown", "value", true, "value", nil},
		{file, "invalid name", "value", true, "", svn.ErrClientPropertyName},
		{file, props.Mergeinfo, "branch:1*", true, "", svn.ErrMergeinfoParseError},
		{file, props.Mergeinfo, "branch*:1\n/other:2\n", false, "/branch*:1\n/other:2", nil},
		{file, props.Mergeinfo, "branch*:1\n\n/other:2\n", false, "", svn.ErrMergeinfoParseError},
		{dir, props.Mergeinfo, "branch:1*", false, "/branch:1*", nil},
	} {
		got, err := canonicalWCProperty(tc.info, tc.name, []byte(tc.value), tc.force)
		if !errors.Is(err, tc.wantErr) || string(got) != tc.want {
			t.Errorf("%s %q on %s, force %t: %q, %v; want %q, %v", tc.name, tc.value, tc.info.Path, tc.force, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestCanonicalWCPropertyLineEndings(t *testing.T) {
	t.Parallel()
	name := filepath.Join(t.TempDir(), "file")
	info := &Info{Path: name, Kind: svn.NodeFile}
	check := func(force bool) error {
		_, err := canonicalWCProperty(info, props.EOLStyle, []byte("LF"), force)
		return err
	}
	if err := check(false); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "check line endings") {
		t.Fatalf("missing file: %v", err)
	}
	if err := os.WriteFile(name, []byte("a\nb\r\n"), workingFileMode); err != nil {
		t.Fatal(err)
	}
	if err := check(false); !errors.Is(err, svn.ErrIllegalTarget) || !errors.Is(err, svn.ErrIOInconsistentEol) {
		t.Fatalf("mixed line endings: %v", err)
	}
	info.WorkingProperties = svn.Props{props.MIMEType: []byte("application/octet-stream")}
	if err := check(false); !errors.Is(err, svn.ErrIllegalTarget) || !strings.Contains(err.Error(), "binary mime type") {
		t.Fatalf("binary file: %v", err)
	}
	if err := check(true); err != nil {
		t.Fatal(err)
	}
}

func TestSetPropertyAndChangelistErrors(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()
	name := filepath.Join(db.RootPath(), "file")
	if err := os.WriteFile(name, nil, workingFileMode); err != nil {
		t.Fatal(err)
	}
	if err := db.Add(ctx, name, AddOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `CREATE TRIGGER reject_property BEFORE UPDATE OF properties ON NODES BEGIN SELECT RAISE(FAIL, 'reject property'); END;
 CREATE TRIGGER reject_changelist BEFORE INSERT ON ACTUAL_NODE BEGIN SELECT RAISE(FAIL, 'reject changelist'); END`); err != nil {
		t.Fatal(err)
	}
	var sqliteErr interface{ Code() int }
	if err := db.SetProperty(ctx, name, "prop", []byte("value"), false); !errors.As(err, &sqliteErr) || !strings.HasPrefix(err.Error(), `set working property on "file": `) {
		t.Fatalf("property error: %v", err)
	}
	if err := db.SetChangelist(ctx, name, "review"); !errors.As(err, &sqliteErr) || !strings.HasPrefix(err.Error(), `set changelist on "file": `) {
		t.Fatalf("changelist error: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := db.SetChangelist(canceled, name, ""); !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
		t.Fatalf("canceled changelist: %v", err)
	}
}

func TestSetPropertyExternalsEmptyQuotedFields(t *testing.T) {
	t.Parallel()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	ctx := t.Context()

	for _, bad := range []string{
		`^/repo "" local`,
		`"" local`,
		`^/repo ''`,
		`^/repo ""''`,
	} {
		if err := db.SetProperty(ctx, db.RootPath(), props.Externals, []byte(bad), false); !errors.Is(err, svn.ErrClientInvalidExternalsDescription) {
			t.Errorf("SetProperty(svn:externals, %q) = %v, want ErrClientInvalidExternalsDescription", bad, err)
		}
	}
	if err := db.SetProperty(ctx, db.RootPath(), props.Externals, []byte(`^/repo ""'vendor dir'`), false); err != nil {
		t.Fatalf("SetProperty(svn:externals, adjacent quoted target) = %v, want nil", err)
	}
}
