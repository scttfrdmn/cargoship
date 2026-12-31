//go:build integration

package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// genFile describes one planted file, with the SHA-256 of the exact bytes
// written so we can assert byte-identity after restore.
type genFile struct {
	relPath string
	base    string
	sum     string
	size    int
}

// TestRoundTripProperty is the whole-pipeline integrity invariant (#270 leg 3):
//
//	for any source tree:  upload → download → restore  ⇒  every file is
//	byte-identical to the original (same SHA-256), at the path relative to
//	the upload root it had, none missing or extra.
//
// It plants a deliberately hostile corpus — empty files, a large file, deep
// nesting, unicode/spaces/dotfiles in names, and both highly-compressible and
// incompressible content (the compressible case exposed the #275 tail-
// truncation bug) — and files of one size that share a basename at several
// depths, so a restore that flattens or swaps them fails (#3121). It runs the
// REAL pipeline against the emulator and restores through the REAL
// SelectiveExtractor.BatchRestore, exercising the true upload/restore path end
// to end: every file, as `restore --all` names them, and then a few, as
// `restore --file` does.
//
// Two sub-tests cover both storage paths the pipeline can choose: a small
// corpus (average file < threshold → direct upload, TotalChunks == 0) and a
// large corpus (→ chunked tar.zst objects). The invariant must hold for both.
func TestRoundTripProperty(t *testing.T) {
	cases := []struct {
		name        string
		baseSize    int // size floor applied to every corpus file
		wantChunked bool
	}{
		// Tiny files → average below the 5MB threshold → direct upload.
		{"direct_upload", 0, false},
		// Every file padded to ≥6MB → average above threshold → chunked
		// tar.zst objects (mirrors manifest_integration_test.go's sizing).
		{"chunked_upload", 6 * 1024 * 1024, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runRoundTrip(t, tc.baseSize, tc.wantChunked)
		})
	}
}

