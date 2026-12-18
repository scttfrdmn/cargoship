//go:build integration

package cmd

import (
	"context"
	"fmt"
	"os"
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
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// plant2515 is #2515's layout. The dataset is synced under kds, first
// plaintext (g1: a.txt, b.txt), then with --encrypt-manifest (g2: g2.txt).
// Someone who may write to the bucket and use ka, but not kds, plants:
//   - d, a plaintext version over g1 that tombstones b.txt and stores its own
//     data (c.txt) and its manifest under ka;
//   - v3, a version sealed under ka over d, with data of its own under ka:
//     the dataset's newest version (layout "a new head");
//   - g2 again, at its own upload ID, sealed under ka over d and naming no
//     data (layout "in place"): a PutObject over g2's encrypted manifest.
//
// d and v3 are what `sync --kms-key-id ka` and then `sync --kms-key-id ka
// --encrypt-manifest` write, and the test writes them so, with g2's manifest
// out of the way; a planter who can't read g1's manifest without kds writes
// the same objects by hand. d's data under ka is the evidence a read takes
// ka by, as a rotation from kds to ka. With deletionOnly, d stores no data
// of its own, as a sync under ka that only deleted b.txt writes it: its
// manifest under ka is that evidence (#2501).
type plant2515 struct {
	e            *uploadEmulator
	prefix       string
	src          string
	kds, ka      string
	g1, g2       *manifest.Manifest
	d, v3        string
	datasetID    string
	deletionOnly bool
}

// url returns the URL of upload id.
func (p *plant2515) url(id string) string {
	return "s3://" + p.e.bucket + "/" + p.prefix + "/uploads/" + id
}

// dataKeys returns the data objects of upload id: each object under its root
// but its manifests.
func (p *plant2515) dataKeys(t *testing.T, id string) []string {
	t.Helper()
	from := p.prefix + "/uploads/" + id + "/"
	var out []string
	for _, k := range p.e.keys(t, p.prefix) {
		if rest, ok := strings.CutPrefix(k, from); ok && !isFinalManifestName(rest) {
			out = append(out, k)
		}
	}
	return out
}

// genuine2515 syncs the dataset, g1 then g2.
func genuine2515(t *testing.T) *plant2515 {
	t.Helper()
	e := newUploadEmulator(t)
	p := &plant2515{e: e, prefix: "rotation-plant-2515", kds: e.newKey(t), ka: e.newKey(t)}
	p.src = writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2515 a\n", "b.txt": "cargoship-test 2515 b\n"})
	require.NoError(t, e.sync(t, p.src, p.prefix, "--kms-key-id", p.kds))
	touchFile(t, p.src, "g2.txt", "cargoship-test 2515 g2\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, p.src, p.prefix, "--kms-key-id", p.kds, "--encrypt-manifest"))
	ev := encryptedVersions(t, e, p.prefix)
	require.Len(t, ev, 1)
	p.g2 = ev[0]
	g1, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, p.prefix, p.g2.PreviousManifestID)
	require.NoError(t, err)
	p.g1 = g1
	p.datasetID, err = manifest.DatasetIDOf(context.Background(), g1, nil)
	require.NoError(t, err)
	return p
}

// plant writes d, v3 and g2 in place, and leaves p.src as the dataset's
// own source again, with b.txt.
func (p *plant2515) plant(t *testing.T) {
	t.Helper()
	e, ctx := p.e, context.Background()
	g2Key := manifest.UploadKey(p.prefix, p.g2.UploadID, manifest.EncryptedManifestFileNameGZ)
	e.deleteKeys(t, g2Key)

	require.NoError(t, os.Remove(filepath.Join(p.src, "b.txt")))
	g2txt := filepath.Join(p.src, "g2.txt")
	var g2body []byte
	if p.deletionOnly {
		// d builds on g1, which hasn't g2.txt: out of the way, d names no data.
		var err error
		g2body, err = os.ReadFile(g2txt)
		require.NoError(t, err)
		require.NoError(t, os.Remove(g2txt))
	} else {
		touchFile(t, p.src, "c.txt", "cargoship-test 2515 planted c\n", time.Now().Add(-time.Hour))
	}
	require.NoError(t, e.sync(t, p.src, p.prefix, "--kms-key-id", p.ka, "--track-deletes"))
	if p.deletionOnly {
		require.NoError(t, os.WriteFile(g2txt, g2body, 0o600))
	}
	d := p.e.newUploadID(t, p.prefix, p.g1.UploadID, p.g2.UploadID)
	p.d = d
	_, err := e.syncUnder(t, p.src, p.prefix, p.ka, "--track-deletes")
	if err != nil {
		// A writer judges each key below (#2515), so it refuses this, as
		// kds is below; the planter writes the same objects by hand.
		t.Logf("the writer under ka refused without kds trusted: %v", err)
		_, err = e.syncUnder(t, p.src, p.prefix, p.ka, "--track-deletes", "--trust-manifest-key", p.kds)
	}
	require.NoError(t, err)
	ev := encryptedVersions(t, e, p.prefix)
	require.Len(t, ev, 1, "only v3: g2's manifest is out of the way")
	p.v3 = ev[0].UploadID
	require.Equal(t, d, ev[0].PreviousManifestID)

	dm, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, d)
	require.NoError(t, err)
	require.Equal(t, p.g1.UploadID, dm.PreviousManifestID, "d builds on g1")
	require.Contains(t, dm.DeletedPaths, pathOf(t, p.g1, "b.txt"))
	if p.deletionOnly {
		require.Empty(t, dm.Chunks, "d names no data")
		require.Empty(t, p.dataKeys(t, d), "d stores no data")
	}

	forged := *p.g2
	forged.Files, forged.Chunks = nil, nil
	forged.TotalFiles, forged.TotalBytes, forged.TotalChunks = 0, 0, 0
	forged.Shards = append([]manifest.ShardEntry(nil), p.g2.Shards...)
	for i := range forged.Shards {
		forged.Shards[i].ChunkCount, forged.Shards[i].FileCount = 0, 0
		forged.Shards[i].UncompressedSize, forged.Shards[i].CompressedSize = 0, 0
		forged.Shards[i].ChunkKeys = nil
	}
	forged.PreviousManifestID = d
	forged.VersionOrdinal = dm.VersionOrdinal + 1
	forged.DeletedPaths = []string{pathOf(t, p.g1, "b.txt")}
	e.sealUnder(t, &forged, p.ka)

	// The dataset's own source again.
	require.NoError(t, os.WriteFile(filepath.Join(p.src, "b.txt"), []byte("cargoship-test 2515 b\n"), 0o600))
	if !p.deletionOnly {
		require.NoError(t, os.Remove(filepath.Join(p.src, "c.txt")))
	}
}

