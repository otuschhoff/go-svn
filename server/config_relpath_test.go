package server

import "testing"

func TestValidRepoRelpath(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		input string
		want  bool
	}{
		{name: "simple_file", input: "authz", want: true},
		{name: "nested_path", input: "conf/authz.rules", want: true},
		{name: "deep_nested_path", input: "admin/security/svn/authz", want: true},
		{name: "fsfs_drive_like_literal", input: "C:policy", want: true},
		{name: "fsfs_backslash_literal", input: `policy\..\rules`, want: true},
		{name: "unicode_segment", input: "정책/권한", want: true},
		{name: "dot_prefixed_filename", input: ".svn-authz", want: true},
		{name: "double_dot_prefixed_filename", input: "..authz", want: true},

		{name: "empty", input: "", want: false},
		{name: "single_slash", input: "/", want: false},
		{name: "leading_slash", input: "/conf/authz", want: false},
		{name: "protocol_relative_double_slash", input: "//evil.example/authz", want: false},
		{name: "slash_backslash_prefix", input: `/\evil.example/authz`, want: false},
		{name: "trailing_slash", input: "conf/authz/", want: false},
		{name: "double_internal_slash", input: "conf//authz", want: false},
		{name: "dot_segment_only", input: ".", want: false},
		{name: "dotdot_segment_only", input: "..", want: false},
		{name: "internal_dot_segment", input: "conf/./authz", want: false},
		{name: "internal_dotdot_segment", input: "conf/../authz", want: false},
		{name: "trailing_dotdot_segment", input: "conf/..", want: false},
		{name: "nul_control_char", input: "conf/\x00authz", want: false},
		{name: "newline_control_char", input: "conf/authz\n", want: false},
		{name: "del_control_char", input: "conf/authz\x7f", want: false},
		{name: "c1_control_char", input: "conf/authz\u0085", want: false},
		{name: "invalid_utf8", input: string([]byte{'c', 'o', 'n', 'f', '/', 0xff}), want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := validRepoRelpath(tc.input); got != tc.want {
				t.Fatalf("validRepoRelpath(%q) = %v, want %v", tc.input, got, tc.want)
			}
		})
	}
}

func TestValidRepoRelpathZeroAllocs(t *testing.T) {
	inputs := []string{
		"conf/authz.rules",
		"/leading/slash",
		"//evil.example/authz",
		`/\evil.example/authz`,
		"conf/../authz",
	}
	allocs := testing.AllocsPerRun(100, func() {
		for _, in := range inputs {
			_ = validRepoRelpath(in)
		}
	})
	if allocs != 0 {
		t.Fatalf("validRepoRelpath allocs = %v, want 0", allocs)
	}
}
