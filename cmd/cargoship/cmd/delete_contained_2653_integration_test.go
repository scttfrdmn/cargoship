//go:build integration

package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// plantKey2653 stores m in place of its upload's manifest, as anyone who may
// PutObject in the bucket can, with its first data object's key changed to
// at, an object of the bucket under the prefix that no manifest names:
// with no SSE requested, so outside KMS.
func (e *uploadEmulator) plantKey2653(t *testing.T, m *manifest.Manifest, at string) {
	t.Helper()
	if len(m.Chunks) > 0 {
		m.Chunks[0].S3Key = at
		for i := range m.Files {
			if m.Files[i].ChunkID == m.Chunks[0].ID {
				m.Files[i].S3Key = at
			}
		}
	} else {
		m.Files[0].S3Key = at
	}
	body, err := m.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(m.Prefix, m.UploadID, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(body)})
	require.NoError(t, err)
}

// TestDelete_RefusesAManifestNamingObjectsOutsideItsRoots pins #2653: delete
// removed the keys the upload's manifest names wherever they are, so a
// manifest planted by anyone who may PutObject, naming p/notes/keep.txt, an
// object no manifest names, had the operator's delete remove it, exit 0. It
// refuses now, in a dry run too, exit 1, and deletes nothing, the manifest
// neither, naming the object; --allow-outside-objects deletes it with the
// upload, for an operator who has checked that the manifest is genuine.
func TestDelete_RefusesAManifestNamingObjectsOutsideItsRoots(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "contained2653"
	require.NoError(t, e.sync(t, writeSourceTree(t, map[string]string{"a.txt": "aaaa", "b.txt": "bbbb"}), prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 1)
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, vs[0].UploadID)
	require.NoError(t, err)
	keep := prefix + "/notes/keep.txt"
	e.putObject(t, keep, "not cargoship's")
	e.plantKey2653(t, m, "notes/keep.txt")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m.UploadID
	before := e.keys(t, prefix)

	for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
		out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion}, args...)...)
		t.Log(out)
		require.Error(t, err, "%v: the manifest names an object outside the upload:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.ErrorContains(t, err, "refusing to delete upload "+m.UploadID+", so nothing was deleted, its manifest neither")
		assert.ErrorContains(t, err, "outside every root this upload")
		assert.ErrorContains(t, err, "- s3://"+e.bucket+"/"+keep, "%v: it names the object", args)
		assert.ErrorContains(t, err, "--allow-outside-objects")
		assert.Equal(t, before, e.keys(t, prefix), "%v: nothing deleted", args)
	}

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes", "--allow-outside-objects")
	t.Log(out)
	require.NoError(t, err, out)
	assert.Empty(t, e.keys(t, prefix), "the upload and the object its manifest names, with consent")
}

// TestDelete_RefusesAPlantedManifestOfDataUnderAKey pins #2653's guard: the
// manifest delete reads was trusted however it was stored. One of an upload
// under a KMS key, stored again outside KMS by anyone who may PutObject, is
// refused now, as every read refuses it, exit 1, with nothing deleted.
// --trust-plaintext-manifest gets past the guard only: what the manifest
// names outside the upload's roots still refuses it, until
// --allow-outside-objects too.
func TestDelete_RefusesAPlantedManifestOfDataUnderAKey(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "contained2653-kms"
	key := e.newKey(t)
	src := t.TempDir()
	for i := range 4 {
		buf := make([]byte, 4096)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%03d.dat", i)), buf, 0o600))
	}
	out, err := e.upload(t, src, prefix, "--direct-upload=false", "--shard-count", "2", "--kms-key-id", key)
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	m := ms[0]
	keep := prefix + "/notes/keep.txt"
	e.putObject(t, keep, "not cargoship's")
	e.plantKey2653(t, m, "notes/keep.txt")
	before := e.keys(t, prefix)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m.UploadID

	for _, args := range [][]string{{"--dry-run"}, {"--yes"}, {"--yes", "--allow-outside-objects"}} {
		out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion}, args...)...)
		t.Log(out)
		require.Error(t, err, "%v: the manifest isn't stored under its data's key:\n%s", args, out)
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade, "%v", args)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.ErrorContains(t, err, "refusing to delete upload "+m.UploadID+", so nothing was deleted")
		assert.Equal(t, before, e.keys(t, prefix), "%v: nothing deleted", args)
	}

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes", "--trust-plaintext-manifest")
	t.Log(out)
	require.Error(t, err, "still outside its roots:\n%s", out)
	assert.ErrorContains(t, err, "- s3://"+e.bucket+"/"+keep)
	assert.Equal(t, before, e.keys(t, prefix), "nothing deleted")
}

