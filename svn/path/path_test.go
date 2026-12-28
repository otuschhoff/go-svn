package path

import (
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
)

type canonicalCase struct {
	input string
	want  string
}

var portableDirentCases = []canonicalCase{
	{"", ""},
	{".", ""},
	{"/", "/"},
	{"/.", "/"},
	{"./", ""},
	{"./.", ""},
	{"//", "/"},
	{"/////", "/"},
	{"./././.", ""},
	{"////././.", "/"},
	{"foo", "foo"},
	{".foo", ".foo"},
	{"foo.", "foo."},
	{"/foo", "/foo"},
	{"foo/", "foo"},
	{"foo./", "foo."},
	{"foo./.", "foo."},
	{"foo././/.", "foo."},
	{"/foo/bar", "/foo/bar"},
	{"foo/..", "foo/.."},
	{"foo/../", "foo/.."},
	{"foo/../.", "foo/.."},
	{"foo//.//bar", "foo/bar"},
	{"//foo", "/foo"},
	{"///foo", "/foo"},
	{"/.//./.foo", "/.foo"},
	{".///.foo", ".foo"},
	{"../foo", "../foo"},
	{"../../foo/", "../../foo"},
	{"../../foo/..", "../../foo/.."},
	{"/../../", "/../.."},
	{"X:/foo", "X:/foo"},
	{"X:", "X:"},
	{"X:foo", "X:foo"},
	{"C:/folder/subfolder/file", "C:/folder/subfolder/file"},
}

var portableRelpathCases = []canonicalCase{
	{"", ""},
	{".", ""},
	{"/", ""},
	{"/.", ""},
	{"./", ""},
	{"./.", ""},
	{"//", ""},
	{"/////", ""},
	{"./././.", ""},
	{"////././.", ""},
	{"foo", "foo"},
	{".foo", ".foo"},
	{"foo.", "foo."},
	{"/foo", "foo"},
	{"foo/", "foo"},
	{"foo./", "foo."},
	{"foo./.", "foo."},
	{"foo././/.", "foo."},
	{"/foo/bar", "foo/bar"},
	{"foo/..", "foo/.."},
	{"foo/../", "foo/.."},
	{"foo/../.", "foo/.."},
	{"foo//.//bar", "foo/bar"},
	{"//foo", "foo"},
	{"///foo", "foo"},
	{"/.//./.foo", ".foo"},
	{".///.foo", ".foo"},
	{"../foo", "../foo"},
	{"../../foo/", "../../foo"},
	{"../../foo/..", "../../foo/.."},
	{"/../../", "../.."},
	{"http://hst", "http:/hst"},
	{"http://hst/foo/../bar", "http:/hst/foo/../bar"},
	{"http:///", "http:"},
	{"svn+ssh:///", "svn+ssh:"},
}

