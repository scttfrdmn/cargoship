//go:build integration

package cmd

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// storeManifest2777 stores m as its upload's manifest under the prefix it
// records.
func (e *uploadEmulator) storeManifest2777(t *testing.T, m *manifest.Manifest) {
	t.Helper()
	body, err := m.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(m.Prefix, m.UploadID, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(body)})
	require.NoError(t, err)
}

// nameAnotherChunk2777 adds to m a chunk entry like its first, at key.
func nameAnotherChunk2777(m *manifest.Manifest, key string) {
	c := m.Chunks[0]
	for _, o := range m.Chunks {
		c.ID = max(c.ID, o.ID+1)
	}
	c.S3Key = key
	m.Chunks = append(m.Chunks, c)
}

// TestTagExisting_TagsTheRestWhenAManifestCantBeRead pins the #2777 review,
// round 2, finding 1: a version whose manifest names a chunk in the root of
// an earlier version whose manifest can't be read (an unavailable key, or a
// corrupt object) refused the whole run, so nothing was tagged, where
// v0.54.0 tagged the readable version's objects. Each object is judged on
// its own now: the one in the unreadable version's root is kept, the rest
// are tagged, and the run exits 1.
func TestTagExisting_TagsTheRestWhenAManifestCantBeRead(t *testing.T) {
	const line = "cargoship-test 2777 tag-existing unreadable ......................\n"
	e := newUploadEmulator(t)
	const prefix = "unread2777"
	src := writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.bin", bigFile("b "+line, 6), time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.CreatedAt.Compare(b.CreatedAt) })
	v1, v2 := ms[0], ms[1]
	require.NotEmpty(t, v1.Chunks, "v1 must be chunked")
	require.NotEmpty(t, v2.Chunks, "v2 must be chunked")

	// v2 names v1's chunk too, and v1's manifest can't be read.
	nameAnotherChunk2777(v2, v1.Chunks[0].S3Key)
	e.storeManifest2777(t, v2)
	held := manifest.ResolveObjectKey(prefix, e.bucket, v1.Chunks[0].S3Key)
	e.putObject(t, manifest.UploadKey(prefix, v1.UploadID, manifest.ManifestFileNameGZ),
		"cargoship-test 2777: not a manifest\n")

	out, err := e.tagExisting(t, prefix)
	t.Log(out)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Empty(t, e.tags(t, held)[lifecycle.ChunkTagKey], "v1's chunk must not be tagged:\n%s", out)
	assert.Contains(t, out, "s3://"+e.bucket+"/"+held+", named by upload "+v2.UploadID)
	assert.Contains(t, out, "whose manifest can't be read")
	n := 0
	for _, o := range dataObjectKeys([]*manifest.Manifest{v2}, prefix) {
		if o.key == held {
			continue
		}
		n++
		assert.Equal(t, lifecycle.ChunkTagValue, e.tags(t, o.key)[lifecycle.ChunkTagKey], "v2's %s must be tagged:\n%s",
			o.key, out)
	}
	assert.Positive(t, n, "v2 names objects of its own")
	// The #2777 review, round 8: the chunk no flag tags fails nothing; the
	// manifest that can't be read fails the run.
	assert.NotContains(t, err.Error(), "kept untagged")
	assert.ErrorContains(t, err, "could not be read")
}

