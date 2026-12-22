package radav

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func TestFileRevsStreamsLargeDelta(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789abcdef"), (11<<20)/16+1)
	content = content[:11<<20]
	var svndiff bytes.Buffer
	writer := delta.NewSvndiffWriter(&svndiff, 1, zlib.BestSpeed)
	if _, err := delta.SendContents(content, writer); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Method == "OPTIONS" {
			response.Header().Set("SVN-Repository-Root", "/repo")
			response.Header().Set("SVN-Repository-UUID", "uuid")
			response.Header().Set("SVN-Youngest-Rev", "1")
			response.Header().Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
			return
		}
		_, _ = io.WriteString(response, `<S:file-revs-report xmlns:S="svn:"><S:file-rev path="/large" rev="1"><S:txdelta>`)
		encoder := base64.NewEncoder(base64.StdEncoding, response)
		_, _ = encoder.Write(svndiff.Bytes())
		_ = encoder.Close()
		_, _ = io.WriteString(response, `</S:txdelta></S:file-rev></S:file-revs-report>`)
	}))
	defer server.Close()
	session := openTestSession(t, server.URL+"/repo")
	var output bytes.Buffer
	err := session.GetFileRevs(context.Background(), "large", 1, 1, false, func(_ context.Context, revision ra.FileRevision) error {
		if revision.Delta == nil {
			t.Fatal("missing delta")
		}
		_, err := delta.Apply(nil, &output, revision.Delta, nil)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(output.Bytes(), content) {
		t.Fatalf("content length=%d, want %d", output.Len(), len(content))
	}
}

func TestDecodeFileRevisionsHandlerEOF(t *testing.T) {
	const report = `<S:file-revs-report xmlns:S="svn:" xmlns:X="other">
		<S:file-rev rev="1">
			<X:extension><S:merged-revision/></X:extension>
			<S:set-prop name="p" encoding="base64">YQ==</S:set-prop>
			<S:txdelta>U1ZOAA==</S:txdelta>
		</S:file-rev>
		<S:file-rev rev="2"/>
	</S:file-revs-report>`
	var revisions []svn.Revnum
	err := decodeFileRevisions(t.Context(), xml.NewDecoder(strings.NewReader(report)), func(_ context.Context, revision ra.FileRevision) error {
		revisions = append(revisions, revision.Revision)
		if revision.Revision == 2 {
			return io.EOF
		}
		if revision.Merged || revision.Delta == nil || string(revision.PropDiffs["p"]) != "a" {
			t.Fatalf("unexpected revision: %#v", revision)
		}
		return nil
	})
	if err != io.EOF { //nolint:errorlint // A handler's EOF must be returned by identity, not mistaken for the end of the XML stream.
		t.Fatalf("handler error = %v, want io.EOF", err)
	}
	if !slices.Equal(revisions, []svn.Revnum{1, 2}) {
		t.Fatalf("revisions = %v, want [1 2]", revisions)
	}
}

func TestDecodeFileRevisionsInvalidDelta(t *testing.T) {
	const report = `<S:file-rev xmlns:S="svn:" rev="1"><S:txdelta>invalid</S:txdelta></S:file-rev>`
	if err := decodeFileRevisions(t.Context(), xml.NewDecoder(strings.NewReader(report)), nil); err != nil {
		t.Fatalf("skip delta without handler: %v", err)
	}
	err := decodeFileRevisions(t.Context(), xml.NewDecoder(strings.NewReader(report)), func(context.Context, ra.FileRevision) error {
		t.Fatal("delivered invalid delta")
		return nil
	})
	if !errors.Is(err, svn.ErrRADAVMalformedData) || !errors.Is(err, svn.ErrSvndiffInvalidHeader) {
		t.Fatalf("invalid delta error: %v", err)
	}
}

func TestReportRejectsExcessiveXMLNesting(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Method == "OPTIONS" {
			response.Header().Set("SVN-Repository-Root", "/repo")
			response.Header().Set("SVN-Repository-UUID", "uuid")
			response.Header().Set("SVN-Youngest-Rev", "1")
			response.Header().Set("SVN-Rev-Root-Stub", "/repo/!svn/rvr")
			return
		}
		_, _ = io.WriteString(response, strings.Repeat("<a>", 10_001)+strings.Repeat("</a>", 10_001))
	}))
	defer server.Close()
	session := openTestSession(t, server.URL+"/repo")
	if _, err := session.DatedRevision(context.Background(), time.Now()); err == nil {
		t.Fatal("deeply nested response was accepted")
	}
}

func FuzzMultistatusXML(fuzzer *testing.F) {
	fuzzer.Add([]byte(multistatusXML(propResponseXML("/repo", `<D:version-name>1</D:version-name>`))))
	fuzzer.Add([]byte(`<D:multistatus xmlns:D="DAV:"><D:response>`))
	fuzzer.Fuzz(func(_ *testing.T, data []byte) {
		var response multistatus
		_ = xml.Unmarshal(data, &response)
		for _, item := range response.Responses {
			_, _ = versionedProps(successfulProperties(item))
		}
	})
}