// TestDelete_TakesNothingOfAnotherUploadsRoot: of the objects a manifest
// names in another upload's uploads/<id>/, delete takes only those of a
// version prune deleted, whose root holds no manifest under any spelling of
// the prefix and has been quiet for orphanQuietPeriod (#2653, and its
// review: a plant naming a chunk of an upload that has saved no manifest
// yet, #1691, or the files of one whose manifest is under p//uploads/, had
// delete take them). One in the root of an upload whose manifest is stored
// there refuses the delete, and --allow-outside-objects leaves it in place;
// one in a root a run may still be storing refuses it whatever the flags.
// None is "stranded" by the delete: it refuses before the guard of the
// uploads that name it.
//
// The #2663 review, round 5, B5: one that another upload's manifest here
// names is that upload's, which v0.54.0 kept, deleting the rest. It is
// kept with no flag, listed as Not deleted, and the rest deleted.
func TestDelete_TakesNothingOfAnotherUploadsRoot(t *testing.T) {
	const (
		taken   = "taken"   // --allow-outside-objects deletes it with the upload
		kept    = "kept"    // that flag deletes the upload and leaves it in place
		refused = "refused" // that flag refuses too
		named   = "named"   // kept with no flag, and the upload deleted
	)
	for _, tc := range []struct {
		name string
		// plant stores what the planted manifest names, given the
		// emulator, the prefix and the other upload's ID, and returns its
		// key relative to the prefix.
		plant func(t *testing.T, e *uploadEmulator, prefix, other string) string
		flag  string // what --allow-outside-objects does with it
		says  string
	}{
		{"another upload's manifest", func(t *testing.T, _ *uploadEmulator, _, other string) string {
			return manifest.UploadKey("", other, manifest.ManifestFileNameGZ)
		}, kept, "another upload whose manifest is stored there"},
		{"another upload's data", func(t *testing.T, e *uploadEmulator, prefix, other string) string {
			for _, k := range e.keys(t, prefix+"/uploads/"+other) {
				if strings.Contains(k, "/files/") {
					return strings.TrimPrefix(k, prefix+"/")
				}
			}
			require.FailNow(t, "no file of the other upload")
			return ""
		}, named, ""},
		{"a file of an upload whose manifest is under p//uploads/", func(t *testing.T, e *uploadEmulator, prefix, _ string) string {
			const id = "20261201-aaaaaaaaaaaaaaaa"
			b, err := manifest.NewBuilder(id, "/src", e.bucket, prefix, testRegion)
			require.NoError(t, err)
			body, err := b.Finalize().ToJSONCompressed()
			require.NoError(t, err)
			e.putObject(t, prefix+"//uploads/"+id+"/"+manifest.ManifestFileNameGZ, string(body))
			e.putObject(t, prefix+"/uploads/"+id+"/files/c.txt", "cargoship-test 2653 its file\n")
			return "uploads/" + id + "/files/c.txt"
		}, kept, "another upload whose manifest is stored there"},
		{"a chunk of an upload that saved no manifest yet", func(t *testing.T, e *uploadEmulator, prefix, _ string) string {
			const id = "20261201-bbbbbbbbbbbbbbbb"
			e.putObject(t, prefix+"/uploads/"+id+"/shard-0/chunk-0.tar.zst", "a running upload's chunk")
			return "uploads/" + id + "/shard-0/chunk-0.tar.zst"
		}, refused, "a run may still be storing that upload"},
		{"a chunk of an upload storing another now", func(t *testing.T, e *uploadEmulator, prefix, _ string) string {
			const id = "20261201-cccccccccccccccc"
			e.putObject(t, prefix+"/uploads/"+id+"/shard-0/chunk-0.tar.zst", "a running upload's chunk")
			e.openMultipart(t, prefix+"/uploads/"+id+"/shard-0/chunk-1.tar.zst")
			staleListing(t, nil) // its chunk was stored long ago
			return "uploads/" + id + "/shard-0/chunk-0.tar.zst"
		}, refused, "a run may still be storing that upload"},
		// #2663 review, finding 4: an upload held rooted, whose manifest is
		// under /p/uploads/<id>/ and its chunk under p/uploads/<id>/, is
		// live: the delete took its chunk as a pruned version's.
		{"a chunk of an upload held rooted, whose manifest is under /p/uploads/", func(t *testing.T, e *uploadEmulator, prefix, _ string) string {
			const id = "20261201-dddddddddddddddd"
			e.heldRooted2663(t, prefix, id)
			staleListing(t, nil) // its chunk was stored long ago
			return "uploads/" + id + "/shard-0/chunk-0.tar.zst"
		}, kept, "another upload whose manifest is stored there"},
		{"a chunk of an upload held rooted, where S3 denies listing /p/uploads/", func(t *testing.T, e *uploadEmulator, prefix, _ string) string {
			const id = "20261201-eeeeeeeeeeeeeeee"
			e.heldRooted2663(t, prefix, id)
			agedRootedListEndpoint2472(t, true) // stored long ago, and a role whose policy covers only p/*
			return "uploads/" + id + "/shard-0/chunk-0.tar.zst"
		}, refused, `for the prefixes "/held2653/uploads/" and "/held2653//uploads/", then delete again`},
		{"an object in no upload's root", func(t *testing.T, e *uploadEmulator, prefix, _ string) string {
			e.putObject(t, prefix+"/uploads/notes.txt", "cargoship-test 2653 not the target's\n")
			return "uploads/notes.txt"
		}, taken, "outside every root this upload"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			const prefix = "held2653"
			known := uploadIDs(e.keys(t, prefix), prefix)
			out, err := e.upload(t, writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2653 a\n"}), prefix)
			require.NoError(t, err, out)
			target := e.newUploadID(t, prefix, known...)
			known = append(known, target)
			out, err = e.upload(t, writeSourceTree(t, map[string]string{"b.txt": "cargoship-test 2653 b\n"}), prefix)
			require.NoError(t, err, out)
			other := e.newUploadID(t, prefix, known...)
			at := tc.plant(t, e, prefix, other)
			full := prefix + "/" + at
			m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, target)
			require.NoError(t, err)
			e.plantKey2653(t, m, at)
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + target
			before := e.keys(t, prefix)

			if tc.flag == named {
				for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
					out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion}, args...)...)
					t.Log(out)
					require.NoError(t, err, "%v: kept, and the rest deleted, as v0.54.0 did:\n%s", args, out)
					assert.Contains(t, out, "Not deleted:      1 data object(s) the manifest names in the uploads/<id>/ of "+
						"another upload", "%v", args)
					assert.Contains(t, out, "- s3://"+e.bucket+"/"+full, "%v", args)
					assert.Contains(t, e.keys(t, prefix), full, "%v: another upload's is never taken", args)
				}
				assert.NotContains(t, e.keys(t, prefix), manifest.UploadKey(prefix, target, manifest.ManifestFileNameGZ),
					"the upload is deleted")
				out, err := runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+other, t.TempDir(), "--all",
					"--region", testRegion)
				require.NoError(t, err, "the other upload is whole:\n%s", out)
				return
			}
			for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
				out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion}, args...)...)
				t.Log(out)
				require.Error(t, err, "%v:\n%s", args, out)
				assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
				assert.ErrorContains(t, err, tc.says, "%v", args)
				assert.ErrorContains(t, err, "- s3://"+e.bucket+"/"+full, "%v: it names the object", args)
				assert.NotContains(t, err.Error(), "would be stranded", "%v: not a dependent's refusal", args)
				assert.Equal(t, before, e.keys(t, prefix), "%v: nothing deleted", args)
			}
			out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes", "--allow-outside-objects")
			t.Log(out)
			switch tc.flag {
			case taken:
				require.NoError(t, err, out)
				assert.NotContains(t, e.keys(t, prefix), full, "taken with consent")
			case kept:
				require.NoError(t, err, out)
				assert.Contains(t, e.keys(t, prefix), full, "another upload's is never taken")
				assert.NotContains(t, e.keys(t, prefix), manifest.UploadKey(prefix, target, manifest.ManifestFileNameGZ),
					"the upload is deleted")
				assert.Contains(t, out, "Not deleted:      1 data object(s) the manifest names in the uploads/<id>/ of "+
					"another upload")
				assert.Contains(t, out, "- s3://"+e.bucket+"/"+full)
			default:
				require.Error(t, err, "no flag takes it:\n%s", out)
				assert.ErrorContains(t, err, tc.says)
				assert.Equal(t, before, e.keys(t, prefix), "nothing deleted")
			}
			out, err = runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+other, t.TempDir(), "--all",
				"--region", testRegion)
			require.NoError(t, err, "the other upload is whole:\n%s", out)
		})
	}
}

