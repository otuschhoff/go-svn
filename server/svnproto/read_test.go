package svnproto

import (
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
)

func TestParseRead(t *testing.T) {
	const committed = svn.DirentCreatedRev | svn.DirentLastAuthor | svn.DirentTime
	for _, tc := range []struct {
		kind   svn.NodeKind
		params string
		want   readRequest
	}{
		{svn.NodeNone, "0: ( )", readRequest{rev: svn.InvalidRevnum}},
		{svn.NodeFile, "5:d/./f ( ) true false", readRequest{name: "d/f", rev: svn.InvalidRevnum, props: true}},
		{svn.NodeFile, "1:f ( 0 ) false true true", readRequest{name: "f", contents: true, iprops: true}},
		{svn.NodeDir, "0: ( ) false true", readRequest{rev: svn.InvalidRevnum, contents: true, fields: svn.DirentAll}},
		{svn.NodeDir, "0: ( 1 ) true true ( )", readRequest{rev: 1, props: true, contents: true}},
		{svn.NodeDir, "0: ( 2 ) false false ( time kind future ) true", readRequest{rev: 2, fields: committed | svn.DirentKind, iprops: true}},
	} {
		t.Run(tc.params, func(t *testing.T) {
			item, err := rasvn.NewReader(strings.NewReader("( " + tc.params + " ) ")).Decode()
			if err != nil {
				t.Fatal(err)
			}
			got, err := parseRead(item.List, tc.kind)
			if err != nil || got != tc.want {
				t.Fatalf("got %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func TestMalformedRead(t *testing.T) {
	for _, params := range []string{"0: ( ) true", "0: ( ) false true ( 1 )", "0: ( ) false true ( ) word", "0: 1 false true", "4:../x ( ) false true", "1:\x00 ( ) true true"} {
		item, err := rasvn.NewReader(strings.NewReader("( " + params + " ) ")).Decode()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parseRead(item.List, svn.NodeDir); err == nil {
			t.Errorf("accepted %q", params)
		}
	}
}

func TestDirentWireSentinels(t *testing.T) {
	entry := svn.Dirent{Kind: svn.NodeDir, Size: -1, CreatedRev: svn.InvalidRevnum}
	stat := direntItems(entry, false)
	if stat[1].Number != rasvn.UnspecifiedNumber || stat[3].Number != rasvn.UnspecifiedNumber {
		t.Fatalf("stat lost an unspecified field: %v", stat)
	}
	named := direntItems(entry, true)
	if named[2].Number != rasvn.UnspecifiedNumber || named[4].Number != 0 {
		t.Fatalf("get-dir should normalize only the revision: %v", named)
	}
}
