package manifest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestRecordDirect_NoSnapshotSeesAPartRecordedFile pins #1628 item 4 at the
// builder, where the race is. The direct uploader recorded a stored file in
// three calls (the key and checksum, the MD5, the mode), each under the
// builder's lock but not one lock for all three, and a partial-manifest
// snapshot taken between them listed the file as stored with no mode or MD5.
// Snapshots are taken while files are recorded, and none may list a file with
// a key but no mode, MD5, size or checksum. RecordDirect rewritten as three
// separately locked steps fails it.
//
// Each snapshot is checked by counting what its JSON records, not by decoding
// it, so the snapshots follow one another as closely as partial-manifest
// saves contending for the lock can.
func TestRecordDirect_NoSnapshotSeesAPartRecordedFile(t *testing.T) {
	const files = 200
	sent := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	stored := []byte(`"s3_key": "p/uploads/u/files/`)
	fields := map[string][]byte{
		"mode": []byte(`"mode": 416`), "MD5": []byte(`"content_hash": "md5"`),
		"size": []byte(`"size": 4096`), "checksum": []byte(`"checksum": "sha"`),
	}
	deadline := time.Now().Add(5 * time.Second)
	var snapshots, during int
	for during < 2000 && time.Now().Before(deadline) {
		b, err := NewBuilder("u", "/src", "b", "p", "r")
		require.NoError(t, err)
		entries := make([]FileEntry, files)
		for i := range entries {
			entries[i] = FileEntry{Path: fmt.Sprintf("/src/f%04d", i), ChunkID: -1} // scanned: no size or checksum yet
		}
		b.AddFileBatch(entries)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for _, e := range entries {
				b.RecordDirect(e.Path, DirectFileRecord{S3Key: "p/uploads/u/files" + e.Path, Checksum: "sha",
					ContentHash: "md5", Size: 4096, ModTime: sent, Mode: 0o640})
			}
		}()
		for recording := true; recording; {
			select {
			case <-done:
				recording = false
			default:
			}
			snap, err := b.SnapshotJSON()
			require.NoError(t, err)
			snapshots++
			n := bytes.Count(snap.JSON, stored)
			for name, field := range fields {
				if got := bytes.Count(snap.JSON, field); got != n {
					<-done
					t.Fatalf("snapshot %d lists %d files as stored, and %d of them with a %s: %s", snapshots, n, got,
						name, tornEntries(t, snap.JSON))
				}
			}
			if n > 0 && n < files {
				during++
			}
		}
	}
	require.Positive(t, during, "none of %d snapshots was taken while files were being recorded", snapshots)
	t.Logf("%d snapshots, %d of them while files were being recorded", snapshots, during)
}

// tornEntries names the entries of a snapshot that are stored but lack a
// mode, MD5, size or checksum.
func tornEntries(t *testing.T, snapshot []byte) string {
	t.Helper()
	var m Manifest
	require.NoError(t, json.Unmarshal(snapshot, &m))
	var torn []string
	for _, f := range m.Files {
		if f.S3Key != "" && (f.Mode == nil || f.ContentHash == "" || f.Size == 0 || f.Checksum == "") {
			torn = append(torn, fmt.Sprintf("%s (mode %v, MD5 %q, size %d, checksum %q)", f.Path, f.Mode, f.ContentHash,
				f.Size, f.Checksum))
		}
	}
	return fmt.Sprint(torn)
}
