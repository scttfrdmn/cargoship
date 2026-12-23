//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// plantFull2657 stores, as anyone who may only PutObject under the prefix
// can, a full version of head's dataset at a new upload ID and the next
// ordinal: no parent, no encryption, deletes tracked. With dummy, it names
// one file, in one chunk the planter stores outside KMS in the plant's own
// root; without, none. It returns the planted manifest.
func (e *uploadEmulator) plantFull2657(t *testing.T, prefix string, head *manifest.Manifest,
	dummy bool) *manifest.Manifest {
	t.Helper()
	id, err := manifest.NewUploadID(time.Now())
	require.NoError(t, err)
	planted := *head
	planted.UploadID = id
	planted.PreviousManifestID = ""
	planted.VersionOrdinal = head.VersionOrdinal + 1
	planted.SyncType = manifest.SyncTypeFull
	planted.Encryption = nil
	planted.Files, planted.Chunks, planted.DeletedPaths = nil, nil, nil
	planted.TotalFiles, planted.TotalBytes, planted.TotalChunks = 0, 0, 0
	planted.Shards = slices.Clone(head.Shards)
	for i := range planted.Shards {
		planted.Shards[i].Prefix = strings.Replace(planted.Shards[i].Prefix, head.UploadID, id, 1)
		planted.Shards[i].ChunkCount, planted.Shards[i].FileCount = 0, 0
		planted.Shards[i].UncompressedSize, planted.Shards[i].CompressedSize = 0, 0
		planted.Shards[i].ChunkKeys = nil
	}
	if dummy {
		// An entry like one of head's own, at the plant's root.
		i := slices.IndexFunc(head.Files, func(f manifest.FileEntry) bool {
			return strings.Contains(f.S3Key, head.UploadID)
		})
		require.GreaterOrEqual(t, i, 0, "head stores a file of its own")
		f := head.Files[i]
		f.S3Key = strings.Replace(f.S3Key, head.UploadID, id, 1)
		f.Path, f.Size, f.ModTime = "dummy.txt", 6, time.Now()
		f.Checksum, f.ContentHash, f.ObjectETag = "", "", ""
		planted.Files = []manifest.FileEntry{f}
		planted.TotalFiles, planted.TotalBytes = 1, 6
		e.putObject(t, manifest.NewObjectKeys(&planted, prefix).Key(f.S3Key), "dummy\n")
	}
	on := true
	planted.TrackDeletes = &on
	planted.CreatedAt = time.Now()
	body, err := planted.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(body)})
	require.NoError(t, err)
	return &planted
}

// TestPrune_RefusesAPlantedFullVersionThatShowsNoKey pins #2657, the #1505
// variant of #2614: a full version planted at the head of a dataset under a
// KMS key, naming no files, or one file stored outside KMS, is a plaintext
// manifest that claims no key, which the trust guard can't tell from a
// genuine one. prune --keep-last 1 --force kept it, deleted the data of
// every version below it, and exited 0. Now it refuses, exit 1, before
// anything is stored or deleted, in a dry run too, naming both versions and
// the key, unless --trust-manifest-key none vouches for the version.
func TestPrune_RefusesAPlantedFullVersionThatShowsNoKey(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	for _, tc := range []struct {
		name  string
		dummy bool
	}{
		{name: "naming no files"},
		{name: "naming one file outside KMS", dummy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := "planted-full-2657-" + strings.ReplaceAll(tc.name, " ", "-")
			v1, v2 := e.keyedDataset2614(t, prefix, key)
			planted := e.plantFull2657(t, prefix, v2, tc.dummy)
			before := e.keys(t, prefix)
			for _, args := range [][]string{{"--dry-run"}, nil, {"--trust-manifest-key", key}} {
				out, err := e.prune2614(t, prefix, v2.DatasetID, args...)
				t.Log(out)
				require.Error(t, err, "%v:\n%s", args, out)
				assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
				assert.ErrorContains(t, err, "so nothing was changed", "%v", args)
				assert.ErrorContains(t, err, "#2657", "%v", args)
				assert.ErrorContains(t, err, "Kept version "+planted.UploadID+" shows no KMS key", "%v", args)
				assert.ErrorContains(t, err, "under KMS key "+key, "%v", args)
				assert.ErrorContains(t, err, v1.UploadID, "%v", args)
				assert.ErrorContains(t, err, "as is that of 1 more", "%v: v2 too", args)
				assert.ErrorContains(t, err, "pass --trust-manifest-key none", "%v", args)
				assert.ErrorContains(t, err, "for this run alone and never launders", "%v", args)
				assert.NotContains(t, out, "Pruned", "%v", args)
				assert.Equal(t, before, e.keys(t, prefix), "%v: nothing is stored, and nothing deleted", args)
			}
			// On the operator's word that the version is genuine, the run
			// prunes, as v0.54.0 did with no word.
			out, err := e.prune2614(t, prefix, v2.DatasetID, "--trust-manifest-key", "none")
			t.Log(out)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Pruned 2 version(s)")
			assert.Equal(t, []string{planted.UploadID}, versionsUnder(t, e, prefix))
		})
	}
}

