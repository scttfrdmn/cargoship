//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// datasetOf2662 syncs a.txt and b.txt under prefix, outside KMS, then a.txt
// changed, and returns the two versions, oldest first.
func (e *uploadEmulator) datasetOf2662(t *testing.T, prefix string) (v1, v2 *manifest.Manifest) {
	t.Helper()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2662 a\n", "b.txt": "cargoship-test 2662 b\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "a.txt", "cargoship-test 2662 a, changed\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	vs := e.versions2662(t, prefix)
	require.Len(t, vs, 2)
	return vs[0], vs[1]
}

// versions2662 returns the versions stored under prefix, oldest first, as
// deletionTestVersions does, at the bucket root too.
func (e *uploadEmulator) versions2662(t *testing.T, prefix string) []*manifest.Manifest {
	t.Helper()
	if prefix != "" {
		return deletionTestVersions(t, e, prefix)
	}
	var out []*manifest.Manifest
	for _, k := range allBucketKeys(t, e) {
		id, name, ok := manifest.UploadIDFromKey(manifest.UploadsPrefix(""), k)
		if !ok || name != manifest.ManifestFileNameGZ {
			continue
		}
		m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, "", id)
		require.NoError(t, err)
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b *manifest.Manifest) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out
}

// plantKey2662 stores v1's manifest again, with its a.txt entry naming the
// object at key (under prefix) instead, as anyone who may PutObject under the
// prefix can. A read trusts it as it trusts v1: nothing here is under a KMS
// key.
func (e *uploadEmulator) plantKey2662(t *testing.T, prefix string, v1 *manifest.Manifest, key string) {
	t.Helper()
	planted := *v1
	planted.Files = slices.Clone(v1.Files)
	i := slices.IndexFunc(planted.Files, func(f manifest.FileEntry) bool { return filepath.Base(f.Path) == "a.txt" })
	require.GreaterOrEqual(t, i, 0, "v1 stores a.txt")
	rel := key
	if prefix != "" {
		var ok bool
		rel, ok = strings.CutPrefix(key, prefix+"/")
		require.True(t, ok, "%s is under %s", key, prefix)
	}
	planted.Files[i].S3Key = rel
	require.Equal(t, key, manifest.NewObjectKeys(&planted, prefix).Key(rel), "the entry names %s", key)
	body, err := planted.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, v1.UploadID, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(body)})
	require.NoError(t, err)
}

// otherUpload2662 uploads a tree of its own under prefix, another dataset's
// one version, and returns its manifest.
func (e *uploadEmulator) otherUpload2662(t *testing.T, prefix string) *manifest.Manifest {
	t.Helper()
	before := deletionTestVersions(t, e, prefix)
	src := writeSourceTree(t, map[string]string{"other.txt": "cargoship-test 2662 another upload\n"})
	out, err := e.upload(t, src, prefix)
	require.NoError(t, err, out)
	for _, m := range deletionTestVersions(t, e, prefix) {
		if !slices.ContainsFunc(before, func(b *manifest.Manifest) bool { return b.UploadID == m.UploadID }) {
			return m
		}
	}
	require.FailNow(t, "the upload stored no manifest")
	return nil
}

