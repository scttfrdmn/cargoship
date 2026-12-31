package manifest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// markerAtPrefix serves the chunk at chunkKey, a 0-byte folder marker at
// the prefix's own key, "backups/", and NoSuchKey anywhere else. It records
// every key asked for.
type markerAtPrefix struct {
	inner    *rangeDownloader
	chunkKey string
	mu       sync.Mutex
	keys     []string
}

func (d *markerAtPrefix) GetObject(ctx context.Context, in *s3.GetObjectInput, o ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	key := aws.ToString(in.Key)
	d.mu.Lock()
	d.keys = append(d.keys, key)
	d.mu.Unlock()
	switch key {
	case "backups/":
		return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(nil)), ContentLength: aws.Int64(0)}, nil
	case d.chunkKey:
		return d.inner.GetObject(ctx, in, o...)
	}
	return nil, &types.NoSuchKey{Message: aws.String("no such key")}
}

func (d *markerAtPrefix) asked() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.keys...)
}

// TestBatchRestore_AFileWithNoS3KeyFailsBeforeAnyGet pins #3163. A file a
// chunked manifest records with no s3_key, as PatchDuplicateLocations leaves
// a duplicate whose original it didn't find stored, names no data. Restore
// read it as a direct upload's object at the key the read prefix alone
// names, so under --no-verify a 0-byte folder marker there was written as
// the file, counted as restored. It now fails, named, before any GET for
// it, whatever the verify setting; its chunk-mate is restored as before,
// and the pre-flight's keys leave it out.
func TestBatchRestore_AFileWithNoS3KeyFailsBeforeAnyGet(t *testing.T) {
	for _, framed := range []bool{false, true} {
		for _, verify := range []bool{true, false} {
			t.Run(fmt.Sprintf("framed=%v/verify=%v", framed, verify), func(t *testing.T) {
				fx := newDedupFixture(t, framed)
				dup := &fx.m.Files[len(fx.m.Files)-1]
				dup.S3Key, dup.OriginalS3Key, dup.ChunkID, dup.OriginalChunkID = "", "", -1, -1
				dl := &markerAtPrefix{inner: &rangeDownloader{object: fx.object, honorRange: true},
					chunkKey: "backups/chunk-0.tar.zst"}
				dest := t.TempDir()
				se := NewSelectiveExtractor(fx.m, dl, 0).SetVerify(verify)

				assert.Equal(t, []string{"backups/chunk-0.tar.zst"}, se.ChunkKeysForPaths([]string{dedupOrig, dedupDup}),
					"the pre-flight's keys: no key for a file with none")
				refused := se.UnwritableTargets([]string{dedupDup}, dest)
				if assert.Len(t, refused, 1, "the pre-flight refuses it") {
					assert.ErrorIs(t, refused[0].Err, ErrNotStored)
				}

				stats, err := se.BatchRestore(restoreCtx(t), []string{dedupOrig, dedupDup}, dest)
				require.NoError(t, err)
				assert.Equal(t, int64(1), stats.Restored, "the original is restored: %v", stats.Errors)
				assert.Equal(t, int64(1), stats.Failed, "the duplicate with no s3_key fails")
				require.Len(t, stats.Errors, 1)
				assert.Contains(t, stats.Errors[0], dedupDup, "the failure names the file")
				assert.Contains(t, stats.Errors[0], "s3_key is empty")
				assert.NotContains(t, dl.asked(), "backups/", "no GET at the prefix's own key")
				_, serr := os.Stat(filepath.Join(dest, filepath.FromSlash(dedupDup)))
				assert.True(t, os.IsNotExist(serr), "nothing is written for it: %v", serr)
			})
		}
	}
}