var portableURICases = []canonicalCase{
	{"http://hst", "http://hst"},
	{"http://hst/foo/../bar", "http://hst/foo/../bar"},
	{"http://hst/", "http://hst"},
	{"http:///", "http://"},
	{"http:///example.com/", "http:///example.com"},
	{"http:////example.com/", "http:///example.com"},
	{"http://///////example.com/", "http:///example.com"},
	{"https://", "https://"},
	{"file:///", "file://"},
	{"file://", "file://"},
	{"svn:///", "svn://"},
	{"svn+ssh:///", "svn+ssh://"},
	{"http://HST/", "http://hst"},
	{"http://HST/FOO/BaR", "http://hst/FOO/BaR"},
	{"svn+ssh://jens@10.0.1.1", "svn+ssh://jens@10.0.1.1"},
	{"svn+ssh://j.raNDom@HST/BaR", "svn+ssh://j.raNDom@hst/BaR"},
	{"svn+SSH://j.random:jRaY@HST/BaR", "svn+ssh://j.random:jRaY@hst/BaR"},
	{"SVN+ssh://j.raNDom:jray@HST/BaR", "svn+ssh://j.raNDom:jray@hst/BaR"},
	{"fILe:///Users/jrandom/wc", "file:///Users/jrandom/wc"},
	{"file://SRV/shr/repos", "file://srv/shr/repos"},
	{"file://SRV/SHR/REPOS", "file://srv/SHR/REPOS"},
	{"http://server////", "http://server"},
	{"http://server/file//", "http://server/file"},
	{"http://server//.//f//", "http://server/f"},
	{"http://server/d/.", "http://server/d"},
	{"http://server/d/%2E", "http://server/d"},
	{"http://server/d/./q", "http://server/d/q"},
	{"http://server/d/%2E/q", "http://server/d/q"},
	{"http://server/%", "http://server/%25"},
	{"http://server/%25", "http://server/%25"},
	{"http://server/%/d", "http://server/%25/d"},
	{"http://server/%25/d", "http://server/%25/d"},
	{"http://server/+", "http://server/+"},
	{"http://server/%2B", "http://server/+"},
	{"http://server/ ", "http://server/%20"},
	{"http://server/#", "http://server/%23"},
	{"http://server/d/a%2Fb", "http://server/d/a/b"},
	{"http://server/d/.%2F.", "http://server/d"},
	{"http://server/d/%2E%2F%2E", "http://server/d"},
	{"file:///C%3a/temp", "file:///C:/temp"},
	{"http://server/cr%AB", "http://server/cr%AB"},
	{"http://server/cr%ab", "http://server/cr%AB"},
	{"file:///folder/c#", "file:///folder/c%23"},
	{"file:///fld/with space", "file:///fld/with%20space"},
	{"file:///%DE%AD%BE%EF", "file:///%DE%AD%BE%EF"},
	{"file:///%de%ad%be%ef", "file:///%DE%AD%BE%EF"},
	{"http://server:", "http://server"},
	{"http://server:/", "http://server"},
	{"http://server:80", "http://server"},
	{"http://SERVER:80", "http://server"},
	{"http://server:80/p", "http://server/p"},
	{"https://Server:443/q", "https://server/q"},
	{"svn://sERVER:3690/r", "svn://server/r"},
	{"svn://server:/r", "svn://server/r"},
	{"http://server:1", "http://server:1"},
	{"http://server:443", "http://server:443"},
	{"https://SERVER:80/", "https://server:80"},
	{"file:///C%7C/temp/REPOS", "file:///C%7C/temp/REPOS"},
	{"file:///C|/temp/REPOS", "file:///C%7C/temp/REPOS"},
	{"file:///C:/", "file:///C:"},
	{"http://[::1]/", "http://[::1]"},
	{"http://[::1]:80/", "http://[::1]"},
	{"https://[::1]:443", "https://[::1]"},
	{"http://[FACE:B00C::]/s", "http://[face:b00c::]/s"},
	{"svn+ssh://b@[1:2::3]/s", "svn+ssh://b@[1:2::3]/s"},
	{"file:///A%2f%2Fb%2fc", "file:///A/b/c"},
	{"file:///A%2fb%2f%2Fc", "file:///A/b/c"},
	{"file://./foo", "file://./foo"},
	{"http://./foo", "http://./foo"},
	{"http://server:81:81/", "http://server:81:81"},
	{"http://server:81foo/", "http://server:81foo"},
	{"http://server::/", "http://server::"},
}

func TestCanonicalizeReferenceTables(t *testing.T) {
	for _, test := range portableDirentCases {
		if got := DirentCanonicalize(test.input); got != test.want {
			t.Errorf("DirentCanonicalize(%q) = %q, want %q", test.input, got, test.want)
		}
		if got := DirentIsCanonical(test.input); got != (test.input == test.want) {
			t.Errorf("DirentIsCanonical(%q) = %v", test.input, got)
		}
		if got := DirentCanonicalize(test.want); got != test.want {
			t.Errorf("DirentCanonicalize canonical %q = %q", test.want, got)
		}
	}
	for _, test := range portableRelpathCases {
		if got := RelpathCanonicalize(test.input); got != test.want {
			t.Errorf("RelpathCanonicalize(%q) = %q, want %q", test.input, got, test.want)
		}
		if got := RelpathIsCanonical(test.input); got != (test.input == test.want) {
			t.Errorf("RelpathIsCanonical(%q) = %v", test.input, got)
		}
		if got := RelpathCanonicalize(test.want); got != test.want {
			t.Errorf("RelpathCanonicalize canonical %q = %q", test.want, got)
		}
	}
	for _, test := range portableURICases {
		if got := URICanonicalize(test.input); got != test.want {
			t.Errorf("URICanonicalize(%q) = %q, want %q", test.input, got, test.want)
		}
		if got := URIIsCanonical(test.input); got != (test.input == test.want) {
			t.Errorf("URIIsCanonical(%q) = %v", test.input, got)
		}
		if got := URICanonicalize(test.want); got != test.want {
			t.Errorf("URICanonicalize canonical %q = %q", test.want, got)
		}
	}
}

