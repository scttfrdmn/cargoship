package manifest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUnixModeBits: the conversion writes the bits archive/tar writes, so a
// direct entry's mode reads like a chunked file's tar header.
func TestUnixModeBits(t *testing.T) {
	tests := []struct {
		in   os.FileMode
		want uint32
	}{
		{0o644, 0o644},
		{0o600, 0o600},
		{0o755, 0o755},
		{os.ModeSetuid | 0o755, 0o4755},
		{os.ModeSetgid | 0o750, 0o2750},
		{os.ModeSticky | 0o777, 0o1777},
		{os.ModeSetuid | os.ModeSetgid | os.ModeSticky | 0o700, 0o7700},
	}
	for _, tt := range tests {
		t.Run(tt.in.String(), func(t *testing.T) {
			assert.Equal(t, tt.want, unixModeBits(tt.in, "linux"))
			assert.Equal(t, tt.want, unixModeBits(tt.in, "darwin"))
		})
	}
}

// TestUnixModeBits_Windows pins #1439: Go reports 0666 for a writable file on
// Windows and 0444 for a read-only one. Recorded as is, the writable one
// restored world-writable on Unix; the group and other write bits are dropped.
func TestUnixModeBits_Windows(t *testing.T) {
	for in, want := range map[os.FileMode]uint32{
		0o666: 0o644, // a writable file
		0o444: 0o444, // a read-only file
		0o777: 0o755,
	} {
		assert.Equal(t, want, unixModeBits(in, "windows"), "%s", in)
	}
	assert.Equal(t, uint32(0o666), unixModeBits(0o666, "linux"), "a Unix file's mode is recorded as it is")
}

// TestBuilder_RecordDirectMode records the mode on the file's entry only.
func TestBuilder_RecordDirectMode(t *testing.T) {
	b, err := NewBuilder("u", "/src", "b", "p", "r")
	require.NoError(t, err)
	b.AddFile(FileEntry{Path: "/src/a", Size: 1, ModTime: time.Now()})
	b.AddFile(FileEntry{Path: "/src/b", Size: 1, ModTime: time.Now()})
	b.RecordDirect("/src/a", DirectFileRecord{S3Key: "p/uploads/u/files/a", Size: 1, Mode: 0o600})
	b.RecordDirect("/src/missing", DirectFileRecord{S3Key: "k", Size: 1, Mode: 0o755}) // no entry: no-op
	m := b.Build()
	mode, ok := m.Files[0].RecordedMode()
	assert.True(t, ok)
	assert.Equal(t, uint32(0o600), mode)
	_, ok = m.Files[1].RecordedMode()
	assert.False(t, ok, "a file given no mode records none")
}

// TestFileEntry_ModeIsOptional: "mode" is additive. An entry without one
// writes no key, so a manifest stays byte-for-byte what older writers wrote,
// and an older manifest reads as "not recorded" (#1241).
func TestFileEntry_ModeIsOptional(t *testing.T) {
	b, err := json.Marshal(FileEntry{Path: "/src/a"})
	require.NoError(t, err)
	assert.NotContains(t, string(b), `"mode"`)

	mode := uint32(0o755)
	b, err = json.Marshal(FileEntry{Path: "/src/a", Mode: &mode})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"mode":493`)

	var e FileEntry
	require.NoError(t, json.Unmarshal([]byte(`{"path":"/src/a","size":1,"mod_time":"2026-01-01T00:00:00Z","chunk_id":0,"shard_id":0,"s3_key":"k"}`), &e))
	_, ok := e.RecordedMode()
	assert.False(t, ok, "an entry without \"mode\" records none")

	// #1342: a recorded 0000 round-trips as "mode": 0, not as "no mode".
	var zero uint32
	b, err = json.Marshal(FileEntry{Path: "/src/a", Mode: &zero})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"mode":0`)
	e = FileEntry{}
	require.NoError(t, json.Unmarshal(b, &e))
	got, ok := e.RecordedMode()
	assert.True(t, ok)
	assert.Zero(t, got)
}

// TestBatchRestore_DirectObjectRecordedModes pins #1241's restore side: a
// direct object restores with the mode its entry records, under the tar-header
// rules: no setuid, setgid or sticky. A recorded mode wins over the mode of a
// file it overwrites.
func TestBatchRestore_DirectObjectRecordedModes(t *testing.T) {
	skipModesOnWindows(t)
	content := []byte("cargoship-mode-direct-recorded")
	sum := sha256.Sum256(content)
	entry := func(name string, mode uint32) FileEntry {
		return FileEntry{Path: "/src/" + name, Size: int64(len(content)), S3Key: "files/" + name,
			Checksum: hex.EncodeToString(sum[:]), Mode: &mode}
	}
	m := &Manifest{
		Version: ManifestVersion, Bucket: "b", Prefix: "p", SourcePath: "/src",
		ChecksumAlgorithm: ChecksumAlgorithmSHA256, TotalFiles: 4,
		Files: []FileEntry{
			entry("key.pem", 0o600),
			entry("run.sh", 0o755),
			entry("suid-bin", 0o4755|0o2000|0o1000),
			entry("replaced.txt", 0o600),
		},
	}
	client := &mockS3Client{chunks: map[string][]byte{}}
	targets := make([]string, 0, len(m.Files))
	for _, f := range m.Files {
		client.chunks["p/"+f.S3Key] = content
		targets = append(targets, f.Path)
	}
	dest := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dest, "replaced.txt"), []byte("old"), 0o644))

	se := NewSelectiveExtractor(m, client, 0).SetExisting(ExistingOverwrite)
	stats, err := se.BatchRestore(context.Background(), targets, dest)
	require.NoError(t, err)
	require.Equal(t, int64(4), stats.Restored, "reasons: %v", stats.Errors)
	want := map[string]os.FileMode{"key.pem": 0o600, "run.sh": 0o755, "suid-bin": 0o755, "replaced.txt": 0o600}
	for base, perm := range want {
		mode := fileMode(t, filepath.Join(dest, base))
		assert.Equal(t, perm, mode.Perm(), "%s permission bits", base)
		assert.Zero(t, mode&specialBits, "%s must not be restored setuid/setgid/sticky", base)
	}
	noTempFiles(t, dest)
}