// TestPrune_AfterAMoveOutOfKMSTrustNone pins #2657 for a genuine move of a
// dataset out of KMS: a full version with no --kms-key-id (sync --force)
// over a dataset under a key. Prune would delete the data under the key on
// the word of a version that shows none, which anyone who may store an
// object under the prefix could plant, so it refuses. With
// --trust-manifest-key none it prunes, and the dataset restores.
func TestPrune_AfterAMoveOutOfKMSTrustNone(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	const prefix = "moved-out-2657"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2657 a\n", "b.txt": "cargoship-test 2657 b\n"})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
	touchFile(t, src, "c.txt", "cargoship-test 2657 c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
	require.NoError(t, e.sync(t, src, prefix, "--force"))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 3)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	head := ms[2]
	require.Empty(t, head.PreviousManifestID, "sync --force writes a full version")

	before := e.keys(t, prefix)
	out, err := e.prune2614(t, prefix, head.DatasetID, "--dry-run")
	t.Log(out)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "Kept version "+head.UploadID+" shows no KMS key")
	assert.ErrorContains(t, err, "pass --trust-manifest-key none")
	assert.Equal(t, before, e.keys(t, prefix), "nothing is stored, and nothing deleted")

	out, err = e.prune2614(t, prefix, head.DatasetID, "--trust-manifest-key", "none")
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Pruned 2 version(s)")
	assert.Equal(t, []string{head.UploadID}, versionsUnder(t, e, prefix))
	restoresAll(t, "s3://"+e.bucket+"/"+prefix, map[string]string{"a.txt": "cargoship-test 2657 a\n",
		"b.txt": "cargoship-test 2657 b\n", "c.txt": "cargoship-test 2657 c\n"}, "--dataset-id", head.DatasetID)
}

// TestPrune_AfterAKeyRotationTrustTheKeptVersionsKey pins #2657 for a
// genuine change of key: a full version under K2 (sync --force) over a
// dataset under K1. Prune would delete the data under K1 on the word of a
// version under another key, which someone who may use another key could
// plant, so it refuses, naming both keys and the flag. With
// --trust-manifest-key K2 it prunes.
func TestPrune_AfterAKeyRotationTrustTheKeptVersionsKey(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	k1, k2 := e.newKey(t), e.newKey(t)
	const prefix = "rotated-2657"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2657 a\n", "b.txt": "cargoship-test 2657 b\n"})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1))
	touchFile(t, src, "c.txt", "cargoship-test 2657 c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--force"))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 3)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	head := ms[2]
	require.Empty(t, head.PreviousManifestID, "sync --force writes a full version")

	before := e.keys(t, prefix)
	for _, dry := range []bool{true, false} {
		var args []string
		if dry {
			args = append(args, "--dry-run")
		}
		out, err := e.prune2614(t, prefix, head.DatasetID, args...)
		t.Log(out)
		require.Error(t, err, "dry run %v:\n%s", dry, out)
		assert.Equal(t, ExitError, ExitCode(err), "dry run %v: %v", dry, err)
		assert.ErrorContains(t, err, "#2657", "dry run %v", dry)
		assert.ErrorContains(t, err, "Kept version "+head.UploadID+"'s data is under KMS key "+k2, "dry run %v", dry)
		assert.ErrorContains(t, err, "under KMS key "+k1, "dry run %v", dry)
		assert.ErrorContains(t, err, "pass --trust-manifest-key "+k2, "dry run %v", dry)
		assert.Equal(t, before, e.keys(t, prefix), "dry run %v: nothing is stored, and nothing deleted", dry)
	}

	out, err := e.prune2614(t, prefix, head.DatasetID, "--trust-manifest-key", k2)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Pruned 2 version(s)")
	assert.Equal(t, []string{head.UploadID}, versionsUnder(t, e, prefix))
	restoresAll(t, "s3://"+e.bucket+"/"+prefix, map[string]string{"a.txt": "cargoship-test 2657 a\n",
		"b.txt": "cargoship-test 2657 b\n", "c.txt": "cargoship-test 2657 c\n"}, "--dataset-id", head.DatasetID)
}

