package manifest

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// fixtureWith is the fixture manifest this release writes (v2.3-floor.json,
// #3166) with each field in set replaced.
func fixtureWith(t *testing.T, set map[string]any) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "manifests", "v2.3-floor.json"))
	require.NoError(t, err)
	var raw map[string]any
	require.NoError(t, json.Unmarshal(data, &raw))
	for k, v := range set {
		raw[k] = v
	}
	out, err := json.Marshal(raw)
	require.NoError(t, err)
	return out
}

// TestFromJSON_RequiredFeatures pins the reader half of #1504: a name in
// required_features that this build doesn't know is refused, "this archive
// needs a newer cargoship"; a known one reads; an unknown name in
// format_features is ignored. #3166: and one without the format floor's
// marker is refused as a release before v0.58.0's, with the one message.
func TestFromJSON_RequiredFeatures(t *testing.T) {
	tests := []struct {
		name    string
		set     map[string]any
		refused []string // the names the error must give; none: it reads
		below   bool     // refused by the format floor
	}{
		{"an unknown required feature", map[string]any{"required_features": []string{"frames", "cargoship-test-future-layout"}},
			[]string{"cargoship-test-future-layout"}, false},
		{"two unknown required features", map[string]any{"required_features": []string{"cargoship-test-a", "cargoship-test-b"}},
			[]string{"cargoship-test-a", "cargoship-test-b"}, false},
		{"today's required features", map[string]any{"required_features": []string{"frames", "direct", "encrypted-manifest",
			FormatFeatureFloor}}, nil, false},
		{"an unknown format feature", map[string]any{"format_features": []string{"frames", "cargoship-test-future-hint"}}, nil, false},
		// A writer lists only must-understand features, but a reader refuses
		// only what it doesn't know.
		{"a may-ignore feature listed as required", map[string]any{"required_features": []string{"versioning", "writers",
			FormatFeatureFloor}}, nil, false},
		{"the format floor's marker alone", map[string]any{"required_features": []string{FormatFeatureFloor}}, nil, false},
		{"no required features", map[string]any{"required_features": []string{}}, nil, true},
		{"today's required features but the marker", map[string]any{"required_features": []string{"frames"}}, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := fixtureWith(t, tt.set)
			var gz bytes.Buffer
			zw := gzip.NewWriter(&gz)
			_, err := zw.Write(data)
			require.NoError(t, err)
			require.NoError(t, zw.Close())

			for form, read := range map[string]func() (*Manifest, error){
				"json":    func() (*Manifest, error) { return FromJSON(data) },
				"gzip":    func() (*Manifest, error) { return FromJSONCompressed(gz.Bytes()) },
				"auto":    func() (*Manifest, error) { return FromJSONAuto(gz.Bytes()) },
				"decrypt": func() (*Manifest, error) { return parseManifestJSON(gz.Bytes()) },
			} {
				m, err := read()
				if tt.below {
					assert.Nil(t, m, form)
					require.True(t, errors.Is(err, floor.ErrBelow), "%s: %v", form, err)
					assert.False(t, errors.Is(err, ErrNeedsNewerCargoship), form)
					assert.Equal(t, floor.ManifestRefusal("manifest").Error(), err.Error(), form)
					continue
				}
				if len(tt.refused) == 0 {
					require.NoError(t, err, form)
					assert.NotNil(t, m, form)
					continue
				}
				require.Error(t, err, "%s: read a manifest that needs a newer cargoship", form)
				assert.Nil(t, m, form)
				assert.True(t, errors.Is(err, ErrNeedsNewerCargoship), form)
				assert.Contains(t, err.Error(), "this archive needs a newer cargoship", form)
				for _, name := range tt.refused {
					assert.Contains(t, err.Error(), `"`+name+`"`, form)
				}
			}
		})
	}
}

// storedFeatures is what ToJSON writes for m's two feature lists.
func storedFeatures(t *testing.T, m *Manifest) (format, required []string) {
	t.Helper()
	data, err := m.ToJSON()
	require.NoError(t, err)
	var raw struct {
		Format   []string `json:"format_features"`
		Required []string `json:"required_features"`
	}
	require.NoError(t, json.Unmarshal(data, &raw))
	_, err = FromJSON(data)
	require.NoError(t, err, "what this build writes, it reads")
	return raw.Format, raw.Required
}

