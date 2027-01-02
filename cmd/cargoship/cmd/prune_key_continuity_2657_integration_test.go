//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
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
		f.Checksum, f.ContentHash = "", ""
		planted.Files = []manifest.FileEntry{f}
		planted.TotalFiles, planted.TotalBytes = 1, 6
		// #3170: with the ETag its PUT gave, as a direct upload records of
		// each file it stores, so the plant reads as one this release wrote.
		out, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(manifest.NewObjectKeys(&planted, prefix).Key(f.S3Key)), Body: strings.NewReader("dummy\n")})
		require.NoError(t, err)
		planted.Files[0].ObjectETag = aws.ToString(out.ETag)
	}
	on := true
	planted.TrackDeletes = on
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
	raceProxy(t, dataHeadStep2657(prefix, status, &n, ids...))
	return &n
}

// dataHeadStep2657 is the step of failsDataHead2657, counted in n.
func dataHeadStep2657(prefix string, status int, n *atomic.Int32, ids ...string) *raceStep {
	return &raceStep{every: true, status: status, match: func(r *http.Request) bool {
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
	}}
}

// deniesDataHeadAndDescribe2657 is deniesDataHead2657, and with describe
// false, denies every kms:DescribeKey too, as KMS answers a role without it.
func deniesDataHeadAndDescribe2657(t *testing.T, prefix string, describe bool, ids ...string) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	steps := []*raceStep{dataHeadStep2657(prefix, http.StatusForbidden, &n, ids...)}
	if !describe {
		steps = append(steps, &raceStep{every: true,
			match: func(r *http.Request) bool { return r.Header.Get("X-Amz-Target") == "TrentService.DescribeKey" },
			serve: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
				w.Header().Set("Content-Type", "application/x-amz-json-1.1")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprint(w, `{"__type":"AccessDeniedException","message":"cargoship-test 2657: not `+
					`authorized to perform kms:DescribeKey"}`)
			}})
	}
	raceProxy(t, steps...)
	return &n
}

// aliasedDataset2657 stores a dataset under prefix whose versions record
// alias, a new alias of key, as sync --kms-key-id records the key as typed:
// v1, then v2 full over it (sync --force), each file changed, so v2 names
// none of v1's data, which a prune of v1 deletes. With byARN, v2 is stored
// naming key by its ARN, as S3 reports the key of data stored under an
// alias, which the emulator doesn't: it reports the alias as given.
func (e *uploadEmulator) aliasedDataset2657(t *testing.T, prefix, key string, byARN bool) (alias string, v1,
	v2 *manifest.Manifest) {
	t.Helper()
	return e.aliasedDatasetAs2657(t, prefix, key, byARN, false)
}