// TestPrune_APlantedFullVersionOutsideKMSIsPrunedAsBefore pins what #2657
// leaves as it was: a dataset whose data isn't under a KMS key shows no
// key a plant could fail to show, so a full version planted at its head is
// pruned as v0.54.0 pruned it, the documented #1505 gap, which only Object
// Lock or bucket versioning closes.
func TestPrune_APlantedFullVersionOutsideKMSIsPrunedAsBefore(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "planted-full-plain-2657"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2657 a\n", "b.txt": "cargoship-test 2657 b\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "c.txt", "cargoship-test 2657 c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	planted := e.plantFull2657(t, prefix, ms[1], false)

	out, err := e.prune2614(t, prefix, planted.DatasetID)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Pruned 2 version(s)")
	assert.Equal(t, []string{planted.UploadID}, versionsUnder(t, e, prefix))
}

// deniesDataHead2657 answers 403 to every HEAD of a data object in the
// roots of ids under prefix, as S3 answers a role without s3:GetObject
// there, and counts them.
func deniesDataHead2657(t *testing.T, prefix string, ids ...string) *atomic.Int32 {
	t.Helper()
	return failsDataHead2657(t, prefix, http.StatusForbidden, ids...)
}

// failsDataHead2657 answers status to every HEAD of a data object in the
// roots of ids under prefix, and counts them.
func failsDataHead2657(t *testing.T, prefix string, status int, ids ...string) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	raceProxy(t, &raceStep{every: true, status: status, match: func(r *http.Request) bool {
		if r.Method != http.MethodHead || strings.Contains(r.URL.Path, "/"+manifest.ManifestFileNameGZ) {
			return false
		}
		for _, id := range ids {
			if strings.Contains(r.URL.Path, "/"+manifest.UploadKey(prefix, id, "")) {
				n.Add(1)
				return true
			}
		}
		return false
	}})
	return &n
}

// TestPrune_ARefusedHEADOfRemovedDataTakesItsRecordedKey pins what #2657
// asks of a version prune removes when S3 refuses a HEAD of its data, as it
// refuses one to a role without s3:GetObject there, which a prune of
// v0.54.0 didn't ask: the version is taken at the key its manifest
// records. Under a key, the plant is refused as when the HEAD is answered,
// naming the key as recorded. Outside KMS, where no version records a key,
// no such HEAD is made (the #2657 review, round 1, finding 2): a HEAD that
// failed, a 5xx after the SDK's retries, refused the prune of a dataset
// with no data under a KMS key, which v0.54.0 asked nothing of.
func TestPrune_ARefusedHEADOfRemovedDataTakesItsRecordedKey(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprintf("outside KMS, %d", status), func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("refused-head-plain-2657-%d", status)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2657 a\n", "b.txt": "cargoship-test 2657 b\n"})
			require.NoError(t, e.sync(t, src, prefix))
			require.NoError(t, e.sync(t, src, prefix, "--force"))
			ms := e.manifestsUnder(t, prefix)
			require.Len(t, ms, 2)
			slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
			heads := failsDataHead2657(t, prefix, status, ms[0].UploadID)

			out, err := e.prune2614(t, prefix, ms[1].DatasetID)
			t.Log(out)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Pruned 1 version(s)")
			assert.Zero(t, heads.Load(), "no HEAD of the removed version's data, which no version records under a key")
			assert.Equal(t, []string{ms[1].UploadID}, versionsUnder(t, e, prefix))
		})
	}
	t.Run("under a key, 503", func(t *testing.T) {
		// A HEAD that failed for no cause that shows a key is the run's
		// error, said as such, not a refusal over data under a KMS key.
		e := newUploadEmulator(t) // KMS: skips without the emulator
		key := e.newKey(t)
		const prefix = "failed-head-kms-2657"
		v1, v2 := e.keyedDataset2614(t, prefix, key)
		planted := e.plantFull2657(t, prefix, v2, false)
		before := e.keys(t, prefix)
		heads := failsDataHead2657(t, prefix, http.StatusServiceUnavailable, v1.UploadID, v2.UploadID)

		out, err := e.prune2614(t, prefix, v2.DatasetID, "--dry-run")
		t.Log(out)
		require.Error(t, err, out)
		assert.ErrorContains(t, err, "unable to prune dataset "+planted.DatasetID+", so nothing was changed")
		assert.ErrorContains(t, err, "a HEAD of s3://"+e.bucket+"/"+prefix+"/uploads/")
		assert.ErrorContains(t, err, "failed")
		assert.NotContains(t, err.Error(), "refusing to prune", "a failure, not a refusal")
		assert.Positive(t, heads.Load())
		assert.Equal(t, before, e.keys(t, prefix), "nothing is stored, and nothing deleted")
	})
	t.Run("under a key", func(t *testing.T) {
		e := newUploadEmulator(t) // KMS: skips without the emulator
		key := e.newKey(t)
		const prefix = "refused-head-kms-2657"
		v1, v2 := e.keyedDataset2614(t, prefix, key)
		require.NotNil(t, v1.Encryption)
		require.Equal(t, key, v1.Encryption.DataKMSKeyID, "the manifest records its data's key")
		planted := e.plantFull2657(t, prefix, v2, false)
		before := e.keys(t, prefix)
		denied := deniesDataHead2657(t, prefix, v1.UploadID, v2.UploadID)

		out, err := e.prune2614(t, prefix, v2.DatasetID, "--dry-run")
		t.Log(out)
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, "Kept version "+planted.UploadID+" shows no KMS key")
		assert.ErrorContains(t, err, "under KMS key "+key+", as its manifest records (S3 refused a HEAD of its data)")
		assert.Positive(t, denied.Load(), "the HEAD was refused")
		assert.Equal(t, before, e.keys(t, prefix), "nothing is stored, and nothing deleted")
	})
}

