package main

import (
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestClassifyMergeSources(t *testing.T) {
	t.Chdir(t.TempDir())
	ranges := []svn.RevisionRange{{}}
	for _, tt := range []struct {
		args   string
		ranges []svn.RevisionRange
		two    bool
		want   string // a part of the error
	}{
		{"file:///r/a .", nil, false, ""},
		{"file:///r/a file:///r/b", nil, true, ""},
		{"a@1 b@2 .", nil, true, ""},
		{"a .", ranges, false, ""},
		{"a .", nil, false, "Invalid merge source 'a'"},
		{"a@1 .", nil, false, "Invalid merge source '.'"},
		{"a@BASE b@1", nil, false, "Invalid merge source 'a'"},
		{"file:///r/a b .", nil, false, "Invalid merge source 'b'"},
		{"file:///r/a b@1 .", nil, false, "must both be either paths or URLs"},
		{"file:///r/a file:///r/b", ranges, false, "a revision range with two URLs"},
		{"file:///r/a none", nil, false, "was not found"},
	} {
		two, err := classifyMergeSources(strings.Fields(tt.args), tt.ranges)
		if two != tt.two || (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: two=%v err=%v, want two=%v %q", tt.args, two, err, tt.two, tt.want)
		}
	}
}