// aliasedDatasetAs2657 is aliasedDataset2657, and with asARN, the versions
// name and record the alias by its alias ARN, arn:...:alias/<name>, as sync
// --kms-key-id records one as typed (the #2657 review, round 3, finding 2).
func (e *uploadEmulator) aliasedDatasetAs2657(t *testing.T, prefix, key string, byARN, asARN bool) (alias string,
	v1, v2 *manifest.Manifest) {
	t.Helper()
	alias = fmt.Sprintf("alias/cargoship-test-2657-%d", time.Now().UnixNano())
	_, err := e.kms.CreateAlias(context.Background(), &kms.CreateAliasInput{AliasName: aws.String(alias),
		TargetKeyId: aws.String(key)})
	require.NoError(t, err)
	if asARN {
		i := strings.LastIndex(key, ":key/")
		require.Positive(t, i, "a key ARN: %s", key)
		alias = key[:i+1] + alias
	}
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2657 a\n", "b.txt": "cargoship-test 2657 b\n"})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", alias))
	touchFile(t, src, "a.txt", "cargoship-test 2657 a, changed\n", time.Now().Add(-time.Hour))
	touchFile(t, src, "b.txt", "cargoship-test 2657 b, changed\n", time.Now().Add(-time.Hour))
	v2Key := alias
	if byARN {
		v2Key = key
	}
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", v2Key, "--force"))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	require.Empty(t, ms[1].PreviousManifestID, "sync --force writes a full version")
	for i, m := range ms {
		require.NotNil(t, m.Encryption)
		require.Equal(t, []string{alias, v2Key}[i], m.Encryption.DataKMSKeyID, "sync records the key as typed")
	}
	for _, k := range manifest.OwnObjectKeys(ms[1], prefix) {
		require.NotContains(t, manifest.OwnObjectKeys(ms[0], prefix), k, "v2 names none of v1's data")
	}
	return alias, ms[0], ms[1]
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
			touchFile(t, src, "a.txt", "cargoship-test 2657 a, changed\n", time.Now().Add(-time.Hour))
			touchFile(t, src, "b.txt", "cargoship-test 2657 b, changed\n", time.Now().Add(-time.Hour))
			require.NoError(t, e.sync(t, src, prefix, "--force"))
			ms := e.manifestsUnder(t, prefix)
			require.Len(t, ms, 2)
			slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
			heads := failsDataHead2657(t, prefix, status, ms[0].UploadID)

			out, err := e.prune2614(t, prefix, ms[1].DatasetID)
			t.Log(out)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Pruned 1 version(s)")
			// Round 3, finding 1: the removed version's data is HEADed
			// whatever its manifest records, and a failed HEAD takes the
			// record, which is of no key.
			assert.Positive(t, heads.Load(), "a HEAD of the data the prune deletes")
			assert.Equal(t, []string{ms[1].UploadID}, versionsUnder(t, e, prefix))
			// Round 5, 1: the record was taken, which a planter can
			// rewrite, so the run says so.
			assert.Contains(t, out, recordsOnlyWarning2657(1))
		})
	}
	t.Run("under a key, 503", func(t *testing.T) {
		// Round 3, finding 1: a HEAD of removed data that failed, for any
		// reason, takes the key the manifest records, as a refused one
		// does. It is never the run's error on its own.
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
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, "Kept version "+planted.UploadID+" shows no KMS key")
		assert.ErrorContains(t, err, "under KMS key "+key+", as its manifest records (a HEAD of its data failed: ")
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
		assert.Contains(t, out, recordsOnlyWarning2657(2), "v1's and v2's")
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
// prune goes on, and the dataset restores. #2752: given K2 once, as the
// compaction of v3 is stored under it, which the chain's base, v2, doesn't
// show.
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

	for _, args := range [][]string{{"--dry-run", "--kms-key-id", k2}, {"--kms-key-id", k2}} {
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
// deletes: nothing under K1. It was refused, as v3 shows no K1. Round 4,
// finding 3: so with v1's manifest listing that data under its
// Shards[].ChunkKeys too, as a chunked upload's does, which the copy of v1
// that is judged (deletedPart) kept.
func TestPrune_DataItKeepsDoesNotRefuseIt(t *testing.T) {
	for _, shards := range []bool{false, true} {
		t.Run(fmt.Sprintf("listed under Shards[].ChunkKeys %v", shards), func(t *testing.T) {
			e := newUploadEmulator(t) // KMS: skips without the emulator
			k1, k2 := e.newKey(t), e.newKey(t)
			prefix := fmt.Sprintf("kept-data-2657-%v", shards)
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
			if shards {
				c := *v1
				var keys []string
				for _, f := range v1.Files {
					if f.S3Key != "" {
						keys = append(keys, f.S3Key)
					}
				}
				require.NotEmpty(t, keys)
				c.Shards = []manifest.ShardEntry{{ID: 0, Prefix: manifest.UploadKey("", v1.UploadID, "shard-0"),
					ChunkCount: len(keys), ChunkKeys: keys}}
				var err error
				body, err = c.ToJSONCompressed()
				require.NoError(t, err)
			}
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
			if shards {
				require.Len(t, ms[0].Shards, 1, "v1 lists its data under Shards[].ChunkKeys")
				require.NotEmpty(t, ms[0].Shards[0].ChunkKeys)
			}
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
		})
	}
}

// TestPrune_ARemovedVersionsRecordedAliasIsResolved pins the #2657 review,
// round 2, finding 2: sync --kms-key-id alias/x records the alias as typed,
// and where S3 refused a HEAD of a removed version's data, that alias was
// compared with the key ARN the kept chain shows (v2, stored naming the ARN
// here, as the emulator reports an alias as given), which SameKey never
// matches, so a dataset with no change of key was refused. The alias is
// resolved now, by kms:DescribeKey, once a run. Where that is denied, the
// refusal names the alias and the permission, and --trust-manifest-key
// naming the alias as recorded lets the prune go on.
func TestPrune_ARemovedVersionsRecordedAliasIsResolved(t *testing.T) {
	for _, describe := range []bool{true, false} {
		t.Run(fmt.Sprintf("kms:DescribeKey allowed %v", describe), func(t *testing.T) {
			e := newUploadEmulator(t) // KMS: skips without the emulator
			key := e.newKey(t)
			prefix := fmt.Sprintf("removed-alias-2657-%v", describe)
			alias, v1, v2 := e.aliasedDataset2657(t, prefix, key, true)
			denied := deniesDataHeadAndDescribe2657(t, prefix, describe, v1.UploadID)

			out, err := e.prune2614(t, prefix, v2.DatasetID)
			t.Log(out)
			if describe {
				require.NoError(t, err, out)
				assert.Contains(t, out, "Pruned 1 version(s)")
				assert.Positive(t, denied.Load(), "the HEAD was refused")
				assert.Equal(t, []string{v2.UploadID}, versionsUnder(t, e, prefix))
				return
			}
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, "is under KMS key "+alias+", as its manifest records (S3 refused a HEAD of its data)")
			assert.ErrorContains(t, err, "granting kms:DescribeKey on it lets prune compare it")
			assert.ErrorContains(t, err, "pass --trust-manifest-key "+alias)
			both := []string{v1.UploadID, v2.UploadID}
			slices.Sort(both)
			assert.Equal(t, both, versionsUnder(t, e, prefix), "nothing is deleted")

			out, err = e.prune2614(t, prefix, v2.DatasetID, "--trust-manifest-key", alias)
			t.Log(out)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Pruned 1 version(s)")
			assert.Equal(t, []string{v2.UploadID}, versionsUnder(t, e, prefix))
		})
	}
}

// TestPrune_AKeptVersionsRecordedAliasCanBeVouchedFor pins the #2657
// review, round 2, finding 1: where S3 refused a HEAD of a kept version's
// data, whose manifest records alias/x, the refusal said to pass
// --trust-manifest-key alias/x, which the flag refused, as it named no one
// key, and the key ARN it points at vouched for nothing, as SameKey never
// matches an alias: the prune could never run. The alias is resolved now,
// by kms:DescribeKey, and the refusal names the key, which vouches. Where
// that is denied, it names the alias, which the flag takes as recorded.
func TestPrune_AKeptVersionsRecordedAliasCanBeVouchedFor(t *testing.T) {
	for _, describe := range []bool{true, false} {
		t.Run(fmt.Sprintf("kms:DescribeKey allowed %v", describe), func(t *testing.T) {
			e := newUploadEmulator(t) // KMS: skips without the emulator
			key := e.newKey(t)
			prefix := fmt.Sprintf("kept-alias-2657-%v", describe)
			alias, v1, v2 := e.aliasedDataset2657(t, prefix, key, false)
			denied := deniesDataHeadAndDescribe2657(t, prefix, describe, v1.UploadID, v2.UploadID)
			before := e.keys(t, prefix)

			out, err := e.prune2614(t, prefix, v2.DatasetID, "--dry-run")
			t.Log(out)
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, "Kept version "+v2.UploadID+"'s data can't be seen (S3 refused a HEAD of its "+
				"data), and its manifest records it under KMS key "+alias)
			vouch := key
			if !describe {
				vouch = alias
				assert.ErrorContains(t, err, "granting kms:DescribeKey on it")
			}
			assert.ErrorContains(t, err, "pass --trust-manifest-key "+vouch)
			assert.Equal(t, before, e.keys(t, prefix), "nothing is stored, and nothing deleted")
			assert.Positive(t, denied.Load(), "the HEAD was refused")

			out, err = e.prune2614(t, prefix, v2.DatasetID, "--trust-manifest-key", vouch)
			t.Log(out)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Pruned 1 version(s)")
			assert.Equal(t, []string{v2.UploadID}, versionsUnder(t, e, prefix))
		})
	}
}

