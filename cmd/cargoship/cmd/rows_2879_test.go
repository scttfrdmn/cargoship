package cmd

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/archivefs"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// fakeRow2879 is a file name that holds a newline and the start of a row, as
// anyone who may store objects under a prefix can record one: printed as it
// is, its second half passes for another entry of the list.
const fakeRow2879 = "nl\n  [2] evil.csv\tx"

// escaped2879 is fakeRow2879 as a terminal is shown it, on one line.
const escaped2879 = `nl\n  [2] evil.csv\tx`

// assertOneRow2879 checks that out, a terminal's output, shows want, a name
// that holds "\n  [2] evil.csv", on one line, escaped, and starts no row of
// its own with the name's second half.
func assertOneRow2879(t *testing.T, out, want, what string) {
	t.Helper()
	assert.Contains(t, out, want, "%s: the name on one line, escaped", what)
	for _, l := range strings.Split(out, "\n") {
		assert.False(t, strings.HasPrefix(strings.TrimSpace(l), "[2] evil.csv"), "%s: a row of the name's own: %q", what, l)
	}
}

// shell2879 is an archive shell over a manifest that records fakeRow2879,
// its output terminal-safe, as on a terminal, or as it is, as piped.
func shell2879(t *testing.T, terminal bool) (*archiveShell, *bytes.Buffer) {
	t.Helper()
	now := time.Now()
	stage := &manifest.DVCMetadata{Stage: "train\nstage"}
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "shell-2879", Bucket: "test-bucket",
		Files: []manifest.FileEntry{
			{Path: "data/ok.csv", Size: 10, ModTime: now, S3Key: "shard-0/chunk-0.tar.zst", DVCMetadata: stage},
			{Path: "data/" + fakeRow2879, Size: 20, ModTime: now, S3Key: "shard-0/chunk\n  [3] k.tar.zst",
				DVCMetadata: stage},
			{Path: "dir\n  [4] d/f.csv", Size: 30, ModTime: now, S3Key: "shard-0/chunk-0.tar.zst"},
		}}
	m.TotalFiles = int64(len(m.Files))
	buf := new(bytes.Buffer)
	var out = termsafe.Writer(buf)
	if !terminal {
		out = buf
	}
	return &archiveShell{vfs: archivefs.New(m), se: manifest.NewSelectiveExtractor(m, &noopS3Client{}, 0),
		s3URL: "s3://test-bucket/uploads/shell-2879", in: bufio.NewScanner(strings.NewReader("")), out: out}, buf
}

// TestShell_ANewlineInANameStaysInItsRow pins #2879 in the archive shell: ls,
// find, stage and stat printed names with termsafe.String's rule, which
// keeps the newline and the tab, so a name that holds one started a row of
// its own. On a terminal each is shown on its line, escaped as termsafe.Line
// does; piped, the shell's output is data, and keeps the name's bytes.
func TestShell_ANewlineInANameStaysInItsRow(t *testing.T) {
	ctx := context.Background()
	// The names hold a newline, which the shell's prompt can't take, so
	// stage and stat are called with them.
	for _, c := range []struct {
		name string
		run  func(sh *archiveShell)
	}{
		{"ls data", func(sh *archiveShell) { sh.dispatch(ctx, "ls data") }},
		{"find data/*", func(sh *archiveShell) { sh.dispatch(ctx, "find data/*") }},
		{"stage", func(sh *archiveShell) { sh.cmdStage([]string{"train\nstage"}) }},
		{"stat", func(sh *archiveShell) { sh.cmdStat([]string{"data/" + fakeRow2879}) }},
	} {
		sh, buf := shell2879(t, true)
		c.run(sh)
		assertOneRow2879(t, buf.String(), escaped2879, c.name)
	}

	sh, buf := shell2879(t, true)
	sh.dispatch(ctx, "ls")
	assert.Contains(t, buf.String(), `  dir\n  [4] d/`, "a directory's name")
	assert.NotContains(t, buf.String(), "\n  [4] d/", "a directory's name")

	sh, buf = shell2879(t, true)
	sh.dispatch(ctx, "stage list")
	assert.Contains(t, buf.String(), `train\nstage`, "a stage's name")

	sh, buf = shell2879(t, true)
	sh.cmdStat([]string{"data/" + fakeRow2879})
	assert.Contains(t, buf.String(), `Chunk:     shard-0/chunk\n  [3] k.tar.zst`, "the chunk's key")

	sh, buf = shell2879(t, false)
	sh.dispatch(ctx, "ls data")
	assert.Contains(t, buf.String(), fakeRow2879, "piped, the name's bytes")
}