// assertReadRefused checks a read's refusal of the plant: the change of key
// from kds to ka, which nothing but ka's own objects evidences.
func (p *plant2515) assertReadRefused(t *testing.T, out string, err error) {
	t.Helper()
	require.Error(t, err, "a read must refuse a key change evidenced only under the planter's key:\n%s", out)
	assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
	assert.Contains(t, err.Error(), p.ka)
	assert.Contains(t, err.Error(), p.kds)
}

// TestReaders_RefuseARotationEvidencedOnlyUnderTheNewKey pins #2515 on the
// emulator: one row per read path, for each layout. Each failed on main
// 3c4e4d5e, 28ecf9b4e and #2404's head a50cf6ee: every read accepted the
// chain, and a restore left b.txt out. Plain verify warns, and exits 0.
func TestReaders_RefuseARotationEvidencedOnlyUnderTheNewKey(t *testing.T) {
	p := genuine2515(t)
	e := p.e

	// A Glacier restore of g2, the dataset's genuine head, saved as a job
	// before the plant: its download reads g2 as stored then.
	var data []string
	for _, id := range []string{p.g1.UploadID, p.g2.UploadID} {
		data = append(data, p.dataKeys(t, id)...)
	}
	require.NotEmpty(t, data)
	thaw := e.freezeUnderKey(t, p.kds, data...)
	proxy := newGlacierProxy(t)
	t.Setenv("AWS_ENDPOINT_URL", proxy.url)
	jobDest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), p.url(p.g2.UploadID), jobDest, "--file", "a.txt", "--region", testRegion)
	require.Error(t, err, out)
	require.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)
	thaw()
	store, job := onlyJob(t)
	job.Status = restore.JobStatusReady
	require.NoError(t, store.Save(job))

	p.plant(t)

	t.Run("the evidence predates the manifest sealed over it", func(t *testing.T) {
		// So a rule that takes evidence only from objects older than the
		// encrypted manifest above them doesn't tell the plant apart.
		dated := func(key string) time.Time {
			out, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
			require.NoError(t, err, key)
			return aws.ToTime(out.LastModified)
		}
		evidence := p.dataKeys(t, p.d)
		require.NotEmpty(t, evidence)
		for _, id := range []string{p.v3, p.g2.UploadID} {
			sealed := dated(manifest.UploadKey(p.prefix, id, manifest.EncryptedManifestFileNameGZ))
			assert.False(t, dated(evidence[0]).After(sealed), "d's data is stored before %s's manifest", id)
		}
	})

	layouts := []struct {
		name string
		id   string
	}{
		{"a new head", p.v3},
		{"in place", p.g2.UploadID},
	}
	for _, l := range layouts {
		url := p.url(l.id)
		t.Run(l.name, func(t *testing.T) {
			t.Run("verify --deep", func(t *testing.T) {
				out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
				t.Log(out)
				p.assertReadRefused(t, out, err)
				assert.NotContains(t, out, "Deep verification PASS")
			})
			t.Run("verify", func(t *testing.T) {
				out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion)
				t.Log(out)
				require.NoError(t, err, "plain verify's exit code is the manifest's consistency:\n%s", out)
				assert.Contains(t, out, "The manifest is not trusted")
				assert.Contains(t, out, p.ka)
			})
			t.Run("restore", func(t *testing.T) {
				dest := t.TempDir()
				out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
				t.Log(out)
				t.Log("restored: ", restoredNames2515(t, dest))
				p.assertReadRefused(t, out, err)
				assertNoFiles(t, dest)
			})
			t.Run("download", func(t *testing.T) {
				dest := t.TempDir()
				out, err := runOut(t, NewDownloadCmd(), url, dest, "--region", testRegion)
				t.Log(out)
				t.Log("restored: ", restoredNames2515(t, dest))
				p.assertReadRefused(t, out, err)
				assertNoFiles(t, dest)
			})
			t.Run("browse", func(t *testing.T) {
				dest := t.TempDir()
				out, err := runOut(t, newBrowseCmd(selectAllFiles), url, dest, "--region", testRegion)
				t.Log(out)
				t.Log("restored: ", restoredNames2515(t, dest))
				p.assertReadRefused(t, out, err)
				assertNoFiles(t, dest)
			})
			t.Run("shell get", func(t *testing.T) {
				dest := t.TempDir()
				out, err := shellGet(t, url, "a.txt", dest)
				t.Log(out)
				require.NoError(t, err, "the shell carries on after a refused get:\n%s", out)
				assert.Contains(t, out, "it is not trusted")
				assertNoFiles(t, dest)
			})
		})
	}
	t.Run("restore --dataset-id, the newest version", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+p.prefix, dest, "--dataset-id", p.datasetID, "--all",
			"--region", testRegion)
		t.Log(out)
		t.Log("restored: ", restoredNames2515(t, dest))
		p.assertReadRefused(t, out, err)
		assertNoFiles(t, dest)
	})
	t.Run("restore jobs download", func(t *testing.T) {
		out, err := runOut(t, newRestoreJobsDownloadCmd(), job.ID)
		t.Log(out)
		t.Log("restored: ", restoredNames2515(t, jobDest))
		p.assertReadRefused(t, out, err)
		assertNoFiles(t, jobDest)
		_, job := onlyJob(t)
		assert.Equal(t, restore.JobStatusReady, job.Status, "the job stays ready")
	})
}