func runRoundTrip(t *testing.T, baseSize int, wantChunked bool) {
	bucket := os.Getenv("CARGOSHIP_TEST_BUCKET")
	if bucket == "" {
		bucket = "cargoship-pipeline-test"
	}
	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-east-1"
	}

	cfg, err := config.LoadDefaultConfig(context.Background(), config.WithRegion(region))
	require.NoError(t, err)
	var s3Opts []func(*s3.Options)
	if substrateURL != "" {
		s3Opts = append(s3Opts, func(o *s3.Options) { o.UsePathStyle = true })
	}
	s3Client := s3.NewFromConfig(cfg, s3Opts...)
	ctx := context.Background()

	rng := rand.New(rand.NewSource(0xCA6005417))
	srcDir := t.TempDir()
	corpus := plantHostileCorpus(t, srcDir, rng, baseSize)
	require.NotEmpty(t, corpus)
	corpus = append(corpus, plantSharedBasenames(t, srcDir, rng, baseSize)...)

	testPrefix := fmt.Sprintf("roundtrip-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("%d-rt", time.Now().UnixNano())
	pc := &PipelineConfig{
		ScannerWorkers: 2, ArchiverWorkers: 4, UploaderWorkers: 2,
		S3Bucket: bucket, S3Prefix: testPrefix, S3Region: region,
		UseRealS3: true, S3Client: s3Client, S3PartSize: 5 * 1024 * 1024,
		EnableManifest: true, SourcePath: srcDir, UploadID: uploadID,
		EnableMultiPrefix: true, ShardCount: 4, FileChecksums: true,
	}

	p, err := NewPipeline(pc)
	require.NoError(t, err)
	result, err := runClosed(ctx, p, srcDir)
	require.NoError(t, err)
	require.True(t, result.Success, "upload should succeed")

	// Download + parse the manifest.
	manifestKey := fmt.Sprintf("%s/uploads/%s/manifest.json.gz", testPrefix, uploadID)
	obj, err := s3Client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(manifestKey)})
	require.NoError(t, err, "manifest should be uploaded")
	mBytes, err := readAll(obj.Body)
	require.NoError(t, err)
	_ = obj.Body.Close()
	m, err := manifest.FromJSONCompressed(mBytes)
	require.NoError(t, err)

	require.Equal(t, int64(len(corpus)), m.TotalFiles, "manifest file count should match corpus")
	t.Logf("mode: TotalChunks=%d, files=%d (baseSize=%d bytes)", m.TotalChunks, m.TotalFiles, baseSize)
	// Confirm we actually exercised the intended storage path, so this test
	// keeps covering BOTH direct and chunked restore if thresholds change.
	if wantChunked {
		require.Greater(t, m.TotalChunks, 0, "expected chunked upload but got direct (TotalChunks=0)")
	} else {
		require.Equal(t, 0, m.TotalChunks, "expected direct upload but got chunked")
	}

	// The path each file is recorded at, and (#987) the MD5 for DVC, keyed by
	// source-relative path.
	recorded := map[string]string{}
	contentHash := map[string]string{}
	for _, f := range m.Files {
		rel := filepath.ToSlash(manifest.RelativeToSource(m.SourcePath, f.Path))
		recorded[rel] = f.Path
		contentHash[rel] = f.ContentHash
	}

	// Restore every file via the real BatchRestore path (handles both direct
	// and chunked manifests), naming each by the path the manifest records,
	// as `restore --all` does. The default layout is relative to the upload
	// root, whatever the mode.
	all := make([]string, 0, len(m.Files))
	for _, f := range m.Files {
		all = append(all, f.Path)
	}
	se := manifest.NewSelectiveExtractor(m, s3Client, 0)
	totalBytes := restoreAndCheck(t, ctx, se, se.DistinctTargets(all), corpus, contentHash, "full restore", true)
	t.Logf("round-trip OK: %d files byte-identical across upload→restore, each at its own path", len(corpus))

	// A selective restore writes the files it names at the same paths, and
	// nothing else: not the files that share their basenames. They are named
	// as `restore --file` takes them, by recorded path, or by a path suffix
	// only one file has.
	selected := []struct {
		rel    string
		target string
	}{
		{"dup.txt", recorded["dup.txt"]},
		{"a/dup.txt", recorded["a/dup.txt"]},
		{"a/b/c/dup.txt", "a/b/c/dup.txt"},
		{"nested/a/b/c/deep.txt", "nested/a/b/c/deep.txt"},
		{"same/same", recorded["same/same"]},
	}
	byRel := map[string]genFile{}
	for _, f := range corpus {
		byRel[f.relPath] = f
	}
	var targets []string
	var want []genFile
	for _, s := range selected {
		f, ok := byRel[s.rel]
		require.True(t, ok, "the corpus plants %s", s.rel)
		require.NotEmpty(t, s.target, "the manifest records %s", s.rel)
		targets = append(targets, s.target)
		want = append(want, f)
	}
	se = manifest.NewSelectiveExtractor(m, s3Client, 0)
	restoreAndCheck(t, ctx, se, targets, want, contentHash, "selective restore", false)

	// Emit a machine-readable evidence marker so the per-release verification
	// report (scripts/ci/verification-report.sh, #270 leg 3 / sub-issue #5) can
	// state concrete numbers — files, bytes, and which storage path ran — rather
	// than just "the suite passed". One line per sub-test; the report sums them.
	mode := "direct"
	if wantChunked {
		mode = "chunked"
	}
	t.Logf("VERIFICATION_EVIDENCE mode=%s files=%d bytes=%d chunked=%t", mode, len(corpus), totalBytes, wantChunked)
}

// restoreAndCheck restores targets into a new directory with se and asserts
// that exactly the files of want are there, each at its relPath with its own
// bytes and the MD5 the manifest records (contentHash, by relative path), and
// nothing else. It returns the bytes restored.
//
// counted is whether a file that differs is said with the marker
// scripts/ci/verification-report.sh counts, "BYTE MISMATCH after round-trip
// for <path>", which it takes as one file of the sub-test's corpus. Only the
// full restore says it: the selective restore compares some of the same
// files again, so it says "selective restore: mismatch for <path>", and a
// file that differs is counted once (#3178 review).
func restoreAndCheck(t *testing.T, ctx context.Context, se *manifest.SelectiveExtractor, targets []string,
	want []genFile, contentHash map[string]string, label string, counted bool) int {
	t.Helper()
	outDir := t.TempDir()
	stats, err := se.BatchRestore(ctx, targets, outDir)
	require.NoError(t, err, "%s", label)
	require.Equal(t, int64(len(want)), stats.Restored, "%s: every file should restore (failed=%d)", label, stats.Failed)
	require.Zero(t, stats.Failed, "%s", label)

	restored := indexFilesByRel(t, outDir)
	wantRel := make([]string, 0, len(want))
	for _, f := range want {
		wantRel = append(wantRel, f.relPath)
	}
	gotRel := make([]string, 0, len(restored))
	for rel := range restored {
		gotRel = append(gotRel, rel)
	}
	require.ElementsMatch(t, wantRel, gotRel,
		"%s: the restored files are exactly the files named, each at its path relative to the upload root", label)

	mismatch := "%s: mismatch for %s (integrity invariant failed)"
	if counted {
		mismatch = "%s: BYTE MISMATCH after round-trip for %s (integrity invariant failed)"
	}
	var total int
	for _, f := range want {
		got, err := os.ReadFile(restored[f.relPath])
		require.NoError(t, err)
		assert.Equal(t, f.size, len(got), "%s: size of %s", label, f.relPath)
		assert.Equal(t, f.sum, sha256hex(got), mismatch, label, f.relPath)
		assert.Equal(t, md5Hex(got), contentHash[f.relPath], "%s: recorded MD5 of %s", label, f.relPath)
		total += f.size
	}
	return total
}