// TestPrune_ARemovedVersionsDataIsHEADedWhateverItsManifestRecords pins the
// #2657 review, round 3, finding 1: whether a removed version's data was
// HEADed was decided by what its manifest records, which a planter can
// write. v1 and v2 under K; a full version planted at the head, naming no
// files; and v1's and v2's manifests stored again as plaintext copies that
// record no key. No manifest recorded a key, and no kept chain showed one,
// so prune made no HEAD and deleted all the data under K, exit 0. The data
// prune deletes is HEADed now whatever its manifest records.
func TestPrune_ARemovedVersionsDataIsHEADedWhateverItsManifestRecords(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	const prefix = "rewritten-records-2657"
	v1, v2 := e.keyedDataset2614(t, prefix, key)
	planted := e.plantFull2657(t, prefix, v2, false)
	for _, m := range []*manifest.Manifest{v1, v2} {
		c := *m
		c.Encryption = nil
		body, err := c.ToJSONCompressed()
		require.NoError(t, err)
		e.storeAgain2697(t, prefix, m.UploadID, body, "")
	}
	for _, m := range e.manifestsUnder(t, prefix) {
		require.Empty(t, recordedKey(m).KMSKeyID, "no manifest records a key")
	}
	before := e.keys(t, prefix)
	for _, dry := range []bool{true, false} {
		var args []string
		if dry {
			args = append(args, "--dry-run")
		}
		out, err := e.prune2614(t, prefix, v2.DatasetID, args...)
		t.Log(out)
		require.Error(t, err, "dry run %v:\n%s", dry, out)
		assert.Equal(t, ExitError, ExitCode(err), "dry run %v: %v", dry, err)
		assert.ErrorContains(t, err, "Kept version "+planted.UploadID+" shows no KMS key", "dry run %v", dry)
		assert.ErrorContains(t, err, "which prune removes, is under KMS key "+key+" (s3://", "dry run %v", dry)
		assert.Equal(t, before, e.keys(t, prefix), "dry run %v: nothing is stored, and nothing deleted", dry)
	}
}