func TestSplitReferenceTables(t *testing.T) {
	direntCases := []struct{ input, directory, basename string }{
		{"/foo/bar", "/foo", "bar"},
		{"/foo", "/", "foo"},
		{"foo", "", "foo"},
		{".bar", "", ".bar"},
		{"foo./.bar", "foo.", ".bar"},
		{"../foo", "..", "foo"},
		{"", "", ""},
		{"/", "/", ""},
		{"X:foo/bar", "X:foo", "bar"},
	}
	for _, test := range direntCases {
		directory, basename := DirentSplit(test.input)
		if directory != test.directory || basename != test.basename {
			t.Errorf("DirentSplit(%q) = (%q, %q), want (%q, %q)", test.input, directory, basename, test.directory, test.basename)
		}
	}
	uriCases := []struct{ input, directory, basename string }{
		{"http://server/foo/bar", "http://server/foo", "bar"},
		{"http://server/some%20dir/foo%20bar", "http://server/some%20dir", "foo bar"},
		{"http://server/foo", "http://server", "foo"},
		{"http://server", "http://server", ""},
		{"file://", "file://", ""},
		{"file:///a", "file://", "a"},
	}
	for _, test := range uriCases {
		directory, basename := URISplit(test.input)
		if directory != test.directory || basename != test.basename {
			t.Errorf("URISplit(%q) = (%q, %q), want (%q, %q)", test.input, directory, basename, test.directory, test.basename)
		}
	}
}

func TestAncestorReferenceTables(t *testing.T) {
	tests := []struct {
		parent, child, want string
		related             bool
	}{
		{"", "", "", true},
		{"", "foo", "foo", true},
		{"", "/foo", "", false},
		{"/", "/", "", true},
		{"/", "/foo", "foo", true},
		{"/foo", "/foot", "", false},
		{"/foo", "/foo/bar", "bar", true},
		{"foo", "foo/bar", "bar", true},
		{"foo.", "foo./.bar", ".bar", true},
		{"../foo", "..", "", false},
		{"/foo/bar/zig", "/foo/bar/zi", "", false},
	}
	for _, test := range tests {
		got, related := DirentSkipAncestor(test.parent, test.child)
		if got != test.want || related != test.related {
			t.Errorf("DirentSkipAncestor(%q, %q) = (%q, %v), want (%q, %v)", test.parent, test.child, got, related, test.want, test.related)
		}
	}
	uriTests := []struct {
		parent, child, want string
		related             bool
	}{
		{"http://test", "http://test", "", true},
		{"http://test", "http://test/foo", "foo", true},
		{"http://test", "http://taste", "", false},
		{"http://test", "file://test/foo", "", false},
		{"http://foo/bar", "http://foo/ba", "", false},
	}
	for _, test := range uriTests {
		got, related := URISkipAncestor(test.parent, test.child)
		if got != test.want || related != test.related {
			t.Errorf("URISkipAncestor(%q, %q) = (%q, %v), want (%q, %v)", test.parent, test.child, got, related, test.want, test.related)
		}
	}
}

