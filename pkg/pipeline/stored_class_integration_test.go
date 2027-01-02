//go:build integration

package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// autoTierSelector is --auto-tier's selector with the CLI's default thresholds.
func autoTierSelector() *StorageTierSelector {
	return &StorageTierSelector{Enabled: true, DefaultClass: types.StorageClassStandard,
		HotDays: 30, ColdDays: 90, ArchiveDays: 180, FallbackToMtime: true}
}

// classesUnder reads the class of every data object under the upload, from S3.
func classesUnder(t *testing.T, f *modeFixture, prefix, uploadID string) map[types.StorageClass]ClassTotal {
	t.Helper()
	base := manifest.UploadKey(prefix, uploadID, "")
	out, err := f.plain.ListObjectsV2(f.ctx, &s3.ListObjectsV2Input{Bucket: aws.String(f.bucket), Prefix: aws.String(base)})
	require.NoError(t, err)
	got := map[types.StorageClass]ClassTotal{}
	for _, o := range out.Contents {
		key := aws.ToString(o.Key)
		t.Cleanup(func() {
			_, _ = f.plain.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(key)})
		})
		if !strings.Contains(strings.TrimPrefix(key, base), "/") { // a manifest, beside files/ and shard-N/
			continue
		}
		h, err := f.plain.HeadObject(f.ctx, &s3.HeadObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(key)})
		require.NoError(t, err, key)
		class := h.StorageClass
		if class == "" {
			class = types.StorageClassStandard // S3 omits the header for STANDARD
		}
		c := got[class]
		c.Objects++
		got[class] = c
	}
	return got
}

// objectsOnly keeps each class's object count, for comparing with S3.
func objectsOnly(in map[types.StorageClass]ClassTotal) map[types.StorageClass]int64 {
	out := make(map[types.StorageClass]int64, len(in))
	for c, t := range in {
		out[c] = t.Objects
	}
	return out
}

// TestUpload_ResultCountsEachClass pins the pipeline half of #1497: Result
// says what the run stored in each storage class, as S3 has it, so the budget
// ledger can price each class at its own rate. Direct objects count their
// files' bytes.
func TestUpload_ResultCountsEachClass(t *testing.T) {
	for _, tc := range []struct {
		name     string
		direct   bool
		strategy string
	}{
		{"direct", true, ""},
		{"chunked tier-aware", false, "tier-aware"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newModeFixture(t)
			src := t.TempDir()
			ages := map[string]time.Duration{
				"archive.dat": 400 * 24 * time.Hour, "cold.dat": 120 * 24 * time.Hour,
				"warm.dat": 45 * 24 * time.Hour, "hot.dat": time.Hour,
			}
			sizes := map[types.StorageClass]int64{}
			want := map[string]types.StorageClass{
				"archive.dat": types.StorageClassDeepArchive, "cold.dat": types.StorageClassGlacier,
				"warm.dat": types.StorageClassStandardIa, "hot.dat": types.StorageClassStandard,
			}
			for name, age := range ages {
				p := filepath.Join(src, name)
				body := []byte("cargoship-test stored class " + name + "\n")
				require.NoError(t, os.WriteFile(p, body, 0o600))
				at := time.Now().Add(-age)
				require.NoError(t, os.Chtimes(p, at, at))
				sizes[want[name]] = int64(len(body))
			}
			prefix := fmt.Sprintf("stored-class-%d", time.Now().UnixNano())
			uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
			cfg := &PipelineConfig{
				ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
				S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
				UseRealS3: true, S3Client: f.plain, S3PartSize: 5 * 1024 * 1024,
				UploadID: uploadID, EnableManifest: true, SourcePath: src, FileChecksums: true,
				EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 1,
				S3StorageClass: string(types.StorageClassStandard),
				TierSelector:   autoTierSelector(), TierChunkingStrategy: tc.strategy,
			}
			if tc.direct {
				cfg.ForceDirectUpload = true
			} else {
				RequireChunkedUpload(cfg)
			}
			p, err := NewPipeline(cfg)
			require.NoError(t, err)
			r, err := runClosed(f.ctx, p, src)
			require.NoError(t, err)
			require.True(t, r.Success, "errors: %v", r.Errors)

			stored := classesUnder(t, f, prefix, uploadID)
			require.Len(t, stored, 4, "the four files must be stored in four classes")
			assert.Equal(t, objectsOnly(stored), objectsOnly(r.StoredByClass), "the result's classes are S3's")
			var bytes, objects int64
			for class, c := range r.StoredByClass {
				if tc.direct {
					assert.Equal(t, sizes[class], c.Bytes, "%s: its file's bytes", class)
				}
				bytes += c.Bytes
				objects += c.Objects
			}
			assert.Equal(t, r.TotalBytes, bytes, "the classes add up to the run's bytes")
			assert.Equal(t, r.StoredObjects(), objects, "and to its objects")
		})
	}
}