// heldRooted2663 lays out upload id as one a release before v0.44.0 left
// held rooted for s3://b//prefix (#2141): its manifest under
// /prefix/uploads/<id>/, recording the prefix "/"+prefix, and a chunk under
// prefix/uploads/<id>/, beside no manifest.
func (e *uploadEmulator) heldRooted2663(t *testing.T, prefix, id string) {
	t.Helper()
	b, err := manifest.NewBuilder(id, "/src", e.bucket, prefix, testRegion)
	require.NoError(t, err)
	m := b.Finalize()
	m.Prefix = "/" + prefix
	body, err := m.ToJSONCompressed()
	require.NoError(t, err)
	e.putObject(t, "/"+prefix+"/uploads/"+id+"/"+manifest.ManifestFileNameGZ, string(body))
	e.putObject(t, prefix+"/uploads/"+id+"/shard-0/chunk-0.tar.zst", "cargoship-test 2663 a chunk of an upload held rooted")
}

// TestDelete_ACompactedVersionListsItsAncestorsRootedRoots pins what the
// #2663 review's fourth point costs: the delete of a version prune
// compacted takes the objects it names in its pruned ancestors' roots only
// once it has listed the rooted roots of each, /p/uploads/<id>/ and
// /p//uploads/<id>/, for the manifest of an upload held rooted. A role
// whose policy covers only p/* is refused, exit 1, naming the grant, with
// nothing deleted; given the listing, the delete takes the version whole.
func TestDelete_ACompactedVersionListsItsAncestorsRootedRoots(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "compacted2663"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2663 compacted a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.txt", "cargoship-test 2663 compacted b\n", time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", vs[0].DatasetID,
		"--keep-last", "1", "--force", "--region", testRegion)
	require.NoError(t, err, out)
	vs = deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 1)
	require.Empty(t, vs[0].PreviousManifestID, "the version is compacted")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + vs[0].UploadID
	before := e.keys(t, prefix)

	denied := agedRootedListEndpoint2472(t, true)
	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	t.Log(out)
	require.Error(t, err, "a role that may not list /p/uploads/:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.ErrorContains(t, err, `allow s3:ListBucket on bucket "`+e.bucket+`" for the prefixes "/compacted2663/uploads/" `+
		`and "/compacted2663//uploads/", then delete again`)
	// #2663 review round 4, finding 7: and says that grant is the only way
	// past it, which a role scoped to the prefix needs.
	assert.ErrorContains(t, err, `That listing is the only way past this refusal, and a role scoped to "compacted2663/*" `+
		`needs it granted to delete a version dataset prune compacted; no flag deletes them without it`)
	assert.Positive(t, denied.Load())
	assert.Equal(t, before, e.keys(t, prefix), "nothing deleted")

	agedRootedListEndpoint2472(t, false)
	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	t.Log(out)
	require.NoError(t, err, out)
	assert.Empty(t, e.keys(t, prefix), "the version, and what it names in its pruned ancestors' roots")
}