func TestChildReferenceMatrices(t *testing.T) {
	type pair struct{ parent, child string }
	dirents := []string{
		"/foo/bar", "/foo/bars", "/foo/baz", "/foo/bar/baz", "/flu/blar/blaz",
		"/foo/bar/baz/bing/boom", "", "foo", ".foo", "/", "foo2",
	}
	direntRemainders := map[pair]string{
		{"/foo/bar", "/foo/bar/baz"}:               "baz",
		{"/foo/bar", "/foo/bar/baz/bing/boom"}:     "baz/bing/boom",
		{"/foo/bar/baz", "/foo/bar/baz/bing/boom"}: "bing/boom",
		{"", "foo"}:                     "foo",
		{"", ".foo"}:                    ".foo",
		{"", "foo2"}:                    "foo2",
		{"/", "/foo/bar"}:               "foo/bar",
		{"/", "/foo/bars"}:              "foo/bars",
		{"/", "/foo/baz"}:               "foo/baz",
		{"/", "/foo/bar/baz"}:           "foo/bar/baz",
		{"/", "/flu/blar/blaz"}:         "flu/blar/blaz",
		{"/", "/foo/bar/baz/bing/boom"}: "foo/bar/baz/bing/boom",
	}
	for _, parent := range dirents {
		for _, child := range dirents {
			want, expected := direntRemainders[pair{parent, child}]
			got, ok := DirentIsChild(parent, child)
			if got != want || ok != expected {
				t.Errorf("DirentIsChild(%q, %q) = (%q, %v), want (%q, %v)", parent, child, got, ok, want, expected)
			}
		}
	}

	relpaths := []string{"", "foo", "foo/bar", "foo/bars", "foo/bar/baz", ".foo", "bar", "bar/baz"}
	relpathRemainders := map[pair]string{
		{"", "foo"}:                "foo",
		{"", "foo/bar"}:            "foo/bar",
		{"", "foo/bars"}:           "foo/bars",
		{"", "foo/bar/baz"}:        "foo/bar/baz",
		{"", ".foo"}:               ".foo",
		{"", "bar"}:                "bar",
		{"", "bar/baz"}:            "bar/baz",
		{"foo", "foo/bar"}:         "bar",
		{"foo", "foo/bars"}:        "bars",
		{"foo", "foo/bar/baz"}:     "bar/baz",
		{"foo/bar", "foo/bar/baz"}: "baz",
		{"bar", "bar/baz"}:         "baz",
	}
	for _, parent := range relpaths {
		for _, child := range relpaths {
			want, expected := relpathRemainders[pair{parent, child}]
			got, ok := RelpathIsChild(parent, child)
			if got != want || ok != expected {
				t.Errorf("RelpathIsChild(%q, %q) = (%q, %v), want (%q, %v)", parent, child, got, ok, want, expected)
			}
		}
	}

	fspaths := []string{"/", "/f", "/foo", "/foo/bar", "/foo/bars", "/foo/bar/baz"}
	fspathRemainders := map[pair]string{
		{"/", "/f"}:                  "f",
		{"/", "/foo"}:                "foo",
		{"/", "/foo/bar"}:            "foo/bar",
		{"/", "/foo/bars"}:           "foo/bars",
		{"/", "/foo/bar/baz"}:        "foo/bar/baz",
		{"/foo", "/foo/bar"}:         "bar",
		{"/foo", "/foo/bars"}:        "bars",
		{"/foo", "/foo/bar/baz"}:     "bar/baz",
		{"/foo/bar", "/foo/bar/baz"}: "baz",
	}
	for _, parent := range fspaths {
		for _, child := range fspaths {
			want, expected := fspathRemainders[pair{parent, child}]
			got, ok := FspathIsChild(parent, child)
			if got != want || ok != expected {
				t.Errorf("FspathIsChild(%q, %q) = (%q, %v), want (%q, %v)", parent, child, got, ok, want, expected)
			}
		}
	}
}

