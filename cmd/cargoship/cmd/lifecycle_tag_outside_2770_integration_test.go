//go:build integration

package cmd

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// noneTagged2770 checks that no object of the emulator's bucket carries the
// chunk tag.
func noneTagged2770(t *testing.T, e *uploadEmulator, what string) {
	t.Helper()
	for _, k := range bucketKeys2663(t, e) {
		assert.Empty(t, e.tags(t, k)[lifecycle.ChunkTagKey], "%s: %s must not be tagged", what, k)
	}
}

// TestTagExisting_RefusesAPlantedManifestsObjectsOutsideItsRoots pins
// #2770. lifecycle tag-existing tagged every key a manifest under the prefix
// names, and a chunk's prior key (#1637) when the chunk isn't at its key, so
// a manifest planted by anyone who may PutObject there had the operator's
// tag-existing tag any object under the prefix, or, from a bucket root, any
// object of the bucket, and exit 0: every lifecycle rule that selects the
// tag then transitioned or expired it. Now it refuses, exit 1, in a dry run
// too, and tags nothing, naming the first object, quoted, and each.
// --allow-outside-objects tags one in no upload's root, as a direct upload
// before v0.31.0 stored its files there; it never tags another upload's.
func TestTagExisting_RefusesAPlantedManifestsObjectsOutsideItsRoots(t *testing.T) {
	const line = "cargoship-test 2770 tag-existing ................................\n"
	refused := func(t *testing.T, e *uploadEmulator, prefix string, args []string, first string, want ...string) {
		t.Helper()
		out, err := e.tagExisting(t, prefix, args...)
		t.Log(out)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.ErrorContains(t, err, "refusing to tag the data objects under s3://"+e.bucket+"/"+prefix+", so nothing was "+
			"tagged", "%v", args)
		assert.ErrorContains(t, err, fmt.Sprintf("the first %q", "s3://"+e.bucket+"/"+first), "%v", args)
		assert.ErrorContains(t, err, "--allow-outside-objects", "%v", args)
		for _, w := range want {
			assert.ErrorContains(t, err, w, "%v", args)
		}
		noneTagged2770(t, e, fmt.Sprint(args))
	}

	t.Run("named directly", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "tag2770"
		require.NoError(t, e.sync(t, writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)}), prefix))
		ms := e.manifestsUnder(t, prefix)
		require.Len(t, ms, 1)
		m := ms[0]
		victim := prefix + "/notes/keep.txt"
		e.putObject(t, victim, "cargoship-test 2770: an object under the prefix no manifest names\n")
		e.plantKey2653(t, m, "notes/keep.txt")

		for _, args := range [][]string{{"--dry-run"}, nil} {
			refused(t, e, prefix, args, victim,
				"- s3://"+e.bucket+"/"+victim+", named by upload "+m.UploadID+": in no upload's root")
		}
		out, err := e.tagExisting(t, prefix, "--allow-outside-objects")
		require.NoError(t, err, out)
		assert.Equal(t, lifecycle.ChunkTagValue, e.tags(t, victim)[lifecycle.ChunkTagKey], "the flag tags it:\n%s", out)
		assert.Contains(t, out, "outside roots:", "and names it")
		assert.Contains(t, out, "s3://"+e.bucket+"/"+victim)
	})

	t.Run("another dataset's object, named directly", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "tag2770b"
		require.NoError(t, e.sync(t, writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)}), prefix))
		ms := e.manifestsUnder(t, prefix)
		require.Len(t, ms, 1)
		m := ms[0]
		const nested = prefix + "/sub"
		require.NoError(t, e.sync(t, writeSourceTree(t, map[string]string{"b.bin": bigFile("sub "+line, 6)}), nested))
		subs := e.manifestsUnder(t, nested)
		require.Len(t, subs, 1)
		require.NotEmpty(t, subs[0].Chunks, "the nested dataset must be chunked")
		victim := manifest.ResolveObjectKey(nested, e.bucket, subs[0].Chunks[0].S3Key)
		require.True(t, strings.HasPrefix(victim, nested+"/uploads/"+subs[0].UploadID+"/"), victim)
		e.plantKey2653(t, m, strings.TrimPrefix(victim, prefix+"/"))
		root := "s3://" + e.bucket + "/" + nested + "/uploads/" + subs[0].UploadID + "/"

		for _, args := range [][]string{{"--dry-run"}, nil} {
			refused(t, e, prefix, args, victim,
				"- s3://"+e.bucket+"/"+victim+", named by upload "+m.UploadID+": in "+root+", the root of an upload "+
					"whose manifest is stored there")
		}
		out, err := e.tagExisting(t, prefix, "--allow-outside-objects")
		require.Error(t, err, "the flag never tags another upload's object:\n%s", out)
		assert.Empty(t, e.tags(t, victim)[lifecycle.ChunkTagKey], "the nested dataset's chunk must not be tagged:\n%s", out)
		assert.Contains(t, out, "may be another upload's", "it says why")

		// #2777 review, 4: nor while that upload's root holds no manifest,
		// as a run still storing it has saved none yet (#1691).
		for _, k := range e.keys(t, nested+"/uploads/"+subs[0].UploadID) {
			if strings.Contains(k[strings.LastIndex(k, "/")+1:], "manifest") {
				e.deleteKeys(t, k)
			}
		}
		out, err = e.tagExisting(t, prefix, "--allow-outside-objects")
		require.Error(t, err, "the flag never tags an upload's object with no manifest yet:\n%s", out)
		assert.Empty(t, e.tags(t, victim)[lifecycle.ChunkTagKey], "the nested dataset's chunk must not be tagged:\n%s", out)
		assert.Contains(t, out, "the root of an upload of a dataset inside the prefix, which holds no manifest yet")
	})

	t.Run("through a chunk's prior key", func(t *testing.T) {
		e := newUploadEmulator(t)
		require.NoError(t, e.sync(t, writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)}), ""))
		var v1 *manifest.Manifest
		for _, k := range bucketKeys2663(t, e) {
			if id, name, ok := strings.Cut(strings.TrimPrefix(k, "uploads/"), "/"); ok && name == manifest.ManifestFileNameGZ {
				m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, "", id)
				require.NoError(t, err)
				v1 = m
			}
		}
		require.NotNil(t, v1)
		require.NotEmpty(t, v1.Chunks, "v1 must be chunked")
		const victim = "notes/2770.txt"
		e.putObject(t, victim, "cargoship-test 2770: an object of the bucket no manifest here names\n")
		planted := e.plantPriorKey2663(t, v1, victim)

		for _, args := range [][]string{{"--dry-run"}, nil} {
			refused(t, e, "", args, victim,
				"- s3://"+e.bucket+"/"+victim+", the key a release before #1637 read s3://"+e.bucket+"/uploads/"+
					planted.UploadID+"/"+victim+" at, which upload "+planted.UploadID+" names: in no upload's root",
				"a balance --execute of a release from v0.42.0 to v0.51.1 stored the chunks it made at the key such a "+
					"release read them at")
		}
		out, err := e.tagExisting(t, "", "--allow-outside-objects")
		if err != nil {
			// The planted version's other chunks aren't stored.
			assert.NotContains(t, err.Error(), "refusing", out)
		}
		assert.Equal(t, lifecycle.ChunkTagValue, e.tags(t, victim)[lifecycle.ChunkTagKey], "the flag tags it:\n%s", out)
	})
}

