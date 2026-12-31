package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// heartbeat3054 serves one writer heartbeat, whatever key is asked for.
type heartbeat3054 struct{ body []byte }

func (h heartbeat3054) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(h.body)), LastModified: aws.Time(time.Now())}, nil
}

func (heartbeat3054) ListObjectsV2(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	return &s3.ListObjectsV2Output{}, nil
}

// TestDeleteRows_AnIDReadFromS3StaysOnItsLine pins #3054. delete names
// upload IDs, keys and paths it read from a manifest, a listing or a fleet
// writer's heartbeat, and anyone who may store objects under the prefix can
// plant one that holds a newline. Each is written on the line that names it,
// as #3008's printers write theirs: escaped on a terminal's stdout and in an
// error, which stderr, always filtered, shows, and as it is on piped stdout.
func TestDeleteRows_AnIDReadFromS3StaysOnItsLine(t *testing.T) {
	id := func(p string) string { return p + "-" + fakeRow2879 }
	esc := func(p string) string { return p + "-" + escaped2879 }
	key := "p/uploads/u/" + fakeRow2879
	guard := &deleteGuard{
		deps: []string{id("dep")}, refs: []string{id("ref")}, interrupted: []string{id("dep")},
		unreadable: []unreadableManifest{{UploadID: id("bad"), Err: errors.New("read " + fakeRow2879)}},
	}

	t.Run("the guard's report", func(t *testing.T) {
		out := terminalStdout3008(t, func() { guard.report("u", guardOverrides{}) })
		assertOneRow2879(t, out, escaped2879, "the guard's report")
		for _, row := range []string{
			"\n   " + esc("bad") + " (read " + escaped2879 + ")\n",
			"\n   " + esc("dep") + "\n",
			"\n   " + esc("ref") + "\n",
			"   Interrupted:      " + esc("dep") + " (",
		} {
			assert.Contains(t, out, row)
		}
		piped := captureStdout(t, func() { guard.report("u", guardOverrides{}) })
		assert.Contains(t, piped, id("dep"), "piped stdout keeps the ID's bytes")
	})

	now := time.Now()
	status, err := json.Marshal(fleet.WriterStatus{Floor: floor.Mark, Hostname: id("host"), UpdatedAt: now.Add(-time.Minute),
		Sources: []fleet.SourceStatus{{Path: "/src/" + fakeRow2879, HeadUploadID: "u"}}})
	require.NoError(t, err)
	toWriter := []struct {
		site  string
		print func(w io.Writer)
		rows  []string // as a terminal shows them
	}{
		{"a copy's notice", func(w io.Writer) {
			printRelocated(w, "u", "p", &manifest.Manifest{UploadID: id("orig"), Prefix: "/p"})
		}, []string{`and upload ` + esc("orig") + `, but it was read from "p"`}},
		{"an interrupted copy's plan", func(w io.Writer) {
			_, _ = io.WriteString(w, "Will delete interrupted upload: u"+partialCopiedFrom(w, id("orig"), "u")+"\n")
		}, []string{"copied or moved from upload " + esc("orig") + ", which"}},
		{"the objects other uploads name", func(w io.Writer) {
			printKeptAt(w, "b", "p/files/", []string{"p/files/a"}, []string{id("by")})
		}, []string{"that other uploads name (" + esc("by") + ")"}},
		{"the files a prune before v0.52.0 merged", func(w io.Writer) {
			_ = printKeptMergedFiles(w, "b", "x//y", []string{"x/y/uploads/" + id("v") + "/files/a"},
				func(string) bool { return true })
		}, []string{" of upload " + esc("v") + ", which", "     - s3://b/x/y/uploads/" + esc("v") + "/files/a\n"}},
		{"a fleet writer's heartbeat", func(w io.Writer) {
			_, _ = io.WriteString(w, liveWriterWarning(context.Background(), w, heartbeat3054{status}, "b",
				"base/writers/w1", "u", now))
		}, []string{"(host " + esc("host") + ")", "backup of /src/" + escaped2879 + ".\n"}},
	}
	for _, tc := range toWriter {
		t.Run(tc.site, func(t *testing.T) {
			var out bytes.Buffer
			tw := termsafe.Writer(&out)
			tc.print(tw)
			require.NoError(t, termsafe.Flush(tw))
			assertOneRow2879(t, out.String(), escaped2879, tc.site)
			for _, row := range tc.rows {
				assert.Contains(t, out.String(), row)
			}

			out.Reset()
			tc.print(&out)
			assert.Contains(t, out.String(), fakeRow2879, "piped stdout keeps the name's bytes")
		})
	}

	t.Run("printKept, on stdout", func(t *testing.T) {
		out := terminalStdout3008(t, func() { printKept("u", []string{"k"}, []string{id("by")}) })
		assertOneRow2879(t, out, escaped2879, "printKept")
		assert.Contains(t, out, "that other uploads name ("+esc("by")+")")
	})

	mismatch := &manifest.UploadIDMismatchError{Requested: "c", Recorded: id("orig")}
	failed := &deleteEndpoint{answer: func([]string) string {
		return "<Error><Key>" + key + "</Key><Code>AccessDenied</Code><Message>Access Denied</Message></Error>"
	}}
	refusals := []struct {
		site   string
		refuse func() error
		rows   []string // as stderr shows them
	}{
		{"the guard's refusal of dependents", func() error { return guard.refusal("u", guardOverrides{}) },
			[]string{"(" + esc("dep") + ", " + esc("ref") + ")", "partial manifest only: " + esc("dep") + ")"}},
		{"the guard's refusal of unreadable manifests", func() error {
			return guard.refusal("u", guardOverrides{dependents: true})
		}, []string{"(" + esc("bad") + " (read " + escaped2879 + "));"}},
		{"prune's refusal of partial manifests it can't read", func() error {
			return unreadablePartialsRefusal("b", "p", []unreadableManifest{
				{UploadID: id("c1"), Err: mismatch, Prefix: "/p"},
				{UploadID: id("c2"), Err: mismatch, Prefix: "p"},
				{UploadID: id("c3"), Err: errors.New("read " + fakeRow2879)},
			})
		}, []string{
			"\n  - " + esc("c1") + ": its partial manifest records upload " + esc("orig") + " and the prefix \"/p\", " +
				"so it is a copy of upload " + esc("orig") + ",",
			"under s3://b//p/uploads/" + esc("orig") + "/, where",
			"delete the objects under s3://b/p/uploads/" + esc("c1") + "/.",
			"the delete of upload " + esc("orig") + " there",
			"\n  - " + esc("c2") + ": its partial manifest records upload " + esc("orig") + ", so",
			"`cargoship delete 's3://b/p/uploads/" + esc("c2") + "' --allow-relocated`",
			"\n  - " + esc("c3") + ": read " + escaped2879 + ". Fix",
		}},
		{"delete's refusal of a copy of an interrupted upload", func() error {
			return rootedCopyRefusal("b", "p", "c", &manifest.Manifest{UploadID: id("orig"), Prefix: "/p"})
		}, []string{
			"so it is a copy of upload " + esc("orig") + ", and",
			"under s3://b//p/uploads/" + esc("orig") + "/, where",
			"the delete of upload " + esc("orig") + " there",
		}},
		{"delete's refusal of an earlier release's chunk keys", func() error {
			return containment{derived: map[string]bool{key: true}}.derivedRefusal("b", "u", []string{key}, false)
		}, []string{"\n  - s3://b/" + "p/uploads/u/" + escaped2879}},
		{"delete's refusal of objects outside the upload", func() error {
			return outsideJudgment{refused: [][]string{{key}}}.refusal("b", "u")
		}, []string{"\n  - s3://b/" + "p/uploads/u/" + escaped2879}},
		{"delete's refusal of a multipart upload still running", func() error {
			return (&openUploads{active: now, now: now, activeKey: key}).refusal("b", "u")
		}, []string{"a multipart upload at s3://b/p/uploads/u/" + escaped2879 + " received"}},
		{"the objects S3 didn't delete", func() error {
			_, _, err := deleteS3ObjectsConfirmed(context.Background(), failed.client(t), "b", []string{key})
			return err
		}, []string{"failed to delete: p/uploads/u/" + escaped2879 + ": Access Denied"}},
	}
	for _, tc := range refusals {
		t.Run(tc.site, func(t *testing.T) {
			err := func() error {
				defer termsafe.Filter(os.Stderr)()
				return tc.refuse()
			}()
			require.Error(t, err)
			msg := err.Error()
			assertOneRow2879(t, msg, escaped2879, tc.site)
			assert.NotContains(t, msg, fakeRow2879, "each name escaped, wherever it is named")
			for _, row := range tc.rows {
				assert.Contains(t, msg, row)
			}
			assert.Contains(t, tc.refuse().Error(), fakeRow2879, "an unfiltered stderr keeps the name's bytes")
		})
	}

	t.Run("an error that names an interrupted copy", func(t *testing.T) {
		defer termsafe.Filter(os.Stderr)()
		assert.Equal(t, " (its partial manifest was copied or moved from upload "+esc("orig")+", which is not touched)",
			partialCopiedFrom(termsafe.Stderr(), id("orig"), "u"))
	})
	assert.True(t, strings.Contains(unreadableSummaryFor(nil, guard.unreadable), fakeRow2879), "a writer that isn't terminal-safe")
}