// TestBatchRestore_ADirectFileWithNoS3KeyFailsBeforeAnyGet is #3163 for a
// direct upload: an entry with no s3_key was never stored (#902), and it
// fails the same way, not as a GET at the prefix's key.
func TestBatchRestore_ADirectFileWithNoS3KeyFailsBeforeAnyGet(t *testing.T) {
	for _, verify := range []bool{true, false} {
		t.Run(fmt.Sprintf("verify=%v", verify), func(t *testing.T) {
			m, _ := buildDirectUploadManifest(map[string]string{"/data/a.txt": "alpha"})
			m.Prefix = "backups"
			m.Files[0].S3Key = ""
			dl := &markerAtPrefix{inner: &rangeDownloader{}, chunkKey: "no chunk"}
			dest := t.TempDir()
			se := NewSelectiveExtractor(m, dl, 0).SetVerify(verify)
			stats, err := se.BatchRestore(restoreCtx(t), []string{"/data/a.txt"}, dest)
			require.NoError(t, err)
			assert.Zero(t, stats.Restored)
			assert.Equal(t, int64(1), stats.Failed)
			require.Len(t, stats.Errors, 1)
			assert.Contains(t, stats.Errors[0], "/data/a.txt")
			assert.Contains(t, stats.Errors[0], "s3_key is empty")
			assert.Empty(t, dl.asked(), "no GET")
		})
	}
}

// TestBatchRestore_AFileWithNoS3KeyIsDecidedFirst pins the #3175 review,
// round 1: a file the manifest records no object for is decided first, as
// not stored, before the policies that keep or refuse a file at its path,
// so the pre-flight (UnwritableTargets, SkippedTargets), a dry run
// (DryRunRefusal) and the restore give it one answer. Under --skip-existing
// the restore kept it, and the pre-flight both kept it and refused it; as
// a kept target gone since, it was called gone ("run again"); and under the
// default policy a file at its path refused the whole restore, where the
// pre-flight refused only that file.
func TestBatchRestore_AFileWithNoS3KeyIsDecidedFirst(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing ExistingFilePolicy
		kept     bool // the pre-flight kept it (SetKeptTargets), and it is gone since
	}{
		{"skip existing", ExistingSkip, false},
		{"skip existing, kept and gone since", ExistingSkip, true},
		{"the default policy", ExistingRefuse, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newDedupFixture(t, false)
			dup := &fx.m.Files[len(fx.m.Files)-1]
			dup.S3Key, dup.OriginalS3Key, dup.ChunkID, dup.OriginalChunkID = "", "", -1, -1
			dest := t.TempDir()
			there := filepath.Join(dest, filepath.FromSlash(dedupDup))
			require.NoError(t, os.MkdirAll(filepath.Dir(there), 0o755))
			require.NoError(t, os.WriteFile(there, []byte("cargoship-test 3175: already there"), 0o644))
			targets := []string{dedupOrig, dedupDup}
			se := NewSelectiveExtractor(fx.m, &rangeDownloader{object: fx.object, honorRange: true}, 0).
				SetVerify(true).SetExisting(tc.existing)

			// The pre-flight and the dry run.
			refused := se.UnwritableTargets(targets, dest)
			if assert.Len(t, refused, 1, "the pre-flight refuses it") {
				assert.Equal(t, dedupDup, refused[0].Target)
				assert.ErrorIs(t, refused[0].Err, ErrNotStored)
			}
			assert.Empty(t, se.SkippedTargets(targets, dest), "the pre-flight doesn't keep it")
			assert.NoError(t, se.DryRunRefusal(targets, dest), "a dry run doesn't refuse the restore for it")

			// The restore.
			if tc.kept {
				se.SetKeptTargets([]string{dedupDup})
				require.NoError(t, os.Remove(there))
			}
			stats, err := se.BatchRestore(restoreCtx(t), targets, dest)
			require.NoError(t, err, "the restore isn't refused for it")
			assert.Equal(t, int64(1), stats.Restored, "the original is restored: %v", stats.Errors)
			assert.Equal(t, int64(1), stats.Failed, "%v", stats.Errors)
			assert.Zero(t, stats.Skipped, "it isn't kept")
			assert.Zero(t, stats.KeptGone, "it isn't called gone")
			require.Len(t, stats.Errors, 1)
			assert.Contains(t, stats.Errors[0], dedupDup+": the manifest records no object for it (its s3_key is empty)",
				"it fails as the pre-flight says")
			if !tc.kept {
				got, rerr := os.ReadFile(there)
				require.NoError(t, rerr)
				assert.Equal(t, "cargoship-test 3175: already there", string(got), "what is at its path is untouched")
			}
		})
	}
}