func TestLongestAncestorReferenceTables(t *testing.T) {
	direntCases := []struct{ first, second, want string }{
		{"/foo", "/foo/bar", "/foo"},
		{"/foo/bar", "foo/bar", ""},
		{"/", "/foo", "/"},
		{"foo/bar", "foo", "foo"},
		{"/rif", "/raf", "/"},
		{"foo", "bar", ""},
		{"foo.", "foo./.bar", "foo."},
		{"", "", ""},
		{"X:foo", "Y:foo", ""},
	}
	for _, test := range direntCases {
		if got := DirentLongestAncestor(test.first, test.second); got != test.want {
			t.Errorf("DirentLongestAncestor(%q, %q) = %q, want %q", test.first, test.second, got, test.want)
		}
		if got := DirentLongestAncestor(test.second, test.first); got != test.want {
			t.Errorf("DirentLongestAncestor reverse = %q, want %q", got, test.want)
		}
	}
	uriCases := []struct{ first, second, want string }{
		{"http://test", "http://test", "http://test"},
		{"http://test", "http://taste", ""},
		{"http://test", "http://test/foo", "http://test"},
		{"http://test", "file://test/foo", ""},
		{"file:///A/C", "file:///A/D", "file:///A"},
	}
	for _, test := range uriCases {
		if got := URILongestAncestor(test.first, test.second); got != test.want {
			t.Errorf("URILongestAncestor(%q, %q) = %q, want %q", test.first, test.second, got, test.want)
		}
	}
}

func TestDirentCondenseRedundantTargets(t *testing.T) {
	targets := []string{"/a/b/c", "/a/b", "/a/./b", "/a/bc"}
	for _, test := range []struct {
		remove bool
		want   []string
	}{
		{false, []string{"b/c", "b", "b", "bc"}},
		{true, []string{"b", "b", "bc"}},
	} {
		common, got, err := DirentCondense(targets, test.remove)
		if err != nil || common != "/a" || !slices.Equal(got, test.want) {
			t.Errorf("DirentCondense(%q, %v) = (%q, %q, %v), want /a and %q", targets, test.remove, common, got, err, test.want)
		}
	}
}

func TestURIDecodeEscapes(t *testing.T) {
	if got, err := URIDecode("%00+%aF%FF"); err != nil || got != "\x00+\xaf\xff" {
		t.Fatalf("URIDecode returned %q, %v", got, err)
	}
	for _, input := range []string{"a%", "a%0", "a%g0", "a%0g"} {
		if _, err := URIDecode(input); err == nil || err.Error() != "invalid URI escape at byte 1" {
			t.Errorf("URIDecode(%q) error = %v", input, err)
		}
	}
}

func TestJoinRootAndUnderRootReferenceTables(t *testing.T) {
	joins := []struct{ base, component, want string }{
		{"abc", "def", "abc/def"},
		{"/", "d", "/d"},
		{"/abc", "/def", "/def"},
		{"", "/", "/"},
		{"/", "", "/"},
		{"", "abc", "abc"},
		{"abc", "", "abc"},
	}
	for _, test := range joins {
		if got := DirentJoin(test.base, test.component); got != test.want {
			t.Errorf("DirentJoin(%q, %q) = %q, want %q", test.base, test.component, got, test.want)
		}
	}
	underRoot := []struct {
		base, relative, want string
		ok                   bool
	}{
		{"", "", "", true},
		{"", "r", "r", true},
		{"", "r/..", "", true},
		{"", "r/../..", "", false},
		{"", "..", "", false},
		{"b", "r/..", "b", true},
		{"b", "..", "", false},
		{"/", "r", "/r", true},
		{"/", "r/../..", "", false},
		{"/b", "r/./bb", "/b/r/bb", true},
		{"/b", "r/../bb", "/b/bb", true},
		{"/b", "../bb", "", false},
		{"/b", "/r", "", false},
		{"b", "b", "b/b", true},
	}
	for _, test := range underRoot {
		got, ok := DirentIsUnderRoot(test.base, test.relative)
		if got != test.want || ok != test.ok {
			t.Errorf("DirentIsUnderRoot(%q, %q) = (%q, %v), want (%q, %v)", test.base, test.relative, got, ok, test.want, test.ok)
		}
	}
	rootCases := []struct {
		value string
		want  bool
	}{
		{"file://", true},
		{"file://a", false},
		{"file:///a", false},
		{"http://server", true},
		{"http://server/file", false},
		{"http://", true},
	}
	for _, test := range rootCases {
		if got := URIIsRoot(test.value); got != test.want {
			t.Errorf("URIIsRoot(%q) = %v, want %v", test.value, got, test.want)
		}
	}
}