// indexFilesByRel walks dir and maps the slash-separated path, relative to
// dir, of everything in it that isn't a directory to its full path. Anything
// there that isn't a regular file fails the test.
func indexFilesByRel(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		require.True(t, d.Type().IsRegular(), "%s is a regular file", rel)
		out[filepath.ToSlash(rel)] = path
		return nil
	}))
	return out
}

// plantSharedBasenames writes, under root, files of one size that share a
// basename at several depths, under two directories of one name, and a file
// named as its directory is, each with its own random bytes, and returns
// them. A restore that wrote any of them by basename, or swapped two, fails
// on them (#3121). Some share the basename of a plantHostileCorpus file
// (deep.txt). baseSize is plantHostileCorpus's size floor.
func plantSharedBasenames(t *testing.T, root string, rng *rand.Rand, baseSize int) []genFile {
	t.Helper()
	size := 1500
	if baseSize > size {
		size = baseSize
	}
	var out []genFile
	for _, rel := range []string{
		"dup.txt", "a/dup.txt", "a/b/dup.txt", "a/b/c/dup.txt", "x/a/dup.txt",
		"deep.txt", "nested/deep.txt", "same/same",
	} {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0755))
		content := make([]byte, size)
		_, _ = rng.Read(content)
		require.NoError(t, os.WriteFile(abs, content, 0644))
		out = append(out, genFile{relPath: rel, base: filepath.Base(filepath.FromSlash(rel)), sum: sha256hex(content), size: size})
	}
	return out
}

// indexFilesByBase walks dir and maps each regular file's basename to its full
// path. Its callers' corpora have unique basenames: one that doesn't loses
// all but one file of a basename.
func indexFilesByBase(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			out[filepath.Base(path)] = path
		}
		return nil
	}))
	return out
}

// plantHostileCorpus writes a deliberately awkward set of files under root with
// unique basenames, as some of its callers find a restored file by basename
// (indexFilesByBase), and returns their paths + content hashes. A restore
// writes each at its path relative to the upload root (TestRoundTripProperty
// proves it with plantSharedBasenames). baseSize is a per-file size floor: 0 keeps the tiny/edge
// sizes (→ direct upload); a large floor pads every file above it so the
// average clears the direct-upload threshold (→ chunked upload). Files with an
// intrinsic size above the floor keep it.
func plantHostileCorpus(t *testing.T, root string, rng *rand.Rand, baseSize int) []genFile {
	t.Helper()
	specs := []struct {
		rel  string
		size int
		mode string // "zero", "random", "compressible"
	}{
		{"empty.dat", 0, "zero"},
		{"one-byte.dat", 1, "random"},
		{"small.txt", 4096, "compressible"},
		{"incompressible.bin", 512 * 1024, "random"},
		{"large-compressible.log", 512 * 1024, "compressible"}, // the #275 case
		{"nested/a/b/c/deep.txt", 2048, "compressible"},
		{"unicode/日本語/файл.dat", 1024, "random"},
		{"has spaces/my file (1).txt", 512, "compressible"},
		{"dir/.hidden", 256, "random"},
		{"dir2/UPPER.DAT", 3000, "random"},
	}

	seenBase := map[string]bool{}
	var out []genFile
	for _, s := range specs {
		base := filepath.Base(filepath.FromSlash(s.rel))
		require.False(t, seenBase[base], "corpus basenames must be unique for callers that find a file by basename: %s", base)
		seenBase[base] = true

		abs := filepath.Join(root, filepath.FromSlash(s.rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0755))

		size := s.size
		if baseSize > size {
			size = baseSize // pad up to steer toward chunked upload
		}
		content := make([]byte, size)
		switch s.mode {
		case "zero":
			// zeros
		case "random":
			_, _ = rng.Read(content)
		case "compressible":
			pattern := []byte("cargoship-roundtrip-")
			for i := range content {
				content[i] = pattern[i%len(pattern)]
			}
		}
		require.NoError(t, os.WriteFile(abs, content, 0644))
		out = append(out, genFile{relPath: s.rel, base: base, sum: sha256hex(content), size: size})
	}
	return out
}

func sha256hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
