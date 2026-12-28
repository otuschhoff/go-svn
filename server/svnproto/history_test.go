package svnproto

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
)

func TestParseLog(t *testing.T) {
	for _, tc := range []struct {
		tail   string
		limit  int
		merged bool
		props  []string
	}{
		{"", 0, false, []string{"svn:author", "svn:date", "svn:log"}},
		{"3 true revprops ( 5:extra )", 3, true, []string{"extra"}},
		{"2147483648 false revprops ( )", 0, false, []string{}},
		{"1 false all-revprops ( )", 1, false, nil},
	} {
		item, err := rasvn.NewReader(strings.NewReader("( ( 5:d/./f ) ( ) ( 0 ) true true " + tc.tail + " ) ")).Decode()
		if err != nil {
			t.Fatal(err)
		}
		o, err := parseLog(t.Context(), item.List)
		if err != nil || len(o.Paths) != 1 || o.Paths[0] != "d/f" || o.Start != svn.InvalidRevnum || o.End != 0 || !o.DiscoverChangedPaths || !o.StrictNodeHistory || o.Limit != tc.limit || o.IncludeMerged != tc.merged || !reflect.DeepEqual(o.RevProps, tc.props) {
			t.Errorf("%q: %+v, %v", tc.tail, o, err)
		}
	}
}

func TestMalformedLog(t *testing.T) {
	for _, params := range []string{
		"( 4:../x ) ( ) ( ) false false", "( 1 ) ( ) ( ) false false",
		"( ) ( ) ( ) false false 0 true unknown ( )",
		"( ) ( ) ( ) false false 0 true revprops",
		"( ) ( ) ( ) false false 0 true revprops ( word )",
	} {
		item, err := rasvn.NewReader(strings.NewReader("( " + params + " ) ")).Decode()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parseLog(t.Context(), item.List); err == nil {
			t.Errorf("accepted %q", params)
		}
	}
}

func TestExtraLogPropItemsDeterministicAndReadReportCanceled(t *testing.T) {
	items := extraLogPropItems(svn.Props{
		"svn:author": []byte("alice"),
		"z-prop":     []byte("3"),
		"a-prop":     []byte("1"),
		"m-prop":     []byte("2"),
	})
	if len(items) != 3 || string(items[0].List[0].String) != "a-prop" || string(items[1].List[0].String) != "m-prop" || string(items[2].List[0].String) != "z-prop" {
		t.Fatalf("extraLogPropItems not sorted: %#v", items)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	c := &connection{}
	if _, _, err := c.readReport(canceled, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("readReport(canceled) = %v, want context.Canceled", err)
	}
}