// TestDeleteAndPrunePlans_ANewlineInAKeyStaysInItsRow pins #2879 over the
// lists of keys delete and prune show before they delete, and the lists of
// what they couldn't: each key is a row, and one that holds a newline,
// which a manifest planted under the prefix may name, started a row of its
// own. On a terminal each is shown on its line, escaped; to another writer,
// as piped stdout, the key is written as it is.
func TestDeleteAndPrunePlans_ANewlineInAKeyStaysInItsRow(t *testing.T) {
	key := "p/uploads/u1/files/" + fakeRow2879
	cleaned := "a/b/uploads/u1/files/" + fakeRow2879
	writers := []struct {
		name string
		fn   func(w io.Writer)
	}{
		{"listObjectURLs", func(w io.Writer) { listObjectURLs(w, "b", []string{key}) }},
		{"printKeptPriors", func(w io.Writer) { printKeptPriors(w, []string{key}) }},
		{"printKeptAt", func(w io.Writer) { printKeptAt(w, "b", "p/files/", []string{key}, []string{"u2"}) }},
		{"printCleanedCopies", func(w io.Writer) {
			printCleanedCopies(w, "b", map[string]bool{key: false}, []string{key}, nil, "the upload", "its")
		}},
		{"printCleanedCopies kept", func(w io.Writer) {
			printCleanedCopies(w, "b", map[string]bool{key: false}, nil, []string{key}, "the upload", "its")
		}},
		{"printKeptUnderCleanedRoot", func(w io.Writer) {
			printKeptUnderCleanedRoot(w, "b", []string{"p/x/uploads/u1/" + fakeRow2879}, "u1")
		}},
		{"printDeleteKeptRooted", func(w io.Writer) {
			printDeleteKeptRooted(w, "b", []string{"p/uploads/u9/" + fakeRow2879}, func(string) string { return "p/uploads/u9/" })
		}},
		{"outsideJudgment.printKept", func(w io.Writer) { outsideJudgment{kept: [][]string{{key}}}.printKept(w, "b") }},
		{"warnUnlistedCopies", func(w io.Writer) {
			root, ok := cleanedFilesRootOf("a//b", cleaned)
			require.True(t, ok)
			warnUnlistedCopies(w, "b", "a//b", map[string]string{root: "AccessDenied"}, []string{cleaned}, "the upload's",
				"delete", "manifest")
		}},
		{"prunedOutsideJudgment.print", func(w io.Writer) {
			o := prunedObject{key: key, by: []string{"u1"}, stored: []string{key}}
			prunedOutsideJudgment{taken: []prunedObject{o}, kept: []prunedObject{o}}.print(w, "b", "")
		}},
	}
	for _, c := range writers {
		buf := new(bytes.Buffer)
		c.fn(termsafe.Writer(buf))
		assertOneRow2879(t, buf.String(), escaped2879, c.name)

		buf.Reset()
		c.fn(buf)
		assert.Contains(t, buf.String(), fakeRow2879, "%s: to another writer, the key as it is", c.name)
	}

	// Those that print to stdout, on a terminal.
	now := time.Now()
	for _, c := range []struct {
		name string
		fn   func()
	}{
		{"printKept", func() { printKept("u1", []string{key}, []string{"u2"}) }},
		{"printOpenUploads", func() {
			printOpenUploads("b", []types.MultipartUpload{{Key: aws.String(key), Initiated: aws.Time(now)}})
		}},
		{"printAbortFailures", func() { printAbortFailures([]abortFailure{{key: key, err: errors.New("denied")}}) }},
	} {
		out := captureStdout(t, func() {
			defer termsafe.Filter(os.Stdout)()
			c.fn()
		})
		assertOneRow2879(t, out, escaped2879, c.name)
	}
}