// TestDelete_JudgesAVersionWithNoParentByItsDataKey answers the #2663
// review's sixth point. A version whose parent isn't stored, or that links
// into another dataset, is judged by its own data alone, with a warning, and
// that judgment still compares the key its manifest is stored under with
// the key its data is (manifest.ManifestStorageGuard.CheckChain of the
// version alone, whose data is all its own). So a manifest of data under a
// KMS key, stored again outside KMS with a made-up parent, or a link into
// another dataset, is refused as a read refuses it, exit 1, with nothing
// deleted, and --trust-plaintext-manifest deletes it.
func TestDelete_JudgesAVersionWithNoParentByItsDataKey(t *testing.T) {
	for _, tc := range []struct{ name, says string }{
		{"a made-up parent", "isn't stored"},
		{"a parent in another dataset", "links into another dataset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			const prefix = "alone2663"
			key := e.newKey(t)
			store := func(name string) *manifest.Manifest {
				t.Helper()
				known := uploadIDs(e.keys(t, prefix), prefix)
				out, err := e.upload(t, writeSourceTree(t, map[string]string{name: "cargoship-test 2663 alone " + name + "\n"}),
					prefix, "--direct-upload=false", "--kms-key-id", key)
				require.NoError(t, err, out)
				m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, e.newUploadID(t, prefix, known...))
				require.NoError(t, err)
				return m
			}
			m := store("a.txt")
			m.PreviousManifestID, m.VersionOrdinal = "20261201-ffffffffffffffff", m.VersionOrdinal+1
			if tc.name == "a parent in another dataset" {
				other := store("b.txt")
				require.NotEqual(t, m.DatasetID, other.DatasetID)
				m.PreviousManifestID = other.UploadID
			}
			body, err := m.ToJSONCompressed()
			require.NoError(t, err)
			// Stored again with no SSE requested, so outside KMS, as anyone
			// who may PutObject can.
			_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
				Key: aws.String(manifest.UploadKey(prefix, m.UploadID, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(body)})
			require.NoError(t, err)
			before := e.keys(t, prefix)
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m.UploadID

			for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
				out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion}, args...)...)
				t.Log(out)
				require.Error(t, err, "%v: the manifest isn't stored under its data's key:\n%s", args, out)
				assert.ErrorIs(t, err, manifest.ErrManifestDowngrade, "%v", args)
				assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
				assert.Contains(t, out, tc.says, "%v: it says the version was judged alone", args)
				assert.Equal(t, before, e.keys(t, prefix), "%v: nothing deleted", args)
			}
			out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes", "--trust-plaintext-manifest")
			t.Log(out)
			require.NoError(t, err, out)
			assert.Empty(t, e.keys(t, prefix+"/uploads/"+m.UploadID), "deleted with the flag")
		})
	}
}