// TestPrune_DeletesNothingOutsideThePrunedVersions pins #2662: prune deleted
// every object a pruned version's manifest names that no kept version needs,
// wherever it is. A manifest planted over v1 by anyone who may PutObject
// under the prefix, its a.txt entry naming another object of the bucket, had
// `dataset prune --keep-last 1 --force` delete that object, exit 0, and leave
// v1's own a.txt billed, named by nothing. Prune now refuses, exit 1, with
// nothing changed, in a dry run too, when an object it would delete is
// outside the roots the pruned versions store their objects in: in no
// upload's root, another upload's manifest object, or in the root of an
// upload whose manifest is stored there. --allow-outside-objects takes the
// first, as a direct upload before v0.31.0 stored its files there, and names
// it, and leaves the others in place, as another upload's, and prunes the
// rest. One another manifest names is kept, and the prune goes on, as
// v0.54.0 kept it.
func TestPrune_DeletesNothingOutsideThePrunedVersions(t *testing.T) {
	tests := []struct {
		name string
		// target returns the key the plant names, given the prefix and
		// another upload stored there.
		target func(prefix string, other *manifest.Manifest) string
		// named is set when another manifest names target: prune keeps it
		// and goes on.
		named bool
		why   string
		// taken is whether --allow-outside-objects deletes target: else it
		// leaves it in place, and says so.
		taken bool
	}{
		{name: "an object in no upload's root", why: "in no upload's root", taken: true,
			target: func(prefix string, _ *manifest.Manifest) string { return prefix + "/notes/keep.txt" }},
		{name: "another upload's object its manifest doesn't name",
			why: "whose manifest is stored there",
			target: func(prefix string, other *manifest.Manifest) string {
				return manifest.UploadKey(prefix, other.UploadID, "extra.txt")
			}},
		{name: "another upload's manifest", why: "manifest object",
			target: func(prefix string, other *manifest.Manifest) string {
				return manifest.UploadKey(prefix, other.UploadID, manifest.ManifestFileNameGZ)
			}},
		{name: "another upload's object its manifest names", named: true,
			target: func(prefix string, other *manifest.Manifest) string { return namedDataKeys2614(other, prefix)[0] }},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "prune-containment-2662-" + string(rune('a'+i))
			v1, v2 := e.datasetOf2662(t, prefix)
			other := e.otherUpload2662(t, prefix)
			target := tt.target(prefix, other)
			if !slices.Contains(e.keys(t, prefix), target) {
				e.putObject(t, target, "cargoship-test 2662 not the dataset's\n")
			}
			targetBody := e.objectBody(t, target)
			e.plantKey2662(t, prefix, v1, target)
			before := e.keys(t, prefix)
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + other.UploadID

			for _, dry := range []bool{true, false} {
				var args []string
				if dry {
					args = append(args, "--dry-run")
				}
				out, err := e.prune2614(t, prefix, v2.DatasetID, args...)
				t.Log(out)
				if tt.named {
					require.NoError(t, err, "dry run %v: another manifest names it, so prune keeps it and goes on:\n%s",
						dry, out)
					continue
				}
				if err == nil {
					t.Errorf("dry run %v: prune passed, exit 0, and %s is stored: %v", dry, target,
						slices.Contains(e.keys(t, prefix), target))
					continue
				}
				assert.Equal(t, ExitError, ExitCode(err), "%v", err)
				assert.ErrorContains(t, err, "refusing to prune dataset "+v2.DatasetID+", so nothing was changed")
				assert.ErrorContains(t, err, "s3://"+e.bucket+"/"+target)
				assert.ErrorContains(t, err, tt.why)
				assert.ErrorContains(t, err, "issues/2662")
				assert.ErrorContains(t, err, "--allow-outside-objects")
				assert.Equal(t, before, e.keys(t, prefix), "dry run %v: nothing written or deleted", dry)
			}
			if tt.named {
				assert.Equal(t, targetBody, e.objectBody(t, target), "the object the plant names is as it was")
				out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
				require.NoError(t, err, "the other upload reads as before:\n%s", out)
				return
			}

			// --allow-outside-objects: the dry run names it and changes
			// nothing; the prune takes it, or leaves it as another upload's.
			out, err := e.prune2614(t, prefix, v2.DatasetID, "--allow-outside-objects", "--dry-run")
			t.Log(out)
			require.NoError(t, err, "the flag prunes past it:\n%s", out)
			assert.Contains(t, out, "s3://"+e.bucket+"/"+target)
			if tt.taken {
				assert.Contains(t, out, "Outside: 1 object(s)")
			} else {
				assert.Contains(t, out, "Not deleted: 1 object(s)")
			}
			assert.Equal(t, before, e.keys(t, prefix), "a dry run writes and deletes nothing")
			out, err = e.prune2614(t, prefix, v2.DatasetID, "--allow-outside-objects")
			t.Log(out)
			require.NoError(t, err, out)
			assert.Contains(t, out, "s3://"+e.bucket+"/"+target, "the prune names it")
			_, err = manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, v1.UploadID)
			assert.True(t, manifest.IsNotFound(err), "v1 is pruned: %v", err)
			if tt.taken {
				assert.NotContains(t, e.keys(t, prefix), target, "the flag deletes it with the versions")
				return
			}
			assert.Equal(t, targetBody, e.objectBody(t, target), "the flag never deletes another upload's")
			out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
			require.NoError(t, err, "the other upload reads as before:\n%s", out)
		})
	}
}