// TestResume_CountsSkippedObjectsInTheirStoredClass: a resumed --auto-tier
// upload counts each object the interrupted run stored in the class it is
// stored in (#1497). Reading a file to upload it can update its access time,
// so the class --auto-tier picks for it on the resume can be another one: here
// every file is past --tier-archive-days for the first run and accessed just
// now for the resume, as a read leaves it, and the resume state records no
// access times, as one saved before v0.52.0 doesn't (#1825). The class comes
// from one listing.
func TestResume_CountsSkippedObjectsInTheirStoredClass(t *testing.T) {
	const files, storedFirst = 6, 2
	f := newModeFixture(t)
	src := t.TempDir()
	writePrefixedFiles(t, src, "tier", files, 4*1024)
	old := time.Now().Add(-400 * 24 * time.Hour)
	entries, err := os.ReadDir(src)
	require.NoError(t, err)
	for _, e := range entries {
		require.NoError(t, os.Chtimes(filepath.Join(src, e.Name()), old, old))
	}
	prefix := fmt.Sprintf("resume-class-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
	base := PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
		UseRealS3: true, S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: src, FileChecksums: true, DirectUploadWorkers: 1,
		ForceDirectUpload: true, EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 1,
		S3StorageClass: string(types.StorageClassStandard), TierSelector: autoTierSelector(),
	}

	// The first run stores storedFirst files, in DEEP_ARCHIVE, and is
	// interrupted while it sends the next.
	gate := &directPutGate{next: http.DefaultTransport, allow: storedFirst}
	first := base
	first.S3Client = f.client(gate)
	p, err := NewPipeline(&first)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = runClosed(ctx, p, src)
	}()
	require.Eventually(t, func() bool {
		_, done, held := gate.state()
		return done == storedFirst && held > 0
	}, 30*time.Second, 10*time.Millisecond, "the first run must store %d files and be holding the next", storedFirst)
	builder := p.manifestBuilder.(*manifest.Builder)
	require.Eventually(t, func() bool {
		snap, err := builder.SnapshotJSON() // Build would race the uploader's writes
		if err != nil {
			return false
		}
		var m manifest.Manifest
		return json.Unmarshal(snap.JSON, &m) == nil && len(storedDirectFiles(&m)) == storedFirst
	}, 10*time.Second, 5*time.Millisecond, "the stored files must be recorded before the interrupt")
	cancel()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}

	// Read since: accessed now, so the rule picks STANDARD for every file.
	now := time.Now()
	for _, e := range entries {
		require.NoError(t, os.Chtimes(filepath.Join(src, e.Name()), now, old))
	}
	cfg := resumeConfig(t, base, uploadID)
	// #1825: the state records the access times the first run tiered by, and
	// a resume tiers its files by them (KeepRecordedAccesses), so they'd all
	// be DEEP_ARCHIVE. resumeConfig doesn't load them, so the resume picks
	// STANDARD, another class than the stored files', which is what this test
	// needs.
	st, err := resume.LoadState(uploadID)
	require.NoError(t, err)
	require.NotEmpty(t, st.Settings.Tier.AccessRecords)
	require.Empty(t, cfg.TierSelector.RecordedAccessTimes)
	cfg.S3Client = f.plain
	p, err = NewPipeline(cfg)
	require.NoError(t, err)
	r, err := runClosed(f.ctx, p, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)

	stored := classesUnder(t, f, prefix, uploadID)
	require.Equal(t, map[types.StorageClass]int64{
		types.StorageClassDeepArchive: storedFirst,
		types.StorageClassStandard:    files - storedFirst,
	}, objectsOnly(stored), "the first run's files are in DEEP_ARCHIVE, the resume's in STANDARD")
	assert.Equal(t, objectsOnly(stored), objectsOnly(r.StoredByClass),
		"the resume counts the files it skipped in the class they are stored in")
	assert.Equal(t, int64(storedFirst*4*1024), r.StoredByClass[types.StorageClassDeepArchive].Bytes)
}
