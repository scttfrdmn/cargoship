package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// terminalStdout3008 runs print with stdout terminal-safe, as main makes it
// on a terminal (termsafe.Filter), and returns what it wrote there.
func terminalStdout3008(t *testing.T, print func()) string {
	t.Helper()
	return captureStdout(t, func() {
		defer termsafe.Filter(os.Stdout)()
		print()
	})
}

// objects3008 serves each key's bytes, and NoSuchKey for any other.
type objects3008 map[string][]byte

func (o objects3008) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	b, ok := o[aws.ToString(in.Key)]
	if !ok {
		return nil, &types.NoSuchKey{Message: aws.String("The specified key does not exist.")}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(b)), ContentLength: aws.Int64(int64(len(b)))}, nil
}

// TestPrinters_ANewlineInANameStaysInItsRow pins #3008, the rows #2938 didn't
// reach. Each printed a path, a key or a copy as it is, so a newline in one
// started a row of its own: restore's copies left out and its older names
// kept out (the two the issue's scratch test saw), the paths a backslash
// was read in, download's --verbose list and dry-run plan, restore jobs
// list's sources and files, and verify --deep's rows of chunks, files, and
// files a balance moved. Each is now on one line, escaped, where the output
// is terminal-safe, and as it is to piped stdout, which is data (#2815).
func TestPrinters_ANewlineInANameStaysInItsRow(t *testing.T) {
	name := "/src/" + fakeRow2879
	toWriter := []struct {
		site  string
		print func(w io.Writer)
	}{
		{"restore's copies left out", func(w io.Writer) {
			printCopies(w, &manifest.RestoreStats{CopiesLeftOut: 1, Copies: []string{name}})
		}},
		{"restore's older names kept out", func(w io.Writer) {
			printSupersededTo(w, &manifest.RestoreStats{Superseded: 1, SupersededPaths: []string{name}})
		}},
		{"a path a backslash was read in", func(w io.Writer) { printSlashed(w, "Restored", []string{name}) }},
		{"download --verbose's list", func(w io.Writer) {
			printDownloadList(w, "   ", []manifest.FileEntry{{Path: name, Size: 4}})
		}},
		{"verify --deep's files a balance moved", func(w io.Writer) {
			printMovedRows(w, &manifest.RebalanceCheckResult{
				Misbalanced:     []manifest.MovedFile{{Path: name, Key: "k", Why: "w"}},
				Unresolved:      []manifest.MovedFile{{Path: "/a", Key: name, Why: "w"}},
				OrderUnknown:    []manifest.MovedFile{{Path: name, Key: "k", Why: "w"}},
				ArchivedBackups: []string{name},
			}, true)
		}},
	}
	for _, tc := range toWriter {
		t.Run(tc.site, func(t *testing.T) {
			var out bytes.Buffer
			tw := termsafe.Writer(&out)
			tc.print(tw)
			require.NoError(t, termsafe.Flush(tw))
			assertOneRow2879(t, out.String(), escaped2879, tc.site)

			out.Reset()
			tc.print(&out)
			assert.Contains(t, out.String(), fakeRow2879, "piped stdout keeps the name's bytes")
		})
	}

	t.Run("download's dry-run plan", func(t *testing.T) {
		m := &manifest.Manifest{Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: "uploads/u/" + fakeRow2879}}}
		chunkFiles := map[string][]manifest.FileEntry{"uploads/u/" + fakeRow2879: {{Path: name, Size: 4}}}
		direct := []manifest.FileEntry{{Path: name + "-direct", Size: 4}}
		out := terminalStdout3008(t, func() { printDownloadPlan(m, "b", chunkFiles, direct) })
		assertOneRow2879(t, out, escaped2879, "download's dry-run plan")
		assert.Equal(t, 3, strings.Count(out, escaped2879), "the chunk's key and both files")
	})

	t.Run("restore jobs list", func(t *testing.T) {
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		store, err := restore.NewDefaultStore()
		require.NoError(t, err)
		_, err = store.NewJob("s3://b/p/uploads/"+fakeRow2879, t.TempDir(), "us-east-1", "Standard", 7, "b", nil,
			restore.SelectionCriteria{FilePaths: []string{name}, DVCStage: fakeRow2879, GitCommit: fakeRow2879}, 0)
		require.NoError(t, err)
		cmd := newRestoreJobsListCmd()
		out := terminalStdout3008(t, func() { require.NoError(t, cmd.RunE(cmd, nil)) })
		assertOneRow2879(t, out, escaped2879, "restore jobs list")
		assert.Equal(t, 4, strings.Count(out, escaped2879), "the source, stage, commit and file")
	})

	t.Run("verify --deep's rows", func(t *testing.T) {
		mod := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
		gone, frozen := "uploads/u/"+fakeRow2879+".tar.zst", "uploads/u/frozen-"+fakeRow2879+".tar.zst"
		sum := sha256.Sum256([]byte("x"))
		m := &manifest.Manifest{UploadID: "u", Bucket: "b", ChecksumAlgorithm: manifest.ChecksumAlgorithmSHA256,
			Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: gone, Checksum: "00"}, {ID: 1, S3Key: frozen, Checksum: "00"}},
			Files: []manifest.FileEntry{
				{Path: name, S3Key: gone, Size: 1, ModTime: mod},
				{Path: name + "-frozen", S3Key: frozen, ChunkID: 1, Size: 1, ModTime: mod},
				{Path: name + "-direct", S3Key: "uploads/u/direct", Size: 1, Checksum: strings.Repeat("0", 64), ModTime: mod},
				{Path: name + "-ok", S3Key: "uploads/u/ok", Size: 1, Checksum: hex.EncodeToString(sum[:]), ModTime: mod},
			}}
		dl := frozen3008{objects3008{"uploads/u/direct": []byte("x"), "uploads/u/ok": []byte("x")}, frozen}
		out := terminalStdout3008(t, func() { _ = runDeepVerify(context.Background(), dl, nil, m, "b", "", true) })
		assertOneRow2879(t, out, escaped2879, "verify --deep's rows")
		for _, row := range []string{
			"✗ chunk 0 MISSING: uploads/u/" + escaped2879,
			"✗ /src/" + escaped2879 + " MISSING: chunk uploads/u/" + escaped2879,
			"⏸ /src/" + escaped2879 + "-frozen ARCHIVED: ",
			"✗ /src/" + escaped2879 + "-direct CORRUPTED: ",
			"✓ /src/" + escaped2879 + "-ok\n",
			"frozen-" + escaped2879 + ".tar.zst", // in the chunk ARCHIVED row, as its error names it
		} {
			assert.Contains(t, out, row)
		}
	})
}

// frozen3008 answers a GetObject of its key as S3 does for an unrestored
// GLACIER object, and serves the others from objects3008.
type frozen3008 struct {
	objects3008
	key string
}

func (f frozen3008) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if aws.ToString(in.Key) == f.key {
		return glacierDownloader{}.GetObject(ctx, in, opts...)
	}
	return f.objects3008.GetObject(ctx, in, opts...)
}