// TestPrune_ARecordedAliasARNCanBeVouchedFor pins the #2657 review, round 3,
// finding 2: sync --kms-key-id arn:...:alias/x records the alias ARN as
// typed. Where S3 refused a HEAD of a kept version's data and KMS a
// kms:DescribeKey of that alias, the refusal said to pass
// --trust-manifest-key with the alias ARN, which the flag refused, as it
// took only alias/... . It takes the alias ARN now, as recorded.
func TestPrune_ARecordedAliasARNCanBeVouchedFor(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	const prefix = "kept-alias-arn-2657"
	aliasARN, v1, v2 := e.aliasedDatasetAs2657(t, prefix, key, false, true)
	require.Contains(t, aliasARN, ":alias/")
	denied := deniesDataHeadAndDescribe2657(t, prefix, false, v1.UploadID, v2.UploadID)
	before := e.keys(t, prefix)

	out, err := e.prune2614(t, prefix, v2.DatasetID, "--dry-run")
	t.Log(out)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "its manifest records it under KMS key "+aliasARN)
	assert.ErrorContains(t, err, "granting kms:DescribeKey on it")
	assert.ErrorContains(t, err, "pass --trust-manifest-key "+aliasARN)
	assert.Equal(t, before, e.keys(t, prefix), "nothing is stored, and nothing deleted")
	assert.Positive(t, denied.Load(), "the HEAD was refused")

	out, err = e.prune2614(t, prefix, v2.DatasetID, "--trust-manifest-key", aliasARN)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	assert.Equal(t, []string{v2.UploadID}, versionsUnder(t, e, prefix))
}