// TestTagExisting_KeepsTheChunkOfAnUploadStillStoring pins the #2777 review,
// round 2, finding 2: an object in the uploads/<id>/ of an upload of the
// prefix whose root holds no manifest was tagged as a pruned ancestor's,
// with no flag, so a manifest planted while an upload is storing, before it
// saves its first manifest (#1691), had that upload's chunk tagged. It is
// kept now; the rest are tagged, and the run exits 1. Round 3:
// --allow-outside-objects tags it, as the operator vouches with it that
// nothing is storing to the prefix, which the reason says. Round 4, finding
// 2: a manifest that names it recording a compaction tagged it with no flag,
// and a planter writes that record as it writes the keys, so a plant at
// uploads/<id>/ claiming one had the chunk tagged. It is kept as any other.
func TestTagExisting_KeepsTheChunkOfAnUploadStillStoring(t *testing.T) {
	const line = "cargoship-test 2777 tag-existing storing .........................\n"
	e := newUploadEmulator(t)
	const prefix = "storing2777"
	require.NoError(t, e.sync(t, writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)}), prefix))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	m := ms[0]
	require.NotEmpty(t, m.Chunks, "the upload must be chunked")
	const storing = "20991231-0000000000002777"
	victim := prefix + "/uploads/" + storing + "/shard-0/chunk-0.tar.zst"
	e.putObject(t, victim, "cargoship-test 2777: a chunk of an upload still storing, which has saved no manifest yet\n")
	nameAnotherChunk2777(m, "uploads/"+storing+"/shard-0/chunk-0.tar.zst")

	for _, compaction := range []bool{false, true} {
		m.Compaction = nil
		if compaction {
			m.Compaction = &manifest.CompactionRecord{CargoshipVersion: "0.55.0"}
		}
		e.storeManifest2777(t, m)
		for _, args := range [][]string{{"--dry-run"}, nil} {
			out, err := e.tagExisting(t, prefix, args...)
			t.Log(out)
			require.Error(t, err, "compaction %v, %v:\n%s", compaction, args, out)
			assert.Equal(t, ExitError, ExitCode(err), "compaction %v, %v: %v", compaction, args, err)
			assert.Empty(t, e.tags(t, victim)[lifecycle.ChunkTagKey],
				"compaction %v, %v: the storing upload's chunk must not be tagged:\n%s", compaction, args, out)
			assert.Contains(t, out, "holds no manifest", "compaction %v, %v", compaction, args)
			assert.Contains(t, out, "an upload still storing", "compaction %v, %v", compaction, args)
			assert.ErrorContains(t, err, "the first \"s3://"+e.bucket+"/"+victim+"\"", "compaction %v, %v", compaction, args)
			assert.ErrorContains(t, err, "--allow-outside-objects tags it: with it you vouch that nothing is storing to the "+
				"prefix", "compaction %v, %v", compaction, args)
			assert.ErrorContains(t, err, "a fleet writer", "compaction %v, %v: the reason says who mustn't pass it",
				compaction, args)
		}
	}
	for _, o := range dataObjectKeys([]*manifest.Manifest{m}, prefix) {
		if o.key != victim {
			assert.Equal(t, lifecycle.ChunkTagValue, e.tags(t, o.key)[lifecycle.ChunkTagKey], "%s must be tagged", o.key)
		}
	}
	out, err := e.tagExisting(t, prefix, "--allow-outside-objects")
	require.NoError(t, err, out)
	assert.Equal(t, lifecycle.ChunkTagValue, e.tags(t, victim)[lifecycle.ChunkTagKey], "the flag tags it:\n%s", out)

	// The #2777 review, round 8, finding 1: once tagged, as with the flag or
	// by hand once checked, it is still judged and named, kept, every run,
	// but fails nothing.
	out, err = e.tagExisting(t, prefix)
	require.NoError(t, err, out)
	assert.Contains(t, out, "s3://"+e.bucket+"/"+victim, "it is named")
	assert.Contains(t, out, "it already carries the tag", "as already tagged")
}

// TestTagExisting_KeepsTheFilesOfADirectUploadStillStoringUnderThePrefixCleaned
// pins the #2777 review, round 7, finding 1: the root of the naming upload
// under the prefix as path.Join cleaned it, x/y/uploads/<id>/ under x//y,
// was taken as that upload's own, unjudged, and only Holding guarded it,
// which passes while the root holds no manifest. A direct upload to x/y
// still storing, which has saved none yet, has its files there; a version
// planted under x//y at its ID named them, tag-existing tagged them with no
// flag, and an expire rule deleted them. They are kept now, the run exits
// 1, and --allow-outside-objects tags them.
func TestTagExisting_KeepsTheFilesOfADirectUploadStillStoringUnderThePrefixCleaned(t *testing.T) {
	e := newUploadEmulator(t)
	const base = "cleaned2777"
	const typed, cleaned = base + "//y", base + "/y"
	id := e.uploadedIDWith(t, writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2777 round 7 a\n"}), typed,
		"--force-direct-upload")
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, typed, id)
	require.NoError(t, err)
	require.Len(t, m.Files, 1)
	require.Empty(t, m.Chunks, "the upload must be direct")

	// The plant: a version under x//y at the ID of an upload to x/y still
	// storing, which names its files.
	const storing = "20991231-0000000000002778"
	m.UploadID = storing
	m.Files[0].S3Key = strings.ReplaceAll(m.Files[0].S3Key, id, storing)
	e.storeManifest2777(t, m)
	victim := cleaned + "/uploads/" + storing + "/files/a.txt"
	e.putObject(t, victim, "cargoship-test 2777 round 7: a file of a direct upload still storing\n")

	for _, args := range [][]string{{"--dry-run"}, nil} {
		out, err := e.tagExisting(t, typed, args...)
		t.Log(out)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.Empty(t, e.tags(t, victim)[lifecycle.ChunkTagKey], "%v: the storing upload's file must not be tagged:\n%s",
			args, out)
		assert.Contains(t, out, "s3://"+e.bucket+"/"+victim, "%v", args)
		assert.Contains(t, out, "the root of upload "+storing+" under the prefix with its // or . or .. collapsed, which "+
			"holds no manifest", "%v", args)
		assert.Contains(t, out, "a direct upload to s3://"+e.bucket+"/"+cleaned+" still storing", "%v", args)
	}
	out, err := e.tagExisting(t, typed, "--allow-outside-objects")
	t.Log(out)
	assert.Equal(t, lifecycle.ChunkTagValue, e.tags(t, victim)[lifecycle.ChunkTagKey], "the flag tags it:\n%s", out)
	// The plant names the file at its own key under the prefix as typed too,
	// where nothing is stored: that alone fails the run, and nothing is kept.
	require.Error(t, err, "%s", out)
	assert.Contains(t, out, typed+"/uploads/"+storing+"/files/a.txt: read tags: ")
	assert.Contains(t, out, "failed:          1\n")
	assert.NotContains(t, out, "kept:            ")
}