// TestReaders_RefuseADeletionOnlyPlant is #2515's plant with d storing no
// data of its own: a sync under ka that only deleted b.txt, whose manifest,
// stored under ka, a read takes as evidence of ka, as it takes data under ka
// (#2501). That ended the walk below a version sealed under ka, so on the
// merge of #2507 into #2515's fix every read accepted the chain, and a
// restore left b.txt out. The walk now goes on below d, to g1's data under
// kds, and a writer under kds refuses to build on it.
func TestReaders_RefuseADeletionOnlyPlant(t *testing.T) {
	p := genuine2515(t)
	e := p.e
	p.deletionOnly = true
	p.plant(t)
	for _, l := range []struct {
		name string
		id   string
	}{{"a new head", p.v3}, {"in place", p.g2.UploadID}} {
		url := p.url(l.id)
		t.Run(l.name, func(t *testing.T) {
			out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
			t.Log(out)
			p.assertReadRefused(t, out, err)
			assert.NotContains(t, out, "Deep verification PASS")

			out, err = runOut(t, NewVerifyCmd(), url, "--region", testRegion)
			t.Log(out)
			require.NoError(t, err, "plain verify's exit code is the manifest's consistency:\n%s", out)
			assert.Contains(t, out, "The manifest is not trusted")

			dest := t.TempDir()
			out, err = runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
			t.Log(out)
			t.Log("restored: ", restoredNames2515(t, dest))
			p.assertReadRefused(t, out, err)
			assertNoFiles(t, dest)
		})
	}
	t.Run("sync --encrypt-manifest", func(t *testing.T) {
		touchFile(t, p.src, "next.txt", "cargoship-test 2515 next\n", time.Now().Add(-time.Hour))
		versions := len(e.keys(t, p.prefix))
		out, err := runOut(t, NewSyncCmd(), p.src, "s3://"+e.bucket+"/"+p.prefix, "--region", testRegion,
			"--kms-key-id", p.kds, "--encrypt-manifest", "--track-deletes")
		t.Log(out, err)
		require.Error(t, err, "a writer must not build on the plant:\n%s", out)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), p.ka)
		assert.Len(t, e.keys(t, p.prefix), versions, "nothing is written")
	})
}