// TestPrune_DeletesTheObjectsACompactedVersionNamesInItsAncestorsRoots pins
// what #2662 leaves as it was: a version an earlier prune compacted names its
// pruned ancestors' objects in their roots, which hold no manifest once that
// prune is done (#1022). A prune that removes the compacted version deletes
// them, as before, exit 0.
func TestPrune_DeletesTheObjectsACompactedVersionNamesInItsAncestorsRoots(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-compacted-roots-2662"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2662 a\n", "b.txt": "cargoship-test 2662 b\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "a.txt", "cargoship-test 2662 a, changed\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.txt", "cargoship-test 2662 b, changed\n", time.Now().Add(-2*time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	v1, v3 := vs[0], vs[2]
	b1 := ""
	for _, f := range v1.Files {
		if filepath.Base(f.Path) == "b.txt" {
			b1 = manifest.NewObjectKeys(v1, prefix).Key(f.S3Key)
		}
	}
	require.NotEmpty(t, b1)

	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", v1.DatasetID,
		"--keep-last", "2", "--force", "--region", testRegion)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload")
	require.Contains(t, e.keys(t, prefix), b1, "the compaction of v2 names v1's b.txt")

	out, err = e.prune2614(t, prefix, v1.DatasetID)
	require.NoError(t, err, "the compacted version names its pruned ancestor's objects in that root:\n%s", out)
	assert.NotContains(t, e.keys(t, prefix), b1, "and that prune deletes them")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v3.UploadID
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
}

// TestPrune_AsksAgainBeforeItDeletesWhetherAnUploadIsStoredThere pins the
// check #2662 makes once more before the deletes: an object a pruned
// version names in the root of an upload that holds no manifest is taken as
// a pruned ancestor's, which a compacted version names (#1022). An upload
// whose manifest is stored there once the plan is made, here as prune backs
// up the version it compacts, is another upload's, and prune refuses with
// nothing deleted, as at the plan.
func TestPrune_AsksAgainBeforeItDeletesWhetherAnUploadIsStoredThere(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprintf("--allow-outside-objects=%v", allow), func(t *testing.T) {
			asksAgain2662(t, allow)
		})
	}
}

// asksAgain2662 is TestPrune_AsksAgainBeforeItDeletesWhetherAnUploadIsStoredThere,
// with --allow-outside-objects when allow: it leaves the object in place,
// says so, and prunes the rest.
func asksAgain2662(t *testing.T, allow bool) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "prune-containment-again-2662"
	v1, v2 := e.datasetOf2662(t, prefix)
	other := e.otherUpload2662(t, prefix)
	id, err := manifest.NewUploadID(time.Now())
	require.NoError(t, err)
	extra := manifest.UploadKey(prefix, id, "extra.txt")
	e.putObject(t, extra, "cargoship-test 2662 an upload's, stored before its manifest\n")
	e.plantKey2662(t, prefix, v1, extra)
	late := *other
	late.UploadID = id
	body, err := late.ToJSONCompressed()
	require.NoError(t, err)
	var stored bool
	compactionHook(t, isBackupCopy, true, func(*http.Request) {
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(body)})
		stored = err == nil
	})

	var args []string
	if allow {
		args = append(args, "--allow-outside-objects")
	}
	out, err := e.prune2614(t, prefix, v2.DatasetID, args...)
	t.Log(out)
	require.True(t, stored, "the upload's manifest was stored as prune backed up the version it compacts")
	if allow {
		require.NoError(t, err, out)
		assert.Contains(t, out, "Not deleted (an upload's manifest was stored in their root since the plan): 1 object(s)")
		assert.Contains(t, out, "s3://"+e.bucket+"/"+extra)
		assert.Contains(t, e.keys(t, prefix), extra, "the object is as it was")
		return
	}
	require.Error(t, err, "prune deleted an object in the root of an upload whose manifest is stored there:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "so nothing was deleted (the compacted versions are valid)")
	assert.ErrorContains(t, err, "s3://"+e.bucket+"/"+extra)
	assert.ErrorContains(t, err, "whose manifest is stored there")
	assert.Contains(t, e.keys(t, prefix), extra, "the object is as it was")
}
