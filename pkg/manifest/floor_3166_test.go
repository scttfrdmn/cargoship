package manifest

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/encryption"
)

// The format floor at each manifest reader (#3166): a manifest as v0.57.0
// wrote it, format 2.3 without the floor's marker in its required_features,
// is refused with the one message, final, partial or encrypted (once
// decrypted), and one this build writes reads back.

const (
	floorUploadID = "20261231-0123456789abcdef"
	floorKMSKeyID = "arn:aws:kms:us-east-1:111122223333:key/k"
)

// floorManifest is a final manifest of upload floorUploadID, of one file in
// one chunk, as this build builds one; encrypted marks it --encrypt-manifest.
func floorManifest(encrypted bool) *Manifest {
	const chunk = "uploads/" + floorUploadID + "/shard-0/chunk-0.tar.zst"
	now := time.Date(2026, time.December, 31, 12, 0, 0, 0, time.UTC)
	m := &Manifest{
		Version: ManifestVersion, UploadID: floorUploadID, Bucket: "b", Prefix: "p", Region: "us-east-1",
		SourcePath: "/src", CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		CreatedAt: now, TotalFiles: 1, TotalChunks: 1,
		Chunks: []ChunkEntry{{ID: 0, S3Key: chunk, FileCount: 1, FilePaths: []string{"/src/a.txt"},
			CreatedAt: now, UploadedAt: now}},
		Files: []FileEntry{{Path: "/src/a.txt", Size: 3, ModTime: now, S3Key: chunk,
			Checksum: sha256hex([]byte("abc"))}},
	}
	if encrypted {
		m.Encryption = &EncryptionMetadata{Enabled: true, ManifestEncrypted: true, ManifestKMSKeyID: floorKMSKeyID,
			DataKMSKeyID: floorKMSKeyID}
	}
	return m
}

// asV057 is data, a manifest's JSON as this build writes it, as v0.57.0
// wrote it: format 2.3, with the same features but the floor's marker.
func asV057(t *testing.T, data []byte) []byte {
	t.Helper()
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &raw))
	for _, field := range []string{"format_features", "required_features"} {
		var features []string
		if v, ok := raw[field]; ok {
			require.NoError(t, json.Unmarshal(v, &features))
		}
		require.Contains(t, features, floor.Feature, "this build writes the marker in %s", field)
		var kept []string
		for _, f := range features {
			if f != floor.Feature {
				kept = append(kept, f)
			}
		}
		if len(kept) == 0 {
			delete(raw, field) // omitempty, as v0.57.0 wrote it
			continue
		}
		v, err := json.Marshal(kept)
		require.NoError(t, err)
		raw[field] = v
	}
	raw["version"] = json.RawMessage(`"2.3"`)
	out, err := json.MarshalIndent(raw, "", "  ")
	require.NoError(t, err)
	return out
}

// mustGzip is data gzipped.
func mustGzip(t *testing.T, data []byte) []byte {
	t.Helper()
	out, err := gzipBytes(data)
	require.NoError(t, err)
	return out
}

// sealedV057 is the encrypted final manifest object v0.57.0 wrote of m with
// compression (UploadToS3WithEncryption): its gzipped JSON, without the
// floor's marker, sealed for m's upload, then gzipped.
func sealedV057(t *testing.T, k encryption.KMSClient, m *Manifest) []byte {
	t.Helper()
	plain, err := m.ToJSON()
	require.NoError(t, err)
	sealed, err := encryption.NewKMSEncryptor(k, floorKMSKeyID).EncryptManifest(context.Background(),
		mustGzip(t, asV057(t, plain)), encryption.ManifestIdentity{UploadID: m.UploadID})
	require.NoError(t, err)
	wrapper, err := json.MarshalIndent(sealed, "", "  ")
	require.NoError(t, err)
	return mustGzip(t, wrapper)
}

// partialSnapshot is the snapshot this build's upload writes as m's partial
// manifest, or, with v057, the one v0.57.0's wrote: the same object without
// the floor's marker.
func partialSnapshot(t *testing.T, m *Manifest, v057 bool) *BuildSnapshot {
	t.Helper()
	b, err := NewBuilderFromExisting(m)
	require.NoError(t, err)
	snap, err := b.SnapshotJSON()
	require.NoError(t, err)
	if v057 {
		snap.JSON = asV057(t, snap.JSON)
	}
	return snap
}