// TestDelete_RefusesAChainItCantRead: the #2663 review. delete judged a
// version alone whenever its chain couldn't be read, so a parent a read
// refuses, or one S3 or KMS wouldn't give, passed as a parent that is gone.
// Only a parent that isn't stored is: the version is then judged alone,
// with a warning, as when --allow-dependents deleted its parent.
func TestDelete_RefusesAChainItCantRead(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "chain2653"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2653 chain a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "a.txt", "cargoship-test 2653 chain a, changed\n", time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	parent, child := vs[0], vs[1]
	if child.VersionOrdinal < parent.VersionOrdinal {
		parent, child = child, parent
	}
	pkey := manifest.UploadKey(prefix, parent.UploadID, manifest.ManifestFileNameGZ)
	e.putObject(t, pkey, "not a manifest")
	before := e.keys(t, prefix)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + child.UploadID

	// The #2663 review, round 5, B7: --allow-unreadable is consent to judge
	// the version by its own data alone, which its refusal says
	// (TestDelete_AllowUnreadableDeletesAVersionWhoseChainCantBeRead).
	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	t.Log(out)
	require.Error(t, err, "a parent that can't be read:\n%s", out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "that chain can't be read")
	assert.ErrorContains(t, err, "--allow-unreadable deletes it judged by its own data alone")
	assert.Equal(t, before, e.keys(t, prefix), "nothing deleted")

	e.deleteKeys(t, pkey)
	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	t.Log(out)
	require.NoError(t, err, "a parent that is gone:\n%s", out)
	assert.Contains(t, out, "isn't stored", "it says the version was judged alone")
}

