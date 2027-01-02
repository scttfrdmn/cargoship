//go:build integration

package pipeline

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_AStoredFileDeletedFromAnIncrementalVersion pins #1959 for a
// version built on another. The interrupted run stored a file it found
// changed since the version it builds on, and the file was then deleted. The
// resumed version leaves the file out, as for a full upload, and:
//   - when its sync tracks deletes, records it deleted, as a fresh sync
//     would, so the dataset no longer has it;
//   - when it doesn't, records nothing, so the dataset has the copy of the
//     version it builds on, as after a fresh incremental run.
//
// Before, the version kept the file's entry, bound to the stored chunk, so
// the dataset had the deleted copy, and the stored chunk's other files were
// stored twice.
func TestResume_AStoredFileDeletedFromAnIncrementalVersion(t *testing.T) {
	for _, tc := range []struct {
		name  string
		track *bool
	}{
		{"a sync that tracks deletes", new(true)},
		{"a sync that doesn't", new(false)},
		{"upload --incremental", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newModeFixture(t)
			src := t.TempDir()
			writeRandomFiles(t, src, "a", 300, 40*1024)
			prefix := fmt.Sprintf("resume-deleted-incr-%d", time.Now().UnixNano())
			parentID := fmt.Sprintf("p-%d", time.Now().UnixNano())
			id := fmt.Sprintf("u-%d", time.Now().UnixNano())
			cfg := func(client *s3.Client, uploadID string) *PipelineConfig {
				return &PipelineConfig{
					ScannerWorkers: 2, ArchiverWorkers: 2, UploaderWorkers: 2,
					S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
					UseRealS3: true, S3Client: client, S3PartSize: 5 * 1024 * 1024,
					UploadID: uploadID, EnableManifest: true, EnablePartialManifest: true,
					PartialManifestSaveInterval: time.Hour, SourcePath: src, DirectUploadMaxFiles: 1,
					ChunkingConfig: &chunking.ChunkingConfig{
						Workers: 2, AvailableMemory: 1 << 30,
						TargetChunkSize: 1 << 20, MinChunkSize: 512 << 10, MaxChunkSize: 1 << 20,
					},
					EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 2,
				}
			}
			p, err := NewPipeline(cfg(f.plain, parentID))
			require.NoError(t, err)
			r, err := runClosed(f.ctx, p, src)
			require.NoError(t, err)
			require.True(t, r.Success, "parent errors: %v", r.Errors)
			parent := map[string][]byte{}
			var changed []string
			for i := 0; i < 150; i++ {
				name := fmt.Sprintf("a%03d.dat", i)
				before, err := os.ReadFile(filepath.Join(src, name))
				require.NoError(t, err)
				parent[name] = before
				buf := make([]byte, 40*1024)
				_, err = rand.Read(buf)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(src, name), buf, 0o600))
				later := time.Now().Add(time.Hour)
				require.NoError(t, os.Chtimes(filepath.Join(src, name), later, later))
				changed = append(changed, name)
			}
			version := func(client *s3.Client, resumed bool) *PipelineConfig {
				c := cfg(client, id)
				c.SyncType, c.PreviousUploadID, c.IncludeOnlyFiles = manifest.SyncTypeIncremental, parentID, changed
				c.DatasetID, c.VersionOrdinal, c.TrackDeletes = parentID, 2, tc.track
				// #3170: as each records it: a sync its cycle, an upload
				// --incremental its --allow-mixed-roots.
				if tc.track != nil {
					c.SyncCycle = resume.CycleSync
				} else {
					c.AllowMixedRoots = new(false)
				}
				if resumed {
					c.ResumeMode, c.ResumeUploadID = true, id
				}
				return c
			}

			p, err = NewPipeline(version(f.client(&failOneChunk{next: http.DefaultTransport}), false))
			require.NoError(t, err)
			r, err = runClosed(f.ctx, p, src)
			require.NoError(t, err)
			require.False(t, r.Success)
			partial, err := manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, prefix, id)
			require.NoError(t, err)
			require.NotEmpty(t, partial.Chunks, "run 1 must have stored some chunks")
			var deleted string
			for _, fe := range partial.Files {
				if fe.S3Key == partial.Chunks[0].S3Key {
					deleted = fe.Path
					break
				}
			}
			require.NotEmpty(t, deleted)
			name := filepath.Base(deleted)
			require.Contains(t, changed, name)
			require.NoError(t, os.Remove(filepath.Join(src, name)))

			p, err = NewPipeline(version(f.plain, true))
			require.NoError(t, err)
			r, err = runClosed(f.ctx, p, src)
			require.NoError(t, err)
			require.True(t, r.Success, "resume errors: %v", r.Errors)

			m, err := manifest.DownloadFromS3(f.ctx, f.plain, f.bucket, prefix, id)
			require.NoError(t, err)
			assert.Len(t, m.Files, len(changed)-1, "the version holds the changed files the source still has")
			for _, fe := range m.Files {
				assert.NotEqual(t, name, filepath.Base(fe.Path), "the version leaves the deleted file out")
			}
			tracks := tc.track != nil && *tc.track
			assert.Equal(t, tracks, slices.Contains(m.DeletedPaths, deleted),
				"the version records the file deleted only when its sync tracks deletes: %v", m.DeletedPaths)
			listed := map[string]bool{}
			for _, ch := range m.Chunks {
				listed[objectKeyFor(prefix, ch.S3Key)] = true
			}
			holders := map[string]int{}
			for key, held := range storedDataObjects(f.ctx, t, f.plain, f.bucket, prefix, id) {
				assert.True(t, listed[key], "chunk object %s is stored, billed, and in no manifest", key)
				for _, h := range held {
					holders[h.name]++
				}
			}
			for _, c := range changed {
				if c != name {
					assert.Equal(t, 1, holders[c], "%s: the version's objects that hold it", c)
				}
			}
			assert.Zero(t, holders[name], "no object of the version holds the deleted file")

			fetch := func(ctx context.Context, uploadID string) (*manifest.Manifest, error) {
				return manifest.DownloadFromS3(ctx, f.plain, f.bucket, prefix, uploadID)
			}
			eff, err := manifest.ResolveEffective(f.ctx, m, fetch)
			require.NoError(t, err)
			var inDataset []manifest.FileEntry
			for _, fe := range eff.Files {
				if filepath.Base(fe.Path) == name {
					inDataset = append(inDataset, fe)
				}
			}
			if tracks {
				assert.Empty(t, inDataset, "the dataset no longer has the deleted file")
				return
			}
			require.Len(t, inDataset, 1, "the dataset has the copy of the version the upload builds on")
			out := t.TempDir()
			stats, err := manifest.NewSelectiveExtractor(eff, f.plain, 0).SetBucket(f.bucket).
				BatchRestore(f.ctx, []string{inDataset[0].Path}, out)
			require.NoError(t, err)
			require.Zero(t, stats.Failed, "reasons: %v", stats.Errors)
			var got []byte
			require.NoError(t, filepath.Walk(out, func(p string, info os.FileInfo, err error) error {
				if err == nil && !info.IsDir() && info.Name() == name {
					got, err = os.ReadFile(p)
				}
				return err
			}))
			assert.True(t, bytes.Equal(parent[name], got), "%s restores as the version it builds on stored it", name)
		})
	}
}
