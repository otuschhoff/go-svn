//go:build integration

package client_test

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/svn"
)

// libsvn_subr/xml.c:425-445,464-489 writes attributes in APR hash order.
// Sort the raw tokens only: never parse and re-encode the oracle.
var pathAttrs = regexp.MustCompile(`<path(\n   [a-z]+="[^"]*")+>`)

func orderedAttrs(data []byte) []byte {
	return pathAttrs.ReplaceAllFunc(data, func(tag []byte) []byte {
		attrs := strings.Split(string(tag[6:len(tag)-1]), "\n")
		slices.Sort(attrs)
		return []byte("<path\n" + strings.Join(attrs, "\n") + ">")
	})
}

func diffMatrix(t *testing.T, c *client.Client, tool string, auth []string, a, b client.DiffTarget, work string) {
	oracle := func(t *testing.T, flags ...string) []byte {
		args := make([]string, 0, 5+len(flags)+len(auth))
		args = append(args, "diff", "--old", a.Target, "--new", b.Target)
		args = append(args, flags...)
		args = append(args, auth...)
		cmd := exec.CommandContext(t.Context(), tool, args...) //nolint:gosec // integration test invokes local svn
		cmd.Env = append(cmd.Environ(), "LC_ALL=C")
		want, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("svn: %v %s", err, want)
		}
		return want
	}
	for _, tc := range diffCases {
		t.Run(tc.name, func(t *testing.T) {
			o := tc.options
			o.Depth = svn.DepthInfinity
			var got bytes.Buffer
			if err := c.Diff(t.Context(), a, b, &got, o); err != nil {
				t.Fatal(err)
			}
			if want := oracle(t, tc.arguments...); !bytes.Equal(want, got.Bytes()) {
				t.Errorf("got:\n%s\nsvn:\n%s", got.Bytes(), want)
			}
		})
	}
	t.Run("summary", func(t *testing.T) {
		var plain, doc bytes.Buffer
		doc.WriteString(xml.Header + "<diff>\n<paths>\n")
		err := c.DiffSummarize(t.Context(), a, b, client.DiffOptions{Depth: svn.DepthInfinity}, func(s client.DiffSummary) error {
			name := s.Path
			if a.Target != work {
				base, _, _ := strings.Cut(a.Target, "@")
				if work != "" {
					rel, relErr := filepath.Rel(work, name)
					if relErr != nil {
						return relErr
					}
					name = filepath.ToSlash(rel)
				}
				name = strings.TrimSuffix(base+"/"+name, "/.")
			}
			col, prop := s.NodeStatus, byte(' ')
			if col == 'M' && !s.TextModified {
				col = ' '
			}
			item := map[byte]string{'A': "added", 'D': "deleted", 'M': "modified", ' ': "none"}[col]
			props := "none"
			if s.PropertiesChanged {
				prop = 'M'
				props = "modified"
			}
			fmt.Fprintf(&plain, "%c%c      %s\n", col, prop, name)
			fmt.Fprintf(&doc, "<path\n   item=\"%s\"\n   props=\"%s\"\n   kind=\"%s\">", item, props, s.Kind)
			if err := xml.EscapeText(&doc, []byte(name)); err != nil {
				return err
			}
			doc.WriteString("</path>\n")
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		doc.WriteString("</paths>\n</diff>\n")
		if want := oracle(t, "--summarize"); !bytes.Equal(want, plain.Bytes()) {
			t.Errorf("got:\n%s\nsvn:\n%s", plain.Bytes(), want)
		}
		if want := oracle(t, "--summarize", "--xml"); !bytes.Equal(orderedAttrs(want), orderedAttrs(doc.Bytes())) {
			t.Errorf("got:\n%s\nsvn:\n%s", doc.Bytes(), want)
		}
	})
}
