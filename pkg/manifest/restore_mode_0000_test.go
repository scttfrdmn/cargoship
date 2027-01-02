package manifest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A file can be mode 0000: RHEL and Fedora ship /etc/shadow and /etc/gshadow
// that way, and an agent backing up as root reads them. The archive records
// the 0000, but restore treated a recorded 0 as "no mode recorded" and gave
// the file 0644, so a restored /etc/shadow was readable by every user (#1342).

// TestBatchRestore_ChunkedMode0000 pins #1342 for the tar-header paths: a
// member archived with mode 0000 restores as 0000, on the streaming and the
// verified whole-chunk paths.
func TestBatchRestore_ChunkedMode0000(t *testing.T) {
	skipModesOnWindows(t)
	files := []modedFile{
		{"/src/shadow", []byte("cargoship-mode-0000-shadow"), 0},
		{"/src/notes.txt", []byte("cargoship-mode-0000-notes"), 0o640},
	}
	for _, checksummed := range []bool{false, true} {
		t.Run(fmt.Sprintf("checksummed=%v", checksummed), func(t *testing.T) {
			client := &mockS3Client{chunks: map[string][]byte{"p/chunk-0.tar.zst": modedTarZst(t, files)}}
			dest := t.TempDir()
			se := NewSelectiveExtractor(modedManifest(files, checksummed), client, 0)
			stats, err := se.BatchRestore(restoreCtx(t), []string{"/src/shadow", "/src/notes.txt"}, dest)
			require.NoError(t, err)
			require.Equal(t, int64(2), stats.Restored, "reasons: %v", stats.Errors)
			assert.Equal(t, os.FileMode(0), fileMode(t, filepath.Join(dest, "shadow")).Perm(), "a recorded 0000 must restore as 0000")
			assert.Equal(t, os.FileMode(0o640), fileMode(t, filepath.Join(dest, "notes.txt")).Perm())
			noTempFiles(t, dest)
		})
	}
}

// TestBatchRestore_FrameRestoreMode0000: the frame path reads the mode from
// the member's header in the same frame, and applies a recorded 0000 too.
func TestBatchRestore_FrameRestoreMode0000(t *testing.T) {
	skipModesOnWindows(t)
	files := []framedFile{
		{"etc/shadow", bytes.Repeat([]byte("S"), 20000)},
		{"etc/hosts", bytes.Repeat([]byte("H"), 20000)},
	}
	chunkBytes, frames, offsets := buildStdlibFramedChunkModes(t, files, 16*1024, map[string]int64{"etc/shadow": 0, "etc/hosts": 0o644})
	require.Greater(t, len(frames), 1)
	m := framedManifest("chunk-0.tar.zst", files, frames, offsets)
	dl := &rangeDownloader{object: chunkBytes, honorRange: true}

	dest := t.TempDir()
	stats, err := NewSelectiveExtractor(m, dl, 0).BatchRestore(restoreCtx(t), []string{"etc/shadow", "etc/hosts"}, dest)
	require.NoError(t, err)
	require.Equal(t, int64(2), stats.Restored, "reasons: %v", stats.Errors)
	assert.Equal(t, os.FileMode(0), fileMode(t, filepath.Join(dest, "etc", "shadow")).Perm(), "a recorded 0000 must restore as 0000")
	assert.Equal(t, os.FileMode(0o644), fileMode(t, filepath.Join(dest, "etc", "hosts")).Perm())
}

// TestBatchRestore_DuplicatesOfMode0000File: a duplicate is copied from the
// first copy restored, which is now 0000 and unreadable by a restorer that
// isn't root. Every copy must still restore, each 0000.
func TestBatchRestore_DuplicatesOfMode0000File(t *testing.T) {
	skipModesOnWindows(t)
	content := []byte("cargoship-mode-0000-duplicated")
	files := []modedFile{{"/src/shadow", content, 0}}
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])
	m := modedManifest(files, true)
	for _, p := range []string{"/src/shadow-", "/src/shadow.bak"} {
		m.Files = append(m.Files, FileEntry{
			Path: p, Size: int64(len(content)), S3Key: "chunk-0.tar.zst",
			IsDuplicate: true, DuplicateOfHash: hash, Checksum: hash, OriginalS3Key: "chunk-0.tar.zst",
		})
	}
	m.TotalFiles = int64(len(m.Files))

	for _, targets := range [][]string{
		{"/src/shadow", "/src/shadow-"},     // the duplicate is copied from the original
		{"/src/shadow-", "/src/shadow.bak"}, // the second duplicate is copied from the first
	} {
		t.Run(filepath.Base(targets[0])+"+"+filepath.Base(targets[1]), func(t *testing.T) {
			client := &mockS3Client{chunks: map[string][]byte{"p/chunk-0.tar.zst": modedTarZst(t, files)}}
			dest := t.TempDir()
			stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), targets, dest)
			require.NoError(t, err)
			require.Equal(t, int64(2), stats.Restored, "reasons: %v", stats.Errors)
			for _, p := range targets {
				path := filepath.Join(dest, filepath.Base(p))
				assert.Equal(t, os.FileMode(0), fileMode(t, path).Perm(), "%s must restore as 0000", p)
				require.NoError(t, os.Chmod(path, 0o600))
				got, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, content, got, "%s must hold the original's bytes", p)
			}
			noTempFiles(t, dest)
		})
	}
}