// releasedManifests returns the final manifests the cross-version fixtures
// hold (tests/e2e/testdata/archives, #322), by path. Each was written by a
// release before the format floor, v0.14.0 to v0.51.1.
func releasedManifests(t *testing.T) map[string][]byte {
	t.Helper()
	root := filepath.Join("..", "..", "tests", "e2e", "testdata", "archives")
	found := map[string][]byte{}
	require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != ManifestFileNameGZ {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		found[path] = data
		return nil
	}))
	require.NotEmpty(t, found, "the fixtures are under %s", root)
	return found
}

// requireFloorRefusal requires err to be the floor's refusal of a manifest:
// ErrBelow, not a newer release's manifest, ending in the one message,
// which it says once. exact, when not "", is the whole text it must be.
func requireFloorRefusal(t *testing.T, err error, exact string) {
	t.Helper()
	requireFloorRefusalOf(t, err, exact, floor.ManifestRefusal("manifest").Error())
}

// requireFloorRefusalOf is requireFloorRefusal of a refusal that ends with
// want: a partial manifest's gives its own way on (#3166 review round 10).
func requireFloorRefusalOf(t *testing.T, err error, exact, want string) {
	t.Helper()
	require.Error(t, err)
	assert.True(t, errors.Is(err, floor.ErrBelow), "%v", err)
	assert.False(t, errors.Is(err, ErrNeedsNewerCargoship), "%v", err)
	assert.True(t, strings.HasSuffix(err.Error(), want), "%v", err)
	assert.Equal(t, 1, strings.Count(err.Error(), floor.Message), "%v", err)
	if exact != "" {
		assert.Equal(t, exact, err.Error())
	}
}

// requireCurrent requires m to be floorManifest read back.
func requireCurrent(t *testing.T, m *Manifest, err error) {
	t.Helper()
	require.NoError(t, err)
	require.NotNil(t, m)
	assert.Equal(t, floorUploadID, m.UploadID)
	assert.Equal(t, ManifestVersion, m.Version)
	assert.Contains(t, m.RequiredFeatures, FormatFeatureFloor)
	assert.Contains(t, m.FormatFeatures, FormatFeatureFloor)
	require.Len(t, m.Files, 1)
	assert.Equal(t, "/src/a.txt", m.Files[0].Path)
}