// TestTagExisting_TagsAChainsAndACompactedVersionsObjects pins what #2777
// review, 2 keeps: a sync chain's versions, and a version prune compacted,
// which names its pruned ancestors' chunks in their roots, which hold no
// manifest, are tagged with no flag.
func TestTagExisting_TagsAChainsAndACompactedVersionsObjects(t *testing.T) {
	const line = "cargoship-test 2777 tag-existing chain ..........................\n"
	e := newUploadEmulator(t)
	const prefix = "chain2777"
	src := writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.bin", bigFile("b "+line, 6), time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)

	tagged := func(what string, across bool) {
		t.Helper()
		out, err := e.tagExisting(t, prefix)
		require.NoError(t, err, "%s:\n%s", what, out)
		another := false
		for _, m := range e.manifestsUnder(t, prefix) {
			for _, o := range dataObjectKeys([]*manifest.Manifest{m}, prefix) {
				another = another || !strings.HasPrefix(o.key, prefix+"/uploads/"+m.UploadID+"/")
				assert.Equal(t, lifecycle.ChunkTagValue, e.tags(t, o.key)[lifecycle.ChunkTagKey], "%s: %s must be tagged:\n%s",
					what, o.key, out)
			}
		}
		if across {
			assert.True(t, another, "%s: it names an object in another version's root", what)
		}
	}
	tagged("the chain", false)

	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", ms[0].DatasetID,
		"--keep-last", "1", "--region", testRegion, "--force")
	require.NoError(t, err, out)
	require.Len(t, e.manifestsUnder(t, prefix), 1, "prune compacted the chain into one version")
	tagged("the compacted version", true)
}