// TestPrune_NoneVouchesForNoChainThatShowsAKey pins the #2657 review, round
// 4, finding 1: --trust-manifest-key none vouched for a kept chain with a
// version whose data's key can't be seen and whose manifest records none,
// whatever else the chain showed. v1 full under K1; v2 full over it (sync
// --force), outside KMS, each file changed, a HEAD of whose data S3 refuses;
// v3 on v2 under K2. --keep-last 1 keeps v3 and v2 and removes v1, whose data
// under K1 none let go, though the chain shows K2, which no one named. none
// vouches only for a chain that shows no key and had no HEAD fail: a key a
// chain shows must be named. --kms-key-id K2 vouches for the compaction of
// v3 under K2, which its chain's base, v2, doesn't show (#2752), and for
// none of this (#2657).
func TestPrune_NoneVouchesForNoChainThatShowsAKey(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	k1, k2 := e.newKey(t), e.newKey(t)
	const prefix = "none-shown-key-2657"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2657 a\n", "b.txt": "cargoship-test 2657 b\n"})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1))
	touchFile(t, src, "a.txt", "cargoship-test 2657 a, changed\n", time.Now().Add(-time.Hour))
	touchFile(t, src, "b.txt", "cargoship-test 2657 b, changed\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--force"))
	touchFile(t, src, "c.txt", "cargoship-test 2657 c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 3)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	v1, v2, v3 := ms[0], ms[1], ms[2]
	require.Empty(t, v2.PreviousManifestID, "sync --force writes a full version")
	require.Equal(t, v2.UploadID, v3.PreviousManifestID, "v3 builds on v2")
	require.Empty(t, recordedKey(v2).KMSKeyID, "v2 records no key")
	denied := deniesDataHead2657(t, prefix, v2.UploadID)
	before := e.keys(t, prefix)

	for _, args := range [][]string{{"--dry-run", "--kms-key-id", k2}, {"--kms-key-id", k2},
		{"--trust-manifest-key", "none", "--kms-key-id", k2}} {
		out, err := e.prune2614(t, prefix, v3.DatasetID, args...)
		t.Log(out)
		require.Error(t, err, "%v: the chain shows K2, which no one named:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.ErrorContains(t, err, "#2657", "%v", args)
		assert.ErrorContains(t, err, "Kept version "+v3.UploadID+"'s data is under KMS key "+k2, "%v", args)
		assert.ErrorContains(t, err, "the data of version "+v1.UploadID+", which prune removes, is under KMS key "+k1,
			"%v", args)
		assert.ErrorContains(t, err, "pass --trust-manifest-key "+k2, "%v", args)
		assert.Equal(t, before, e.keys(t, prefix), "%v: nothing is stored, and nothing deleted", args)
	}
	assert.Positive(t, denied.Load(), "the HEAD was refused")

	out, err := e.prune2614(t, prefix, v3.DatasetID, "--trust-manifest-key", k2)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Pruned 2 version(s)", "v2 compacted into v3, and v1")
	assert.Equal(t, []string{v3.UploadID}, versionsUnder(t, e, prefix))
}

// TestPrune_AnUnkeyedObjectSkipsNoKeptChain pins the #2657 review, round 4,
// finding 2: data found under SSE-KMS with no key ID, as a store that omits
// the ID reports it, can't be compared, and one such object had prune skip
// the whole kept chain's check, whatever else it showed: a plant's dummy file
// reported so took the check's place. v1 full under K1; v2 full over it under
// K2 (sync --force), each file changed; v3 on v2, a HEAD of whose data, and
// manifest, reports SSE-KMS with no key ID. --keep-last 1 keeps v3 and v2 and removes
// v1, whose data under K1 it deleted, though the chain shows K2, which no one
// named. Such an object is left out of the comparison now, and a chain is
// taken as v0.54.0 took it only when it shows nothing else.
func TestPrune_AnUnkeyedObjectSkipsNoKeptChain(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	k1, k2 := e.newKey(t), e.newKey(t)
	const prefix = "unkeyed-kept-2657"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2657 a\n", "b.txt": "cargoship-test 2657 b\n"})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1))
	touchFile(t, src, "a.txt", "cargoship-test 2657 a, changed\n", time.Now().Add(-time.Hour))
	touchFile(t, src, "b.txt", "cargoship-test 2657 b, changed\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--force"))
	touchFile(t, src, "c.txt", "cargoship-test 2657 c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 3)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	v1, v2, v3 := ms[0], ms[1], ms[2]
	require.Empty(t, v2.PreviousManifestID, "sync --force writes a full version")
	require.Equal(t, v2.UploadID, v3.PreviousManifestID, "v3 builds on v2")
	const header = "X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id"
	root := manifest.UploadKey(prefix, v3.UploadID, "")
	var unkeyed atomic.Int32
	e.headProxy2638(t, nil, func(k string, _ int, h http.Header) {
		// Its manifest's too, as such a store reports every object.
		if strings.HasPrefix(k, root) && h.Get(header) != "" {
			h.Del(header)
			if !strings.HasPrefix(path.Base(k), "manifest") {
				unkeyed.Add(1)
			}
		}
	})
	before := e.keys(t, prefix)

	for _, args := range [][]string{{"--dry-run"}, nil} {
		out, err := e.prune2614(t, prefix, v3.DatasetID, args...)
		t.Log(out)
		require.Error(t, err, "%v: the chain shows K2, which no one named:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.ErrorContains(t, err, "#2657", "%v", args)
		assert.ErrorContains(t, err, "Kept version "+v3.UploadID+"'s data is under KMS key "+k2, "%v", args)
		assert.ErrorContains(t, err, "the data of version "+v1.UploadID+", which prune removes, is under KMS key "+k1,
			"%v", args)
		assert.ErrorContains(t, err, "pass --trust-manifest-key "+k2, "%v", args)
		assert.Equal(t, before, e.keys(t, prefix), "%v: nothing is stored, and nothing deleted", args)
	}
	assert.Positive(t, unkeyed.Load(), "a HEAD of v3's data reported SSE-KMS with no key ID")

	out, err := e.prune2614(t, prefix, v3.DatasetID, "--trust-manifest-key", k2)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Pruned 2 version(s)", "v2 compacted into v3, and v1")
	assert.Equal(t, []string{v3.UploadID}, versionsUnder(t, e, prefix))
}

// recordsOnlyWarning2657 is the start of the warning prune prints on stderr
// when the HEADs of n removed versions' data failed and it took the key each
// one's manifest records (the #2657 review, round 5, 1).
func recordsOnlyWarning2657(n int) string {
	return fmt.Sprintf("Warning: prune couldn't see the KMS key the data of %d version(s) it removes is stored under", n)
}

// TestPrune_WithoutGetObjectWarnsItReadsOnlyRecords pins the #2657 review,
// round 5, 1: a role S3 refuses every HEAD of the data, as one without
// s3:GetObject on it, has the check read only the manifests' records, which
// anyone who may store an object under the prefix can rewrite. The prune
// goes on, as it did, and says on stderr, never stdout, how many removed
// versions were taken at their record, and the grant that lets prune see
// their data's keys.
func TestPrune_WithoutGetObjectWarnsItReadsOnlyRecords(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "records-only-2657"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2657 a\n", "b.txt": "cargoship-test 2657 b\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "a.txt", "cargoship-test 2657 a, changed\n", time.Now().Add(-time.Hour))
	touchFile(t, src, "b.txt", "cargoship-test 2657 b, changed\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--force"))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	denied := deniesDataHead2657(t, prefix, ms[0].UploadID, ms[1].UploadID)

	var stdout, stderr bytes.Buffer
	c := NewDatasetCmd()
	c.SetArgs([]string{"prune", "s3://" + e.bucket + "/" + prefix, "--dataset-id", ms[1].DatasetID, "--keep-last", "1",
		"--force", "--region", testRegion})
	c.SetOut(&stdout)
	c.SetErr(&stderr)
	c.SilenceUsage = true
	var err error
	printed := captureStdout(t, func() { err = c.Execute() })
	require.NoError(t, err, "%s%s%s", printed, stdout.String(), stderr.String())
	assert.Positive(t, denied.Load(), "S3 refused the HEADs")
	assert.Equal(t, []string{ms[1].UploadID}, versionsUnder(t, e, prefix))
	assert.Contains(t, stderr.String(), recordsOnlyWarning2657(1))
	assert.Contains(t, stderr.String(), "which anyone who may store an object under the prefix can rewrite")
	assert.Contains(t, stderr.String(), "Grant s3:GetObject on the dataset's data")
	assert.NotContains(t, stdout.String()+printed, "Warning: prune couldn't see")
}