// TestToJSON_ListsTheFeaturesAReaderNeeds pins the writer half of #1504: a
// stored manifest lists in required_features each must-understand feature it
// uses (frames, the direct layout, an encrypted manifest), and lists it in
// format_features too. A may-ignore feature (versioning, writers) is listed
// in format_features only. #3166: every one lists the format floor's
// marker, last, in both.
func TestToJSON_ListsTheFeaturesAReaderNeeds(t *testing.T) {
	const floorF = FormatFeatureFloor
	file := FileEntry{Path: "a.txt", Size: 4, S3Key: "uploads/x/files/a.txt"}
	chunk := ChunkEntry{ID: 0, S3Key: "uploads/x/shard-0/chunk-0.tar.zst", UncompressedSize: 1024, CompressedSize: 100}
	framed := chunk
	framed.Frames = []FrameEntry{{CompressedOffset: 0, CompressedSize: 100, UncompressedOffset: 0, UncompressedSize: 1024}}

	tests := []struct {
		name         string
		m            *Manifest
		wantFormat   []string
		wantRequired []string
	}{
		{"direct", &Manifest{UploadID: "x", Files: []FileEntry{file}}, []string{"direct", floorF}, []string{"direct", floorF}},
		{"chunked, one frame each", &Manifest{UploadID: "x", Files: []FileEntry{file}, Chunks: []ChunkEntry{chunk}, TotalChunks: 1},
			[]string{floorF}, []string{floorF}},
		{"framed", &Manifest{UploadID: "x", Files: []FileEntry{file}, Chunks: []ChunkEntry{framed}, TotalChunks: 1,
			FormatFeatures: []string{FormatFeatureVersioning, FormatFeatureFrames}},
			[]string{"versioning", "frames", floorF}, []string{"frames", floorF}},
		{"framed chunks without the marker", &Manifest{UploadID: "x", Files: []FileEntry{file}, Chunks: []ChunkEntry{framed}, TotalChunks: 1},
			[]string{"frames", floorF}, []string{"frames", floorF}},
		{"encrypted manifest", &Manifest{UploadID: "x", Files: []FileEntry{file}, Chunks: []ChunkEntry{chunk}, TotalChunks: 1,
			Encryption: &EncryptionMetadata{Enabled: true, DataKMSKeyID: "k", ManifestEncrypted: true}},
			[]string{"encrypted-manifest", floorF}, []string{"encrypted-manifest", floorF}},
		{"data encryption only", &Manifest{UploadID: "x", Files: []FileEntry{file}, Chunks: []ChunkEntry{chunk}, TotalChunks: 1,
			Encryption: &EncryptionMetadata{Enabled: true, DataKMSKeyID: "k"}}, []string{floorF}, []string{floorF}},
		{"direct, versioned, a writer, encrypted", &Manifest{UploadID: "x", Files: []FileEntry{file},
			FormatFeatures: []string{FormatFeatureVersioning, FormatFeatureWriters},
			Encryption:     &EncryptionMetadata{ManifestEncrypted: true}},
			[]string{"versioning", "writers", "direct", "encrypted-manifest", floorF},
			[]string{"direct", "encrypted-manifest", floorF}},
		{"empty", &Manifest{UploadID: "x"}, []string{floorF}, []string{floorF}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := append([]string(nil), tt.m.FormatFeatures...)
			format, required := storedFeatures(t, tt.m)
			assert.Equal(t, tt.wantFormat, format, "format_features")
			assert.Equal(t, tt.wantRequired, required, "required_features")
			assert.Equal(t, before, append([]string(nil), tt.m.FormatFeatures...), "ToJSON leaves m as it was")
			assert.Nil(t, tt.m.RequiredFeatures, "ToJSON leaves m as it was")
		})
	}
}

// TestCheckRequiredFeatures_BoundsTheMessage: the names come from the
// manifest, so the error quotes them, lists at most five and cuts a long one.
func TestCheckRequiredFeatures_BoundsTheMessage(t *testing.T) {
	var names []string
	for i := 0; i < 40; i++ {
		names = append(names, fmt.Sprintf("cargoship-test-%d", i))
	}
	names = append(names, "cargoship-test-0") // a repeat counts once
	err := checkRequiredFeatures(names)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"cargoship-test-4", and 35 more`)
	assert.NotContains(t, err.Error(), `"cargoship-test-5"`)

	hostile := "line\nbreak\x1b[31m" + string(bytes.Repeat([]byte("x"), 200))
	err = checkRequiredFeatures([]string{hostile})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "\n")
	assert.NotContains(t, err.Error(), "\x1b")
	assert.Less(t, len(err.Error()), 400)

	assert.NoError(t, checkRequiredFeatures([]string{"frames", "direct", "encrypted-manifest", "versioning", "writers"}))
	assert.NoError(t, checkRequiredFeatures(nil))
}

// TestNewBuilderFromExisting_KeepsRequiredFeatures: a resumed upload keeps
// what the interrupted run's manifest required.
func TestNewBuilderFromExisting_KeepsRequiredFeatures(t *testing.T) {
	b, err := NewBuilderFromExisting(&Manifest{UploadID: "x", RequiredFeatures: []string{FormatFeatureFrames}})
	require.NoError(t, err)
	assert.Equal(t, []string{FormatFeatureFrames}, b.Build().RequiredFeatures)
}