// TestPrune_ARefusedHEADOfKeptDataTakesTheOperatorsWord pins what #2657
// asks of a version prune keeps when S3 refuses a HEAD of its data, as it
// refuses one to a role without s3:GetObject there: which key that data is
// under can't be seen, and the key its manifest records is whoever wrote
// it's word, as a plant's is. So the prune is refused, naming the key as
// recorded and the flag, and goes ahead with --trust-manifest-key naming it.
// The judge let the chain through on its record (CheckChain), so before,
// keyContinuity refused it with no way past but the permission.
func TestPrune_ARefusedHEADOfKeptDataTakesTheOperatorsWord(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	const prefix = "refused-kept-head-2657"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2657 a\n", "b.txt": "cargoship-test 2657 b\n"})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
	touchFile(t, src, "c.txt", "cargoship-test 2657 c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key, "--force"))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 3)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	head := ms[2]
	require.Empty(t, head.PreviousManifestID, "sync --force writes a full version")
	require.NotNil(t, head.Encryption)
	require.Equal(t, key, head.Encryption.DataKMSKeyID, "the manifest records its data's key")
	denied := deniesDataHead2657(t, prefix, ms[0].UploadID, ms[1].UploadID, head.UploadID)

	before := e.keys(t, prefix)
	for _, dry := range []bool{true, false} {
		var args []string
		if dry {
			args = append(args, "--dry-run")
		}
		out, err := e.prune2614(t, prefix, head.DatasetID, args...)
		t.Log(out)
		require.Error(t, err, "dry run %v:\n%s", dry, out)
		assert.Equal(t, ExitError, ExitCode(err), "dry run %v: %v", dry, err)
		assert.ErrorContains(t, err, "Kept version "+head.UploadID+"'s data can't be seen (S3 refused a HEAD of "+
			"its data), and its manifest records it under KMS key "+key, "dry run %v", dry)
		assert.ErrorContains(t, err, "pass --trust-manifest-key "+key, "dry run %v", dry)
		assert.Equal(t, before, e.keys(t, prefix), "dry run %v: nothing is stored, and nothing deleted", dry)
	}
	assert.Positive(t, denied.Load(), "the HEAD was refused")

	out, err := e.prune2614(t, prefix, head.DatasetID, "--trust-manifest-key", key)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Pruned 2 version(s)")
	assert.Equal(t, []string{head.UploadID}, versionsUnder(t, e, prefix))
}

// TestPrune_AKeptChainShowsEveryKeyItsDataIsUnder pins the #2657 review,
// round 1, finding 1: a kept chain was compared by one key, the first of its
// data DataKey found under one, newest first. v1 full under K1, v2 full
// under K1 (sync --force), v3 on v2 under K2 (sync --kms-key-id K2, no
// --force): --keep-last 1 keeps v3 and v2, which it compacts, and removes
// v1, whose data under K1 was judged against K2 alone and refused, though v2
// shows K1. The kept chain shows each key its versions' data is under: the
// prune goes on, as a change of key without --force pruned before, and the
// dataset restores.
func TestPrune_AKeptChainShowsEveryKeyItsDataIsUnder(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	k1, k2 := e.newKey(t), e.newKey(t)
	const prefix = "kept-keys-2657"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2657 a\n", "b.txt": "cargoship-test 2657 b\n"})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1))
	touchFile(t, src, "c.txt", "cargoship-test 2657 c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1, "--force"))
	touchFile(t, src, "d.txt", "cargoship-test 2657 d\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 3)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	require.Empty(t, ms[1].PreviousManifestID, "sync --force writes a full version")
	require.Equal(t, ms[1].UploadID, ms[2].PreviousManifestID, "v3 builds on v2")

	for _, args := range [][]string{{"--dry-run"}, nil} {
		out, err := e.prune2614(t, prefix, ms[2].DatasetID, args...)
		t.Log(out)
		require.NoError(t, err, "%v: v2, which the kept chain holds, shows K1:\n%s", args, out)
	}
	assert.Equal(t, []string{ms[2].UploadID}, versionsUnder(t, e, prefix))
	restoresAll(t, "s3://"+e.bucket+"/"+prefix, map[string]string{"a.txt": "cargoship-test 2657 a\n",
		"b.txt": "cargoship-test 2657 b\n", "c.txt": "cargoship-test 2657 c\n", "d.txt": "cargoship-test 2657 d\n"},
		"--dataset-id", ms[2].DatasetID)
}

// TestPrune_DataItKeepsDoesNotRefuseIt pins the #2657 review, round 1,
// finding 3: keyContinuity judged all of a removed version's data, though
// the prune deletes only what no version it keeps names. A prune that
// compacted v2 over v1 and stopped before its deletes, as one a check after
// the compaction aborts does, left v2 compacted, naming v1's data under K1,
// and v1's manifest. After a key rotation, v3 full under K2,
// --keep-last 2 keeps v3 and v2 and removes v1, whose manifest alone it
// deletes: nothing under K1. It was refused, as v3 shows no K1.
func TestPrune_DataItKeepsDoesNotRefuseIt(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	k1, k2 := e.newKey(t), e.newKey(t)
	const prefix = "kept-data-2657"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2657 a\n", "b.txt": "cargoship-test 2657 b\n"})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1))
	touchFile(t, src, "c.txt", "cargoship-test 2657 c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	v1, v2 := ms[0], ms[1]
	require.Equal(t, v1.UploadID, v2.PreviousManifestID)
	body := e.objectBody(t, manifest.UploadKey(prefix, v1.UploadID, manifest.ManifestFileNameGZ))
	out, err := e.prune2614(t, prefix, v2.DatasetID)
	t.Log(out)
	require.NoError(t, err, out)
	require.Equal(t, []string{v2.UploadID}, versionsUnder(t, e, prefix), "v2 compacted, v1 pruned")
	// v1's manifest as the stopped prune left it, under its data's key.
	e.storeAgain2697(t, prefix, v1.UploadID, body, k1)
	require.NoError(t, e.sync(t, src, prefix, "--force", "--kms-key-id", k2))
	ms = e.manifestsUnder(t, prefix)
	require.Len(t, ms, 3)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	v3 := ms[2]
	require.Equal(t, v1.UploadID, ms[0].UploadID)
	require.Equal(t, v2.DatasetID, v3.DatasetID)
	require.Empty(t, v3.PreviousManifestID, "sync --force writes a full version")
	data := manifest.OwnObjectKeys(ms[0], prefix)
	require.NotEmpty(t, data)

	out, err = e.prune2614(t, prefix, v3.DatasetID, "--keep-last", "2")
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	want := []string{v2.UploadID, v3.UploadID}
	slices.Sort(want)
	assert.Equal(t, want, versionsUnder(t, e, prefix))
	stored := e.keys(t, prefix)
	for _, k := range data {
		assert.Contains(t, stored, k, "v1's data, which compacted v2 names, is kept")
	}
}
