//go:build integration

package cmd

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// sealedPlant2663 uploads, under prefix with key, a chunked upload with an
// encrypted manifest, and seals its manifest again recording no manifest
// encryption, as only someone other than CargoShip seals one, with mutate
// applied too. It returns the upload's ID.
func (e *uploadEmulator) sealedPlant2663(t *testing.T, prefix, key string, mutate func(*manifest.Manifest)) string {
	t.Helper()
	src := t.TempDir()
	for i := range 4 {
		buf := make([]byte, 4096)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%03d.dat", i)), buf, 0o600))
	}
	known := uploadIDs(e.keys(t, prefix), prefix)
	out, err := e.upload(t, src, prefix, "--direct-upload=false", "--shard-count", "2", "--kms-key-id", key,
		"--encrypt-manifest")
	require.NoError(t, err, out)
	id := e.newUploadID(t, prefix, known...)
	e.resealWith(t, prefix, id, key, func(m *manifest.Manifest) {
		m.Encryption = nil
		mutate(m)
	})
	return id
}

// TestDelete_TheFlagDeletesAPlantSealedThatSaysItIsnt pins the #2663 review,
// round 5, B6: a manifest read from its encrypted object whose content
// records no manifest encryption, which CargoShip never seals, was refused
// with a hint that --trust-plaintext-manifest deletes it, which nothing did:
// the refusal (refuseUnclaimedSeal) came before the guard the flag gets
// past. v0.54.0 deleted such a plant. The flag gets past it for delete, the
// way to remove a plant, with a note; containment still applies, so a plant
// that names an object outside its roots is still refused, and only the
// plant's own objects go.
func TestDelete_TheFlagDeletesAPlantSealedThatSaysItIsnt(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)

	t.Run("naming only its own objects", func(t *testing.T) {
		const prefix = "sealed-plant-2663"
		other := e.chunked2663(t, prefix)
		id := e.sealedPlant2663(t, prefix, key, func(*manifest.Manifest) {})
		url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
		before := e.keys(t, prefix)
		out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
		t.Log(out)
		require.Error(t, err, out)
		assert.ErrorIs(t, err, manifest.ErrManifestDowngrade)
		assert.ErrorContains(t, err, "--trust-plaintext-manifest deletes it")
		assert.Equal(t, before, e.keys(t, prefix), "nothing deleted")

		out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes", "--trust-plaintext-manifest")
		t.Log(out)
		require.NoError(t, err, "the flag deletes the plant, as its refusal says:\n%s", out)
		assert.Contains(t, out, "trusted on request")
		for _, k := range e.keys(t, prefix) {
			assert.NotContains(t, k, "/uploads/"+id+"/", "the plant's objects go")
		}
		var kept []string
		for _, k := range before {
			if !strings.Contains(k, "/uploads/"+id+"/") {
				kept = append(kept, k)
			}
		}
		assert.ElementsMatch(t, kept, e.keys(t, prefix), "nothing outside its roots is deleted")
		out, err = runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+other, t.TempDir(), "--all",
			"--region", testRegion)
		require.NoError(t, err, "the other upload is whole:\n%s", out)
	})

	t.Run("naming an object outside its roots", func(t *testing.T) {
		const prefix = "sealed-plant-out-2663"
		keep := prefix + "/notes/keep.txt"
		e.putObject(t, keep, "not cargoship's")
		id := e.sealedPlant2663(t, prefix, key, func(m *manifest.Manifest) {
			m.Chunks[0].S3Key = "notes/keep.txt"
			for i := range m.Files {
				if m.Files[i].ChunkID == m.Chunks[0].ID {
					m.Files[i].S3Key = "notes/keep.txt"
				}
			}
		})
		url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
		before := e.keys(t, prefix)
		out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes", "--trust-plaintext-manifest")
		t.Log(out)
		require.Error(t, err, "containment still applies:\n%s", out)
		assert.ErrorContains(t, err, "outside every root this upload")
		assert.ErrorContains(t, err, "- s3://"+e.bucket+"/"+keep)
		assert.Equal(t, before, e.keys(t, prefix), "nothing deleted")
	})
}

// chunked2663 uploads a small chunked upload under prefix and returns its ID.
func (e *uploadEmulator) chunked2663(t *testing.T, prefix string) string {
	t.Helper()
	known := uploadIDs(e.keys(t, prefix), prefix)
	out, err := e.upload(t, writeSourceTree(t, map[string]string{"other.txt": "cargoship-test 2663 other\n"}), prefix,
		"--direct-upload=false")
	require.NoError(t, err, out)
	return e.newUploadID(t, prefix, known...)
}

// TestDelete_AllowUnreadableDeletesAVersionWhoseChainCantBeRead pins the
// #2663 review, round 5, B7: a version whose chain can't be read, its
// parent's manifest corrupt here, was refused whatever the flags, and
// v0.54.0 deleted it. --allow-unreadable is consent to judge it by its own
// data alone, with a warning, as for a parent that isn't stored; its
// refusal says so, and containment still applies: only the version's own
// objects go.
func TestDelete_AllowUnreadableDeletesAVersionWhoseChainCantBeRead(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "unreadable-chain-2663"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2663 unreadable a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.txt", "cargoship-test 2663 unreadable b\n", time.Now().Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	parent, child := vs[0], vs[1]
	require.Equal(t, parent.UploadID, child.PreviousManifestID)
	e.putObject(t, manifest.UploadKey(prefix, parent.UploadID, manifest.ManifestFileNameGZ), "not a manifest")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + child.UploadID
	before := e.keys(t, prefix)

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
	t.Log(out)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.ErrorContains(t, err, "that chain can't be read")
	assert.ErrorContains(t, err, "--allow-unreadable deletes it judged by its own data alone")
	assert.Equal(t, before, e.keys(t, prefix), "nothing deleted")

	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes", "--allow-unreadable")
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "is judged by its own data alone")
	var kept []string
	for _, k := range before {
		if !strings.Contains(k, "/uploads/"+child.UploadID+"/") {
			kept = append(kept, k)
		}
	}
	assert.ElementsMatch(t, kept, e.keys(t, prefix), "only the version's own objects go")
}