// TestFloor_EachManifestReaderRefusesOneV057Wrote pins #3166 at every
// manifest reader: a final manifest, read from bytes, a file or S3; a partial
// manifest; and an encrypted one, final or partial, checked once decrypted.
// Each, as v0.57.0 wrote it, is refused with the floor's one message, and
// each, as this build writes it, reads back.
func TestFloor_EachManifestReaderRefusesOneV057Wrote(t *testing.T) {
	ctx := context.Background()
	key := func(name string) string { return "/b/" + UploadKey("p", floorUploadID, name) }
	for _, tc := range []struct {
		name string
		// exact is the whole refusal, where the reader adds nothing to it.
		exact string
		// partial is a reader of a partial manifest, whose way on is
		// floor.PartialManifestWayOn (#3166 review round 10).
		partial bool
		// read writes the manifest, as v0.57.0 did when v057 is set, and
		// reads it back with the reader under test.
		read func(t *testing.T, v057 bool) (*Manifest, error)
	}{
		{name: "a final manifest, FromJSON", exact: floor.ManifestRefusal("manifest").Error(),
			read: func(t *testing.T, v057 bool) (*Manifest, error) {
				data, err := floorManifest(false).ToJSON()
				require.NoError(t, err)
				if v057 {
					data = asV057(t, data)
				}
				return FromJSON(data)
			}},
		{name: "a final manifest, compact JSON", exact: floor.ManifestRefusal("manifest").Error(),
			read: func(t *testing.T, v057 bool) (*Manifest, error) {
				data, err := floorManifest(false).ToCompactJSON()
				require.NoError(t, err)
				if v057 {
					data = asV057(t, data)
				}
				return FromJSON(data)
			}},
		{name: "a final manifest, gzipped, FromJSONAuto", exact: floor.ManifestRefusal("manifest").Error(),
			read: func(t *testing.T, v057 bool) (*Manifest, error) {
				data, err := floorManifest(false).ToJSONCompressed()
				require.NoError(t, err)
				if v057 {
					plain, err := floorManifest(false).ToJSON()
					require.NoError(t, err)
					data = mustGzip(t, asV057(t, plain))
				}
				return FromJSONAuto(data)
			}},
		{name: "a final manifest, LoadManifestFromFile", exact: floor.ManifestRefusal("manifest").Error(),
			read: func(t *testing.T, v057 bool) (*Manifest, error) {
				data, err := floorManifest(false).ToJSON()
				require.NoError(t, err)
				if v057 {
					data = asV057(t, data)
				}
				path := filepath.Join(t.TempDir(), ManifestFileNameGZ)
				require.NoError(t, os.WriteFile(path, mustGzip(t, data), 0o600))
				return LoadManifestFromFile(path)
			}},
		{name: "a final manifest, DownloadFromS3",
			read: func(t *testing.T, v057 bool) (*Manifest, error) {
				store := &noConditionalStore{objects: map[string][]byte{}}
				client := storeClient(t, store)
				m := floorManifest(false)
				if v057 {
					plain, err := m.ToJSON()
					require.NoError(t, err)
					store.objects[key(ManifestFileNameGZ)] = mustGzip(t, asV057(t, plain))
				} else {
					require.NoError(t, m.UploadToS3(ctx, client, true))
				}
				return DownloadFromS3(ctx, client, "b", "p", floorUploadID)
			}},
		{name: "a final manifest, uncompressed, DownloadFromS3WithOptions (restore and verify)",
			read: func(t *testing.T, v057 bool) (*Manifest, error) {
				store := &noConditionalStore{objects: map[string][]byte{}}
				client := storeClient(t, store)
				m := floorManifest(false)
				if v057 {
					plain, err := m.ToJSON()
					require.NoError(t, err)
					store.objects[key(ManifestFileName)] = asV057(t, plain)
				} else {
					require.NoError(t, m.UploadToS3(ctx, client, false))
				}
				got, _, err := DownloadFromS3WithOptions(ctx, client, &fakeKMS{}, "b", "p", floorUploadID,
					DownloadOptions{RootedLocation: true})
				return got, err
			}},
		{name: "a partial manifest, DownloadPartialManifestFromS3", partial: true,
			read: func(t *testing.T, v057 bool) (*Manifest, error) {
				store := &noConditionalStore{objects: map[string][]byte{}}
				data, err := partialSnapshot(t, floorManifest(false), v057).Compressed()
				require.NoError(t, err)
				store.objects[key(PartialManifestFileNameGZ)] = data
				return DownloadPartialManifestFromS3(ctx, storeClient(t, store), "b", "p", floorUploadID)
			}},
		{name: "an encrypted final manifest, DownloadFromS3WithOptions",
			read: func(t *testing.T, v057 bool) (*Manifest, error) {
				store := &noConditionalStore{objects: map[string][]byte{}}
				client := storeClient(t, store)
				k := &fakeKMS{}
				m := floorManifest(true)
				if v057 {
					store.objects[key(EncryptedManifestFileNameGZ)] = sealedV057(t, k, m)
				} else {
					require.NoError(t, m.UploadToS3WithEncryption(ctx, client, k, true))
				}
				got, _, err := DownloadFromS3WithOptions(ctx, client, k, "b", "p", floorUploadID, DownloadOptions{})
				return got, err
			}},
		{name: "an encrypted final manifest, DecryptManifestObject",
			read: func(t *testing.T, v057 bool) (*Manifest, error) {
				store := &noConditionalStore{objects: map[string][]byte{}}
				k := &fakeKMS{}
				m := floorManifest(true)
				if v057 {
					store.objects[key(EncryptedManifestFileNameGZ)] = sealedV057(t, k, m)
				} else {
					require.NoError(t, m.UploadToS3WithEncryption(ctx, storeClient(t, store), k, true))
				}
				return DecryptManifestObject(ctx, k, store.objects[key(EncryptedManifestFileNameGZ)], true, floorUploadID)
			}},
		{name: "an encrypted partial manifest, DownloadPartialManifestFromS3WithDecryption", partial: true,
			read: func(t *testing.T, v057 bool) (*Manifest, error) {
				store := &noConditionalStore{objects: map[string][]byte{}}
				k := &fakeKMS{}
				data, err := partialSnapshot(t, floorManifest(true), v057).Encrypted(ctx, k, floorKMSKeyID)
				require.NoError(t, err)
				store.objects[key(PartialEncryptedManifestFileNameGZ)] = data
				return DownloadPartialManifestFromS3WithDecryption(ctx, storeClient(t, store), k, "b", "p", floorUploadID)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("as v0.57.0 wrote it", func(t *testing.T) {
				m, err := tc.read(t, true)
				assert.Nil(t, m)
				want := floor.ManifestRefusal("manifest")
				if tc.partial {
					want = floor.PartialManifestRefusal(want)
				}
				requireFloorRefusalOf(t, err, tc.exact, want.Error())
				if tc.partial {
					assert.NotContains(t, err.Error(), floor.ManifestWayOn, "an interrupted upload has no final "+
						"manifest to restore")
				}
			})
			t.Run("as this build writes it", func(t *testing.T) {
				m, err := tc.read(t, false)
				requireCurrent(t, m, err)
			})
		})
	}
}