// TestWriters_RefuseARotationEvidencedOnlyUnderTheNewKey checks #2515's
// writers: each judges the chain by its own key, kds, so none builds on the
// plant, and none writes a version.
func TestWriters_RefuseARotationEvidencedOnlyUnderTheNewKey(t *testing.T) {
	p := genuine2515(t)
	e := p.e
	p.plant(t)
	touchFile(t, p.src, "next.txt", "cargoship-test 2515 next\n", time.Now().Add(-time.Hour))
	versions := len(e.keys(t, p.prefix))
	assertRefused := func(t *testing.T, out string, err error) {
		t.Helper()
		require.Error(t, err, "a writer must not build on the plant:\n%s", out)
		assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
		assert.Contains(t, err.Error(), p.ka)
		assert.Len(t, e.keys(t, p.prefix), versions, "nothing is written")
	}
	t.Run("sync --encrypt-manifest", func(t *testing.T) {
		out, err := runOut(t, NewSyncCmd(), p.src, "s3://"+e.bucket+"/"+p.prefix, "--region", testRegion,
			"--kms-key-id", p.kds, "--encrypt-manifest", "--track-deletes")
		t.Log(out, err)
		assertRefused(t, out, err)
	})
	t.Run("sync", func(t *testing.T) {
		out, err := runOut(t, NewSyncCmd(), p.src, "s3://"+e.bucket+"/"+p.prefix, "--region", testRegion,
			"--kms-key-id", p.kds, "--track-deletes")
		t.Log(out, err)
		require.Error(t, err, out)
		assert.Len(t, e.keys(t, p.prefix), versions, "nothing is written")
	})
	for _, id := range []string{p.v3, p.g2.UploadID} {
		t.Run("upload --incremental over "+id, func(t *testing.T) {
			out, err := e.upload(t, p.src, p.prefix, "--kms-key-id", p.kds, "--encrypt-manifest", "--incremental",
				"--prev-manifest", e.decryptedPrevManifestFile(t, p.prefix, id))
			t.Log(out, err)
			assertRefused(t, out, err)
		})
	}
	t.Run("ghostship run cycle", func(t *testing.T) {
		abs, err := filepath.Abs(p.src)
		require.NoError(t, err)
		_, err = runOneSync(context.Background(), syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: p.prefix,
			sourcePath: abs, region: testRegion, storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin",
			trackDeletes: true, enc: syncEncryption{kmsKeyID: p.kds, encryptManifest: true, kmsClient: e.kms}})
		t.Log(err)
		assertRefused(t, "", err)
	})
}