func TestFileURLReferenceTables(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("portable table contains POSIX file URL cases")
	}
	fromURL := []struct{ input, want string }{
		{"file://", "/"},
		{"file:///dir", "/dir"},
		{"file:///dir/path", "/dir/path"},
		{"file://localhost", "/"},
		{"file://localhost/dir", "/dir"},
		{"file:///A%7C%5Cdir", "/A|\\dir"},
		{"file:///A:%5Cdir", "/A:\\dir"},
	}
	for _, test := range fromURL {
		got, err := URIToDirent(test.input)
		if err != nil || got != test.want {
			t.Errorf("URIToDirent(%q) = (%q, %v), want %q", test.input, got, err, test.want)
		}
	}
	toURL := []struct{ input, want string }{
		{"/a/b", "file:///a/b"},
		{"/a", "file:///a"},
		{"/", "file://"},
		{"/File#$", "file:///File%23$"},
	}
	for _, test := range toURL {
		got, err := DirentToFileURL(test.input)
		if err != nil || got != test.want {
			t.Errorf("DirentToFileURL(%q) = (%q, %v), want %q", test.input, got, err, test.want)
		}
	}
	for _, winTest := range []struct{ input, want string }{
		{"C:/dir/100%41#x", "file:///C:/dir/100%2541%23x"},
		{"//srv/share/100%41", "file://srv/share/100%2541"},
	} {
		if got := windowsDirentToFileURL(winTest.input); got != winTest.want {
			t.Errorf("windowsDirentToFileURL(%q) = %q, want %q", winTest.input, got, winTest.want)
		}
	}
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	absolute, err := DirentAbsolute("abc")
	if err != nil || absolute != DirentJoin(DirentInternalStyle(workingDirectory), "abc") {
		t.Errorf("DirentAbsolute(abc) = (%q, %v)", absolute, err)
	}
}