// TestDelete_JudgesARelocatedCopyAsItIsRead: the #2663 review asked
// whether the judgment of a copy read with --allow-relocated is keyed by
// the upload ID its manifest records, not the one it is read as. A copy of
// an upload under a KMS key, kept under the key, is judged as the copy and
// deleted, and the original is left whole.
func TestDelete_JudgesARelocatedCopyAsItIsRead(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "copy2653"
	key := e.newKey(t)
	out, err := e.upload(t, writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2653 copy a\n"}), prefix,
		"--direct-upload=false", "--kms-key-id", key)
	require.NoError(t, err, out)
	ids := uploadIDs(e.keys(t, prefix), prefix)
	require.Len(t, ids, 1)
	orig := ids[0]
	const copied = "20261202-cccccccccccccccc"
	from := prefix + "/uploads/" + orig + "/"
	keysA := e.keys(t, prefix+"/uploads/"+orig)
	require.NotEmpty(t, keysA)
	for _, k := range keysA {
		_, err := e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket), CopySource: aws.String(e.bucket + "/" + k),
			Key: aws.String(prefix + "/uploads/" + copied + "/" + strings.TrimPrefix(k, from)), ServerSideEncryption: "aws:kms",
			SSEKMSKeyId: aws.String(key)})
		require.NoError(t, err)
	}

	out, err = runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+copied, "--yes", "--allow-relocated",
		"--region", testRegion)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Empty(t, e.keys(t, prefix+"/uploads/"+copied))
	assert.ElementsMatch(t, keysA, e.keys(t, prefix+"/uploads/"+orig), "the original is untouched")
}