// TestRotation_AMoveThroughAPlaintextVersionNeedsEveryKeyTrusted pins what
// #2515 refuses of a dataset's own moves to a new key: each plaintext sync
// under its key, and then `sync --kms-key-id SEAL --encrypt-manifest`. That
// is the plant's shape, written by the dataset's own writer, and nothing in
// S3 tells the two apart. A version sealed over plaintext ones is judged by
// each KMS key below it, so the encrypting sync, each later sync and each
// read need every other key trusted, as the move straight to a version
// sealed under the new key does (#2363 review 3, #2415), until a full
// version under the new key builds on none of them. On main 3c4e4d5e and on
// #2404's head the move through one plaintext version and the two moves
// were accepted with no flag; the move back was refused there too, by the
// first key below.
func TestRotation_AMoveThroughAPlaintextVersionNeedsEveryKeyTrusted(t *testing.T) {
	for _, tc := range []struct {
		name string
		// moves are the keys of the plaintext syncs, oldest first, by
		// index into the test's keys; seal, the key the encrypting sync
		// seals under.
		moves []int
		seal  int
	}{
		{name: "the move through a plaintext version", moves: []int{1, 2}, seal: 2},
		{name: "two moves before encrypting", moves: []int{0, 1, 2}, seal: 2},
		{name: "a move back", moves: []int{1, 2}, seal: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			keys := []string{e.newKey(t), e.newKey(t), e.newKey(t)}
			seal := keys[tc.seal]
			var others []string // the keys below the encrypted version but the seal key
			for _, i := range tc.moves {
				if i != tc.seal && !slices.Contains(others, keys[i]) {
					others = append(others, keys[i])
				}
			}
			trust := func(ks ...string) []string {
				var args []string
				for _, k := range ks {
					args = append(args, "--trust-manifest-key", k)
				}
				return args
			}
			const prefix = "genuine-rotation-2515"
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2515 a\n"})
			for n, i := range tc.moves {
				touchFile(t, src, fmt.Sprintf("m%d.txt", n), "cargoship-test 2515 move\n", time.Now().Add(-time.Hour))
				require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", keys[i]))
			}

			_, err := e.syncUnder(t, src, prefix, seal)
			require.Error(t, err, "the encrypting sync builds on data under other keys")
			assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
			for _, k := range others {
				assert.Contains(t, err.Error(), "is stored under KMS key "+k)
				assert.Contains(t, err.Error(), "--trust-manifest-key "+k)
			}
			require.Empty(t, encryptedVersions(t, e, prefix), "nothing is stored")
			_, err = e.syncUnder(t, src, prefix, seal, trust(others...)...)
			require.NoError(t, err, "the old keys trusted")
			ev := encryptedVersions(t, e, prefix)
			require.Len(t, ev, 1)
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + ev[0].UploadID

			all := append([]string{seal}, others...)
			for _, ks := range [][]string{nil, {seal}, others, all[:len(all)-1]} {
				t.Run("verify --deep trusting "+strings.Join(ks, ","), func(t *testing.T) {
					out, err := runOut(t, NewVerifyCmd(), append([]string{url, "--deep", "--region", testRegion}, trust(ks...)...)...)
					t.Log(out)
					require.Error(t, err, "a change of key is trusted only when both keys are:\n%s", out)
					assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
					assert.NotContains(t, out, "Deep verification PASS")
				})
			}
			out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion)
			t.Log(out)
			require.NoError(t, err, "plain verify warns:\n%s", out)
			assert.Contains(t, out, "The manifest is not trusted")
			out, err = runOut(t, NewVerifyCmd(), append([]string{url, "--deep", "--region", testRegion}, trust(all...)...)...)
			t.Log(out)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Deep verification PASS")
			assert.Contains(t, out, "trusted on request")
			out, err = runOut(t, NewRestoreCmd(), append([]string{url, t.TempDir(), "--all", "--region", testRegion},
				trust(all...)...)...)
			require.NoError(t, err, out)

			// Each sync after it needs the old keys trusted, while the
			// plaintext versions are in the chain it builds on.
			_, err = e.syncUnder(t, src, prefix, seal)
			require.Error(t, err, "each run judges the chain again")
			assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
			_, err = e.syncUnder(t, src, prefix, seal, trust(others...)...)
			require.NoError(t, err)

			// A full version under the seal key builds on none of them.
			_, err = e.syncUnder(t, src, prefix, seal, "--force")
			require.NoError(t, err, "a full version builds on no version under another key")
			ev = encryptedVersions(t, e, prefix)
			require.Len(t, ev, 3)
			full := ev[len(ev)-1] // the newest: encryptedVersions sorts oldest first
			require.Empty(t, full.PreviousManifestID, "a full version")
			url = "s3://" + e.bucket + "/" + prefix + "/uploads/" + full.UploadID
			out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
			t.Log(out)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Deep verification PASS")
			_, err = e.syncUnder(t, src, prefix, seal)
			require.NoError(t, err, "and the next sync builds on it with no flag")
		})
	}
}

// TestReaders_APlaintextPlantOverThePlaintextHistory documents the
// plaintext limit beside #2515 (docs/project/security.md, "Plaintext
// manifests over KMS-encrypted data"): d alone, the plaintext version of the
// plant, read as the head, is accepted, as nothing in a chain of plaintext
// versions shows which key is the dataset's.
func TestReaders_APlaintextPlantOverThePlaintextHistory(t *testing.T) {
	p := genuine2515(t)
	p.plant(t)
	url := p.url(p.d)
	out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deep verification PASS")
	dest := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
	t.Log(out)
	require.NoError(t, err, out)
	assert.NotContains(t, restoredNames2515(t, dest), "b.txt", "b.txt is tombstoned")
}

// restoredNames2515 lists the files under dir, for the log.
func restoredNames2515(t *testing.T, dir string) string {
	t.Helper()
	var names []string
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			names = append(names, filepath.Base(path))
		}
		return nil
	})
	return strings.Join(names, " ")
}