// TestPrune_ARemovedVersionsDataInAnotherRootIsHEADed pins the layout of
// the #2657 review, round 6: a removed version is judged by a one-version
// chain (removedDataKeys), whose guard HEADs its own data. v1 full under K;
// v2 a deletion-only sync over it, which a prune compacted, so v2 names
// v1's files in uploads/<v1>/ and none of its own, and v1's manifest is
// gone; then a full version planted at the head, naming no files. The
// prune removes v2 and deletes all of v1's data under K. That data is
// HEADed, by the guard's #2495 fallback here, and the prune refused.
func TestPrune_ARemovedVersionsDataInAnotherRootIsHEADed(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	const prefix = "foreign-data-2657"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2657 a\n", "b.txt": "cargoship-test 2657 b\n"})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key, "--track-deletes"))
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key, "--track-deletes"))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	v1, v2 := ms[0], ms[1]
	require.Empty(t, v2.Files, "v2 is deletion-only")
	out, err := e.prune2614(t, prefix, v2.DatasetID)
	t.Log(out)
	require.NoError(t, err, out)
	require.Equal(t, []string{v2.UploadID}, versionsUnder(t, e, prefix), "v2 compacted over v1, v1 pruned")
	ms = e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	compacted := ms[0]
	data := manifest.OwnObjectKeys(compacted, prefix)
	require.NotEmpty(t, data)
	for _, k := range data {
		require.Contains(t, k, "/uploads/"+v1.UploadID+"/", "v2 names v1's data, in v1's root")
	}
	planted := e.plantFull2657(t, prefix, compacted, false)
	before := e.keys(t, prefix)

	for _, dry := range []bool{true, false} {
		var args []string
		if dry {
			args = append(args, "--dry-run")
		}
		out, err := e.prune2614(t, prefix, v2.DatasetID, args...)
		t.Log(out)
		require.Error(t, err, "dry run %v:\n%s", dry, out)
		assert.Equal(t, ExitError, ExitCode(err), "dry run %v: %v", dry, err)
		assert.ErrorContains(t, err, "Kept version "+planted.UploadID+" shows no KMS key", "dry run %v", dry)
		assert.ErrorContains(t, err, "the data of version "+v2.UploadID+", which prune removes, is under KMS key "+key+
			" (s3://"+e.bucket+"/"+manifest.UploadKey(prefix, v1.UploadID, ""), "dry run %v", dry)
		assert.Equal(t, before, e.keys(t, prefix), "dry run %v: nothing is stored, and nothing deleted", dry)
	}
}