// TestDelete_TrustsAChangeOfKeyItIsToldTo: --trust-manifest-key reaches the
// judgment of the manifest delete reads (#2653), as it reaches a read's. A
// version built on one sealed under another key than its own data's is
// refused without it, exit 1, with nothing deleted, and deleted with both
// keys trusted.
func TestDelete_TrustsAChangeOfKeyItIsToldTo(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "rekeyed2653"
	k1, k2 := e.newKey(t), e.newKey(t)
	store := func(name string, args ...string) string {
		t.Helper()
		known := uploadIDs(e.keys(t, prefix), prefix)
		src := writeSourceTree(t, map[string]string{name: "cargoship-test 2653 rekeyed " + name + "\n"})
		out, err := e.upload(t, src, prefix, append([]string{"--direct-upload=false", "--shard-count", "4",
			"--kms-key-id", k1}, args...)...)
		require.NoError(t, err, out)
		return e.newUploadID(t, prefix, known...)
	}
	parent := store("a.txt", "--encrypt-manifest")
	pm, _, err := manifest.DownloadFromS3WithOptions(ctx, e.s3, e.kms, e.bucket, prefix, parent, manifest.DownloadOptions{})
	require.NoError(t, err)
	e.sealUnder(t, pm, k2)
	child := store("b.txt")
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, child)
	require.NoError(t, err)
	m.PreviousManifestID, m.DatasetID, m.VersionOrdinal = parent, pm.DatasetID, pm.VersionOrdinal+1
	require.NoError(t, m.UploadToS3(ctx, e.s3, true), "stored again under k1, as its content records")
	before := e.keys(t, prefix)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + child

	for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
		out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion}, args...)...)
		t.Log(out)
		require.Error(t, err, "%v: a change of key no flag trusts:\n%s", args, out)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted, "%v", args)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.ErrorContains(t, err, "--trust-manifest-key", "%v", args)
		assert.Equal(t, before, e.keys(t, prefix), "%v: nothing deleted", args)
	}

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes", "--allow-dropping-files",
		"--trust-manifest-key", k1, "--trust-manifest-key", k2)
	t.Log(out)
	require.NoError(t, err, "both keys trusted:\n%s", out)
	assert.Empty(t, e.keys(t, prefix+"/uploads/"+child), "the upload is deleted")
}

// TestDelete_PlacesEachKeyOfAnObjectByItsOwnLocation pins finding 5 of the
// #2663 review, round 4: delete placed an object by its first key alone, and
// took its other keys with it. A chunk's prior key (#1637) is placed by the
// prefix and bucket the manifest records, so one planted under the prefix
// that records the bucket "uploads", naming a chunk balance made, placed it
// at p/<id>/shard-0/chunk-rebalance-0.tar.zst, in no upload's root, and the
// operator's delete removed the object there, exit 0. It refuses now, in a
// dry run too, naming it, and deletes nothing; --allow-outside-objects
// deletes it with the upload.
func TestDelete_PlacesEachKeyOfAnObjectByItsOwnLocation(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "contained2653-prior"
	src := t.TempDir()
	for i := range 4 {
		buf := make([]byte, 4096)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%03d.dat", i)), buf, 0o600))
	}
	out, err := e.upload(t, src, prefix, "--direct-upload=false", "--shard-count", "2")
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	m := ms[0]
	rel := "uploads/" + m.UploadID + "/shard-0/chunk-rebalance-0.tar.zst"
	victim := prefix + "/" + m.UploadID + "/shard-0/chunk-rebalance-0.tar.zst"
	e.putObject(t, victim, "not cargoship's")
	m.Bucket = "uploads"
	e.plantKey2653(t, m, rel)
	at := manifest.NewObjectKeys(m, prefix)
	prior, ok := at.PriorObjectKey(at.Key(rel))
	require.True(t, ok, "the planted chunk has a prior key")
	require.Equal(t, victim, prior, "the planted manifest places it at the object")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m.UploadID
	before := e.keys(t, prefix)

	for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
		out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion}, args...)...)
		t.Log(out)
		require.Error(t, err, "%v: the manifest places a chunk's prior key outside every upload root:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.ErrorContains(t, err, "refusing to delete upload "+m.UploadID+", so nothing was deleted, its manifest neither")
		assert.ErrorContains(t, err, "- s3://"+e.bucket+"/"+victim, "%v: it names the object", args)
		assert.ErrorContains(t, err, "--allow-outside-objects")
		assert.Equal(t, before, e.keys(t, prefix), "%v: nothing deleted", args)
	}

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes", "--allow-outside-objects")
	t.Log(out)
	require.NoError(t, err, out)
	assert.Empty(t, e.keys(t, prefix), "the upload and the object its manifest names, with consent")
}