func TestWindowsPathTraversalAndHardening(t *testing.T) {
	t.Parallel()
	// Windows backslash-absolute, lowercase drive, drive-relative, UNC, and .. escapes must be rejected.
	for _, escapePath := range []string{
		`\windows\system32`,
		`C:\windows\system32`,
		`c:/windows/system32`,
		`C:relative`,
		`c:relative`,
		`\\host\share\file`,
		`sub\..\..\outside`,
		`a/C:evil`,
	} {
		if got, ok := direntIsUnderRoot(`C:\wc`, escapePath, true); ok {
			t.Errorf("direntIsUnderRoot(C:\\wc, %q, true) = (%q, true), want false", escapePath, got)
		}
	}
	for _, tc := range []struct{ rel, want string }{
		{`sub\file`, "C:/wc/sub/file"},
		{`a\b\..\c`, "C:/wc/a/c"},
		{`.`, "C:/wc"},
	} {
		if got, ok := direntIsUnderRoot(`C:\wc`, tc.rel, true); !ok || got != tc.want {
			t.Errorf("direntIsUnderRoot(C:\\wc, %q, true) = (%q, %v), want (%q, true)", tc.rel, got, ok, tc.want)
		}
	}
	if !direntIsAbsolute("c:/foo", true) || !direntIsAbsolute("C:/foo", true) || direntIsAbsolute("c:foo", true) {
		t.Fatal("direntIsAbsolute Windows drive handling failed")
	}
	if got := direntCanonicalize(`\\HOST\share\.\a\.\b`, true); got != "//host/share/a/b" {
		t.Fatalf("direntCanonicalize UNC = %q, want //host/share/a/b", got)
	}
	if got := direntCanonicalize(`\\host\share\`, true); got != "//host/share" {
		t.Fatalf("direntCanonicalize UNC root trailing slash = %q, want //host/share", got)
	}

	// Windows drive-relative ("X:foo") vs drive-root ("X:/foo") conformity with Apache dirent_uri.c.
	if dir, base := direntSplitForOS("X:foo", true); dir != "X:" || base != "foo" {
		t.Fatalf("direntSplitForOS(X:foo) = (%q, %q), want (X:, foo)", dir, base)
	}
	if dir, base := direntSplitForOS("X:/foo", true); dir != "X:/" || base != "foo" {
		t.Fatalf("direntSplitForOS(X:/foo) = (%q, %q), want (X:/, foo)", dir, base)
	}
	if dir, base := direntSplitForOS("//host/share/foo", true); dir != "//host/share" || base != "foo" {
		t.Fatalf("direntSplitForOS(//host/share/foo) = (%q, %q), want (//host/share, foo)", dir, base)
	}
	if got := direntJoinForOS(true, "X:", "foo"); got != "X:foo" {
		t.Fatalf("direntJoinForOS(X:, foo) = %q, want X:foo", got)
	}
	if got := direntJoinForOS(true, "X:/", "foo"); got != "X:/foo" {
		t.Fatalf("direntJoinForOS(X:/, foo) = %q, want X:/foo", got)
	}
	if got, ok := direntIsUnderRoot("C:", "foo/bar/..", true); !ok || got != "C:foo" {
		t.Fatalf("direntIsUnderRoot(C:, foo/bar/..) = (%q, %v), want (C:foo, true)", got, ok)
	}
	if rem, ok := direntSkipAncestorForOS("X:", "X:foo/bar", true); !ok || rem != "foo/bar" {
		t.Fatalf("direntSkipAncestorForOS(X:, X:foo/bar) = (%q, %v), want (foo/bar, true)", rem, ok)
	}
	if rem, ok := direntSkipAncestorForOS("X:", "X:/foo", true); ok || rem != "" {
		t.Fatalf("direntSkipAncestorForOS(X:, X:/foo) = (%q, %v), want ('', false)", rem, ok)
	}
	if got := direntLongestAncestorForOS("X:foo", "X:bar", true); got != "X:" {
		t.Fatalf("direntLongestAncestorForOS(X:foo, X:bar) = %q, want X:", got)
	}
	if !direntIsRootForOS("C:", true) || !direntIsRootForOS("C:/", true) || !direntIsRootForOS("//host/share", true) || direntIsRootForOS("//host/share/sub", true) {
		t.Fatal("direntIsRootForOS Windows checks failed")
	}
	if !direntIsRootForOS("/", false) || direntIsRootForOS("C:", false) {
		t.Fatal("direntIsRootForOS POSIX checks failed")
	}
	if got, ok := direntIsUnderRoot("/wc", "sub/../ok", false); !ok || got != "/wc/ok" {
		t.Fatalf("direntIsUnderRoot POSIX = (%q, %v), want (/wc/ok, true)", got, ok)
	}
	if got := RelpathJoin("a", "/b/", "./c", "d"); got != "a/b/c/d" {
		t.Fatalf("RelpathJoin multi = %q, want a/b/c/d", got)
	}
	if got := FspathJoin("/a", "/b/", "./c", "d"); got != "/a/b/c/d" {
		t.Fatalf("FspathJoin multi = %q, want /a/b/c/d", got)
	}
	if got := joinCanonical("a", "", "b", "c", ""); got != "a/b/c" {
		t.Fatalf("joinCanonical multi = %q, want a/b/c", got)
	}
	if RelpathIsCanonical("/a/b") || !RelpathIsCanonical("a/b") || FspathIsCanonical("a/b") || !FspathIsCanonical("/a/b") {
		t.Fatal("IsCanonical checks failed")
	}
}

func TestPublicPathHelpers(t *testing.T) {
	t.Parallel()
	if got := DirentBasename("/a/b/file.go"); got != "file.go" {
		t.Fatalf("DirentBasename = %q, want file.go", got)
	}
	if got := DirentBasename("/"); got != "" {
		t.Fatalf("DirentBasename(/) = %q, want empty", got)
	}
	if !FspathIsRoot("/") || FspathIsRoot("/a") {
		t.Fatal("FspathIsRoot failed")
	}
	if got := FspathDirname("/a/b"); got != "/a" {
		t.Fatalf("FspathDirname = %q, want /a", got)
	}
	if got := FspathBasename("/a/b"); got != "b" {
		t.Fatalf("FspathBasename = %q, want b", got)
	}
	if dir, base := FspathSplit("/a/b"); dir != "/a" || base != "b" {
		t.Fatalf("FspathSplit = (%q, %q), want (/a, b)", dir, base)
	}
	if got := FspathLongestAncestor("/a/b/c", "/a/b/d"); got != "/a/b" {
		t.Fatalf("FspathLongestAncestor = %q, want /a/b", got)
	}
	if common, rels, err := FspathCondense([]string{"/a/b", "/a/b/c", "/a/d"}, true); err != nil || common != "/a" || len(rels) != 2 || rels[0] != "b" || rels[1] != "d" {
		t.Fatalf("FspathCondense = (%q, %v, %v)", common, rels, err)
	}
	if !RelpathIsRoot("") || RelpathIsRoot("a") {
		t.Fatal("RelpathIsRoot failed")
	}
	if got := RelpathLongestAncestor("a/b/c", "a/b/d"); got != "a/b" {
		t.Fatalf("RelpathLongestAncestor = %q, want a/b", got)
	}
	if common, rels, err := RelpathCondense([]string{"a/b", "a/b/c", "a/d"}, true); err != nil || common != "a" || len(rels) != 2 || rels[0] != "b" || rels[1] != "d" {
		t.Fatalf("RelpathCondense = (%q, %v, %v)", common, rels, err)
	}
	if common, rels, err := URICondense([]string{"https://example.com/svn/a", "https://example.com/svn/a/b", "https://example.com/svn/c"}, true); err != nil || common != "https://example.com/svn" || len(rels) != 2 || rels[0] != "a" || rels[1] != "c" {
		t.Fatalf("URICondense = (%q, %v, %v)", common, rels, err)
	}
}

func BenchmarkPathHotPaths(b *testing.B) {
	b.Run("FspathCanonicalize_Canonical", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = FspathCanonicalize("/trunk/src/pkg/service/handler.go")
		}
	})
	b.Run("RelpathCanonicalize_Canonical", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = RelpathCanonicalize("trunk/src/pkg/service/handler.go")
		}
	})
	b.Run("URICanonicalize_Canonical", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = URICanonicalize("https://svn.example.com/repos/project/trunk/main.go")
		}
	})
	b.Run("URISkipAncestor", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = URISkipAncestor("https://svn.example.com/repos", "https://svn.example.com/repos/project/trunk/main.go")
		}
	})
}

func FuzzURICanonicalize(f *testing.F) {
	for _, test := range portableURICases {
		f.Add(test.input)
	}
	f.Fuzz(func(t *testing.T, value string) {
		if !IsURL(value) {
			return
		}
		canonical := URICanonicalize(value)
		if got := URICanonicalize(canonical); got != canonical {
			t.Fatalf("canonicalization is not idempotent: %q -> %q -> %q", value, canonical, got)
		}
	})
}

func FuzzRelpathAndFspathCanonicalize(f *testing.F) {
	for _, seed := range []string{
		"", "/", "//", ".", "..", "../escape", "a/b/../../c", "/trunk//file",
		"trunk/a/./b", "/\x00/bad", "\xff\xfe/invalid-utf8", "a/b/c/",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		if len(value) > 512 {
			return
		}
		rel := RelpathCanonicalize(value)
		if got := RelpathCanonicalize(rel); got != rel {
			t.Fatalf("RelpathCanonicalize not idempotent: %q -> %q -> %q", value, rel, got)
		}
		fs := FspathCanonicalize(value)
		if got := FspathCanonicalize(fs); got != fs {
			t.Fatalf("FspathCanonicalize not idempotent: %q -> %q -> %q", value, fs, got)
		}
		if !strings.HasPrefix(fs, "/") {
			t.Fatalf("FspathCanonicalize(%q) = %q missing leading slash", value, fs)
		}
		const root = "/repo"
		if joined, ok := DirentIsUnderRoot(root, value); ok {
			if joined != root && !strings.HasPrefix(joined, root+"/") {
				t.Fatalf("DirentIsUnderRoot(%q, %q) escaped root: %q", root, value, joined)
			}
		}
	})
}
