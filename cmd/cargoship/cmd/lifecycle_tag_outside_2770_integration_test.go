//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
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

// TestTagExisting_KeepsAPlantedManifestsObjectsOutsideItsRoots pins
// #2770. lifecycle tag-existing tagged every key a manifest under the prefix
// names, and a chunk's prior key (#1637) when the chunk isn't at its key, so
// a manifest planted by anyone who may PutObject there had the operator's
// tag-existing tag any object under the prefix, or, from a bucket root, any
// object of the bucket, and exit 0: every lifecycle rule that selects the
// tag then transitioned or expired it. Now it keeps that object untagged, in
// a dry run too, names it and why, quoted first in the error, tags the rest
// (the #2777 review, round 2) and exits 1. --allow-outside-objects tags one
// in no upload's root, as a direct upload before v0.31.0 stored its files
// there; it never tags another upload's, nor one in an upload's root of
// another dataset's tree (round 3). Round 8: such an object, which no flag
// tags, is kept and named, and fails nothing, as no flag changes what is
// done with it.
func TestTagExisting_KeepsAPlantedManifestsObjectsOutsideItsRoots(t *testing.T) {
	const line = "cargoship-test 2770 tag-existing ................................\n"
	kept := func(t *testing.T, e *uploadEmulator, prefix string, args []string, first string, outside bool, want ...string) {
		t.Helper()
		out, err := e.tagExisting(t, prefix, args...)
		t.Log(out)
		assert.Contains(t, out, "may have been planted by anyone who may write under the prefix", "%v", args)
		if outside {
			require.Error(t, err, "%v:\n%s", args, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
			assert.ErrorContains(t, err, "the manifests under s3://"+e.bucket+"/"+prefix+" name were kept untagged",
				"%v", args)
			assert.ErrorContains(t, err, fmt.Sprintf("the first %q", "s3://"+e.bucket+"/"+first), "%v", args)
			assert.ErrorContains(t, err, "--allow-outside-objects tags 1 of them", "%v", args)
		} else if err != nil {
			// Round 8: one no flag tags fails nothing.
			assert.NotContains(t, err.Error(), "kept untagged", "%v:\n%s", args, out)
		}
		for _, w := range want {
			assert.Contains(t, out, w, "%v", args)
		}
		assert.Empty(t, e.tags(t, first)[lifecycle.ChunkTagKey], "%v: %s must not be tagged", args, first)
		if len(args) > 0 && args[0] == "--dry-run" {
			noneTagged2770(t, e, fmt.Sprint(args))
		}
	}
	// restTagged checks that every other object m names is tagged.
	restTagged := func(t *testing.T, e *uploadEmulator, prefix string, m *manifest.Manifest, victim string) {
		t.Helper()
		for _, o := range dataObjectKeys([]*manifest.Manifest{m}, prefix) {
			if o.key != victim {
				assert.Equal(t, lifecycle.ChunkTagValue, e.tags(t, o.key)[lifecycle.ChunkTagKey], "%s must be tagged", o.key)
			}
		}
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
			kept(t, e, prefix, args, victim, true,
				"s3://"+e.bucket+"/"+victim+", named by upload "+m.UploadID+": it is in no upload's root")
		}
		restTagged(t, e, prefix, m, victim)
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
		subSrc := writeSourceTree(t, map[string]string{"b.bin": bigFile("sub "+line, 6)})
		require.NoError(t, e.sync(t, subSrc, nested))
		subs := e.manifestsUnder(t, nested)
		require.Len(t, subs, 1)
		require.NotEmpty(t, subs[0].Chunks, "the nested dataset must be chunked")
		victim := manifest.ResolveObjectKey(nested, e.bucket, subs[0].Chunks[0].S3Key)
		require.True(t, strings.HasPrefix(victim, nested+"/uploads/"+subs[0].UploadID+"/"), victim)
		e.plantKey2653(t, m, strings.TrimPrefix(victim, prefix+"/"))
		root := nested + "/uploads/" + subs[0].UploadID + "/"

		want := "s3://" + e.bucket + "/" + victim + ", named by upload " + m.UploadID + ": it is in s3://" + e.bucket + "/" +
			root + ", the root of an upload in another dataset's uploads/ tree"
		for _, args := range [][]string{{"--dry-run"}, nil, {"--allow-outside-objects"}} {
			kept(t, e, prefix, args, victim, false, want)
		}
		restTagged(t, e, prefix, m, victim)

		// The #2777 review, round 9: an object no flag tags fails nothing,
		// so the run's summary of it goes to stderr as a warning, as a
		// failing run's error does, and --json's stdout stays JSON.
		var stdout, stderr bytes.Buffer
		c := NewLifecycleCmd()
		c.SetArgs([]string{"tag-existing", "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--json"})
		c.SetOut(&stdout)
		c.SetErr(&stderr)
		c.SilenceUsage = true
		require.NoError(t, c.Execute(), "stdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
		assert.True(t, json.Valid(stdout.Bytes()), "stdout is the report alone:\n%s", stdout.String())
		assert.Contains(t, stderr.String(), "were kept untagged", "stderr says them")
		assert.Contains(t, stderr.String(), fmt.Sprintf("the first %q", "s3://"+e.bucket+"/"+victim))
		assert.Contains(t, stderr.String(), "No flag tags 1 of them")

		// #2777 review, 4: nor while that upload's root holds no manifest,
		// as a run still storing it has saved none yet (#1691). Round 3:
		// whatever the rest of its dataset's tree holds.
		for _, k := range e.keys(t, nested+"/uploads/"+subs[0].UploadID) {
			if strings.Contains(k[strings.LastIndex(k, "/")+1:], "manifest") {
				e.deleteKeys(t, k)
			}
		}
		require.Empty(t, e.manifestsUnder(t, nested), "the nested dataset holds no manifest")
		kept(t, e, prefix, []string{"--allow-outside-objects"}, victim, false, want)
	})

	// Since the format floor (#3166) the planted version, which claims
	// format 2.0, as a writer before #1637 wrote it, carries no floor: it is
	// an unreadable manifest, so none of its keys, the prior key's victim
	// among them, is tagged, with the flag or not, and the run exits 1.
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

		for _, args := range [][]string{{"--dry-run"}, nil, {"--allow-outside-objects"}} {
			out, err := e.tagExisting(t, "", args...)
			t.Log(out)
			require.Error(t, err, "%v:\n%s", args, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
			assert.ErrorContains(t, err, planted.UploadID, "%v: it names the planted version", args)
			assert.ErrorContains(t, err, floor.Message, "%v", args)
			assert.Empty(t, e.tags(t, victim)[lifecycle.ChunkTagKey], "%v: %s must not be tagged", args, victim)
			if args != nil && args[0] == "--dry-run" {
				noneTagged2770(t, e, fmt.Sprint(args))
			}
		}
		restTagged(t, e, "", v1, "")
	})
}

// TestTagExisting_TagsAChainsAndACompactedVersionsObjects pins what #2777
// review, 2 keeps: a sync chain's versions are tagged with no flag. A
// version prune compacted names its pruned ancestors' chunks in their roots,
// which hold no manifest: round 4, finding 2, those are tagged only with
// --allow-outside-objects, as a planted manifest can claim a compaction.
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

	tagged := func(what string, across bool, args ...string) {
		t.Helper()
		out, err := e.tagExisting(t, prefix, args...)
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
	// The chain's run tagged the ancestor's chunks, so they are named, and
	// fail nothing (the #2777 review, round 8, finding 1).
	out, err = e.tagExisting(t, prefix)
	require.NoError(t, err, out)
	assert.Contains(t, out, "holds no manifest: it may be the chunk of an upload still storing")
	assert.Contains(t, out, "it already carries the tag")
	tagged("the compacted version", true, "--allow-outside-objects")
}