// TestBatchRestore_DirectObjectMode0000 pins #1342 for a direct upload: the
// manifest records a 0000 file as "mode": 0, and restore applies it. An entry
// with no "mode" (an upload before v0.47.0) still restores as before: the
// mode of the file it replaces, else 0644.
func TestBatchRestore_DirectObjectMode0000(t *testing.T) {
	skipModesOnWindows(t)
	content := []byte("cargoship-mode-0000-direct")
	sum := hex.EncodeToString(func() []byte { s := sha256.Sum256(content); return s[:] }())
	entryJSON := func(name, mode string) string {
		return fmt.Sprintf(`{"path":"/src/%s","size":%d,"mod_time":"2026-01-01T00:00:00Z","chunk_id":0,"shard_id":0,"s3_key":"files/%s","checksum":"%s"%s}`,
			name, len(content), name, sum, mode)
	}
	raw := fmt.Sprintf(`{"version":%q,"bucket":"b","prefix":"p","source_path":"/src","checksum_algorithm":"sha256","total_files":3,`+
		`"files":[%s,%s,%s],"chunks":[],"shards":[]}`,
		ManifestVersion, entryJSON("shadow", `,"mode":0`), entryJSON("old.txt", ""), entryJSON("kept.pem", ""))
	var m Manifest // a fixture of the fields alone, as no release writes one
	require.NoError(t, json.Unmarshal([]byte(raw), (*rawManifest)(&m)))

	client := &mockS3Client{chunks: map[string][]byte{}}
	for _, f := range m.Files {
		client.chunks["p/"+f.S3Key] = content
	}
	dest := t.TempDir()
	kept := filepath.Join(dest, "kept.pem")
	require.NoError(t, os.WriteFile(kept, []byte("old"), 0o600))

	se := NewSelectiveExtractor(&m, client, 0).SetExisting(ExistingOverwrite)
	stats, err := se.BatchRestore(restoreCtx(t), []string{"/src/shadow", "/src/old.txt", "/src/kept.pem"}, dest)
	require.NoError(t, err)
	require.Equal(t, int64(3), stats.Restored, "reasons: %v", stats.Errors)
	assert.Equal(t, os.FileMode(0), fileMode(t, filepath.Join(dest, "shadow")).Perm(), `"mode": 0 must restore as 0000`)
	assert.Equal(t, os.FileMode(0o644), fileMode(t, filepath.Join(dest, "old.txt")).Perm(), "no recorded mode: 0644, as before")
	assert.Equal(t, os.FileMode(0o600), fileMode(t, kept).Perm(), "no recorded mode: an overwritten file keeps its mode, as before")
	noTempFiles(t, dest)
}

// TestBatchRestore_DirectDuplicatesOfMode0000File: entries that share a
// direct object are copied from the first one restored, which is 0000 and
// unreadable by a restorer that isn't root. Each must still restore, 0000.
func TestBatchRestore_DirectDuplicatesOfMode0000File(t *testing.T) {
	skipModesOnWindows(t)
	content := []byte("cargoship-mode-0000-direct-dup")
	s := sha256.Sum256(content)
	sum := hex.EncodeToString(s[:])
	entryJSON := func(name string) string {
		return fmt.Sprintf(`{"path":"/src/%s","size":%d,"mod_time":"2026-01-01T00:00:00Z","chunk_id":0,"shard_id":0,"s3_key":"files/shadow","checksum":"%s","mode":0}`,
			name, len(content), sum)
	}
	raw := fmt.Sprintf(`{"version":%q,"bucket":"b","prefix":"p","source_path":"/src","checksum_algorithm":"sha256","total_files":2,`+
		`"files":[%s,%s],"chunks":[],"shards":[]}`, ManifestVersion, entryJSON("shadow"), entryJSON("shadow-"))
	var m Manifest // a fixture of the fields alone, as no release writes one
	require.NoError(t, json.Unmarshal([]byte(raw), (*rawManifest)(&m)))

	client := &mockS3Client{chunks: map[string][]byte{"p/files/shadow": content}}
	dest := t.TempDir()
	stats, err := NewSelectiveExtractor(&m, client, 0).BatchRestore(restoreCtx(t), []string{"/src/shadow", "/src/shadow-"}, dest)
	require.NoError(t, err)
	require.Equal(t, int64(2), stats.Restored, "reasons: %v", stats.Errors)
	for _, base := range []string{"shadow", "shadow-"} {
		path := filepath.Join(dest, base)
		assert.Equal(t, os.FileMode(0), fileMode(t, path).Perm(), "%s must restore as 0000", base)
		require.NoError(t, os.Chmod(path, 0o600))
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, content, got, "%s", base)
	}
	noTempFiles(t, dest)
}

// TestBuilder_RecordDirectRecordsMode0000: a direct upload of a 0000 file
// records "mode": 0. The field is omitempty, so a recorded 0 was dropped and
// read back as "not recorded" (#1342). An entry given no mode still writes no
// "mode" key.
func TestBuilder_RecordDirectRecordsMode0000(t *testing.T) {
	b, err := NewBuilder("u", "/src", "b", "p", "r")
	require.NoError(t, err)
	b.AddFile(FileEntry{Path: "/src/shadow", Size: 1})
	b.AddFile(FileEntry{Path: "/src/legacy", Size: 1})
	b.RecordDirect("/src/shadow", DirectFileRecord{S3Key: "p/uploads/u/files/shadow", Size: 1, Mode: 0})

	data, err := b.Build().ToJSON()
	require.NoError(t, err)
	var out struct {
		Files []map[string]json.RawMessage `json:"files"`
	}
	require.NoError(t, json.Unmarshal(data, &out))
	require.Len(t, out.Files, 2)
	mode, ok := out.Files[0]["mode"]
	require.True(t, ok, `a recorded 0000 must be written as "mode": 0, got %s`, data)
	assert.JSONEq(t, "0", string(mode))
	assert.NotContains(t, out.Files[1], "mode", "an entry given no mode writes none")
}