// TestPrune_ARemovedVersionsDataInEachRootIsHEADed pins the #2657 review,
// round 6: a removed version's guard HEADed only its own data, where it
// had any, so what it names in another version's root, which the prune
// deletes with it, was HEADed by none. v1 under K1; v2 over it under K2,
// adding a file (sync --kms-key-id, a change of key); a prune compacted v2
// over v1, so v2 names v1's files in uploads/<v1>/, under K1, and its own
// under K2; then v3 full under K2 (sync --force). prune --keep-last 1
// removed v2, judged it by its own data, under K2, which v3 shows, and
// deleted all of v1's data under K1, exit 0, where the same prune of v1
// and v2 uncompacted is refused (TestPrune_AfterAKeyRotationTrustTheKeptVersionsKey).
// The data the prune deletes of each removed version is HEADed in each
// upload root it is in now.
func TestPrune_ARemovedVersionsDataInEachRootIsHEADed(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	k1, k2 := e.newKey(t), e.newKey(t)
	const prefix = "each-root-2657"
	files := map[string]string{"a.txt": "cargoship-test 2657 a\n", "b.txt": "cargoship-test 2657 b\n"}
	src := writeSourceTree(t, files)
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k1))
	touchFile(t, src, "c.txt", "cargoship-test 2657 c\n", time.Now().Add(-time.Hour))
	files["c.txt"] = "cargoship-test 2657 c\n"
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	v1, v2 := ms[0], ms[1]
	require.Equal(t, v1.UploadID, v2.PreviousManifestID)
	// #2752: the compaction of v2 under K2, which its chain's base doesn't
	// show, given once.
	out, err := e.prune2614(t, prefix, v2.DatasetID, "--kms-key-id", k2)
	t.Log(out)
	require.NoError(t, err, out)
	require.Equal(t, []string{v2.UploadID}, versionsUnder(t, e, prefix), "v2 compacted over v1, v1 pruned")
	ms = e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	data := manifest.OwnObjectKeys(ms[0], prefix)
	require.True(t, slices.ContainsFunc(data, func(k string) bool { return strings.Contains(k, "/uploads/"+v1.UploadID+"/") }),
		"v2 names v1's data, in v1's root: %v", data)
	require.True(t, slices.ContainsFunc(data, func(k string) bool { return strings.Contains(k, "/uploads/"+v2.UploadID+"/") }),
		"v2 names data of its own: %v", data)
	require.NoError(t, e.sync(t, src, prefix, "--force", "--kms-key-id", k2))
	ms = e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	v3 := ms[1]
	require.Empty(t, v3.PreviousManifestID, "sync --force writes a full version")

	before := e.keys(t, prefix)
	for _, dry := range []bool{true, false} {
		var args []string
		if dry {
			args = append(args, "--dry-run")
		}
		out, err := e.prune2614(t, prefix, v3.DatasetID, args...)
		t.Log(out)
		require.Error(t, err, "dry run %v:\n%s", dry, out)
		assert.Equal(t, ExitError, ExitCode(err), "dry run %v: %v", dry, err)
		assert.ErrorContains(t, err, "Kept version "+v3.UploadID+"'s data is under KMS key "+k2, "dry run %v", dry)
		assert.ErrorContains(t, err, "the data of version "+v2.UploadID+", which prune removes, is under KMS key "+k1+
			" (s3://"+e.bucket+"/"+manifest.UploadKey(prefix, v1.UploadID, ""), "dry run %v", dry)
		assert.ErrorContains(t, err, "pass --trust-manifest-key "+k2, "dry run %v", dry)
		assert.Equal(t, before, e.keys(t, prefix), "dry run %v: nothing is stored, and nothing deleted", dry)
	}

	out, err = e.prune2614(t, prefix, v3.DatasetID, "--trust-manifest-key", k2)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Equal(t, []string{v3.UploadID}, versionsUnder(t, e, prefix))
	restoresAll(t, "s3://"+e.bucket+"/"+prefix, files, "--dataset-id", v3.DatasetID)
}