// TestTagExisting_TagsACompactionsAncestorsOnlyWithTheFlag pins the #2777
// review, round 3: a version a prune before v0.55.0 compacted records no
// compaction in its manifest, only in the backup that prune keeps beside it,
// so with that backup gone its pruned ancestors' chunks, in their roots,
// which hold no manifest, were kept whatever the flags, and every run exited
// 1. They are kept without --allow-outside-objects, which the reason names
// with what it vouches for, that nothing is storing to the prefix, and
// tagged with it. Round 4, finding 2: so are those of a version that records
// its compaction, which v0.54.0 tagged with no flag, as a planted manifest
// can claim one.
func TestTagExisting_TagsACompactionsAncestorsOnlyWithTheFlag(t *testing.T) {
	const line = "cargoship-test 2777 tag-existing old compaction ..................\n"
	e := newUploadEmulator(t)
	const prefix = "oldprune2777"
	src := writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.bin", bigFile("b "+line, 6), time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)
	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", ms[0].DatasetID,
		"--keep-last", "1", "--region", testRegion, "--force")
	require.NoError(t, err, out)
	ms = e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1, "prune compacted the chain into one version")
	m := ms[0]
	require.NotNil(t, m.Compaction, "prune records the compaction")
	var ancestors []string
	objects := dataObjectKeys([]*manifest.Manifest{m}, prefix)
	for _, o := range objects {
		if !strings.HasPrefix(o.key, prefix+"/uploads/"+m.UploadID+"/") {
			ancestors = append(ancestors, o.key)
		}
	}
	require.NotEmpty(t, ancestors, "the compacted version names its pruned ancestor's chunks in their roots")

	untagged := func(what string) {
		t.Helper()
		for _, args := range [][]string{{"--dry-run"}, nil} {
			out, err := e.tagExisting(t, prefix, args...)
			t.Log(out)
			require.Error(t, err, "%s, %v:\n%s", what, args, out)
			assert.Equal(t, ExitError, ExitCode(err), "%s, %v: %v", what, args, err)
			assert.ErrorContains(t, err, "kept untagged", "%s, %v", what, args)
			assert.ErrorContains(t, err, "--allow-outside-objects", "%s, %v", what, args)
			assert.ErrorContains(t, err, "nothing is storing to the prefix", "%s, %v: the reason says what the flag vouches for",
				what, args)
			for _, k := range ancestors {
				assert.Empty(t, e.tags(t, k)[lifecycle.ChunkTagKey], "%s, %v: %s must not be tagged without the flag", what, args, k)
			}
		}
	}
	untagged("a compaction it records")

	// As a prune before v0.55.0 left it, with its backup deleted since.
	m.Compaction = nil
	e.storeManifest2777(t, m)
	untagged("a compaction its backup records")
	backups := 0
	for _, k := range e.keys(t, prefix+"/uploads/"+m.UploadID) {
		if strings.HasSuffix(k, manifest.CompactionBackupSuffix) {
			e.deleteKeys(t, k)
			backups++
		}
	}
	require.Positive(t, backups, "prune keeps a backup beside the version it compacts")
	untagged("a compaction whose backup is gone")
	out, err = e.tagExisting(t, prefix, "--allow-outside-objects")
	require.NoError(t, err, out)
	for _, o := range objects {
		assert.Equal(t, lifecycle.ChunkTagValue, e.tags(t, o.key)[lifecycle.ChunkTagKey], "%s must be tagged with the flag:\n%s",
			o.key, out)
	}
}
