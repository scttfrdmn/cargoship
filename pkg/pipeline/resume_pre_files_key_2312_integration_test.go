//go:build integration

package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_KeepsTheFilesADirectRunBefore1020Stored is #2312's end to end
// check. A direct upload from v0.31.0 through v0.43.x stored each file at
// uploads/<id>/<path>, before #1020 moved them under files/. A resume of
// such an upload sent every file again, to uploads/<id>/files/<path>, and
// the stopped run's copies stayed: swept 0, undeleted 0, named by no
// manifest, with no word. The resume now skips each file that run stored,
// at the key its entry records, and the manifest names that object, which
// restores.
//
// The stopped run is made as the issue's repro makes it: a direct upload
// interrupted once it stored some files, its objects moved to the keys such
// a release gave them, and its partial manifest's keys rewritten to match.
// Two entries are planted, as a partial manifest can be: one records another
// file's key from before #1020, the other a key in another upload. Neither
// is taken for the file's: each is sent again, and the other upload's object
// is left as it was.
func TestResume_KeepsTheFilesADirectRunBefore1020Stored(t *testing.T) {
	const files, storedFirst = 10, 6
	f := newModeFixture(t)
	src := t.TempDir()
	writePrefixedFiles(t, src, "d", files, 8*1024)
	prefix := fmt.Sprintf("resume-pre-files-2312-%d", time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	other := uploadID + "-other"
	t.Cleanup(func() { _ = resume.DeleteState(uploadID) })
	base := PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
		UseRealS3: true, S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: src, FileChecksums: true, DirectUploadWorkers: 2,
		ForceDirectUpload: true, EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 1,
	}

	// The first run stores storedFirst files and is interrupted while it is
	// sending the next ones.
	gate := &directPutGate{next: http.DefaultTransport, allow: storedFirst}
	first := base
	first.S3Client = f.client(gate)
	p, err := NewPipeline(&first)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = p.Run(ctx, src)
	}()
	require.Eventually(t, func() bool {
		_, done, held := gate.state()
		return done == storedFirst && held > 0
	}, 30*time.Second, 10*time.Millisecond, "the first run must store %d files and be holding the next", storedFirst)
	builder := p.manifestBuilder.(*manifest.Builder)
	require.Eventually(t, func() bool {
		snap, err := builder.SnapshotJSON()
		if err != nil {
			return false
		}
		var m manifest.Manifest
		return json.Unmarshal(snap.JSON, &m) == nil && len(storedDirectFiles(&m)) == storedFirst
	}, 10*time.Second, 5*time.Millisecond, "the stored files must be recorded before the interrupt")
	cancel()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}

	// Move what it stored to the keys a release before #1020 gave the files,
	// and record them there. The last two stored entries are planted.
	pm, err := manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err)
	root := manifest.UploadKey(prefix, uploadID, "")
	var stored []int
	for i, fe := range pm.Files {
		if fe.S3Key != "" {
			stored = append(stored, i)
		}
	}
	require.Len(t, stored, storedFirst)
	sort.Slice(stored, func(a, b int) bool { return pm.Files[stored[a]].Path < pm.Files[stored[b]].Path })
	legacyOf := func(fe manifest.FileEntry) string {
		rel, ok := strings.CutPrefix(fe.S3Key, root+DirectFilesSegment+"/")
		require.True(t, ok, "%s is stored under files/", fe.S3Key)
		return root + rel
	}
	move := func(from, to string) {
		_, err := f.plain.CopyObject(f.ctx, &s3.CopyObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(to),
			CopySource: aws.String(f.bucket + "/" + from)})
		require.NoError(t, err)
		_, err = f.plain.DeleteObject(f.ctx, &s3.DeleteObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(from)})
		require.NoError(t, err)
	}
	kept := map[string]string{} // path -> its key from before #1020
	for _, i := range stored[:storedFirst-2] {
		fe := &pm.Files[i]
		legacy := legacyOf(*fe)
		move(fe.S3Key, legacy)
		fe.S3Key = legacy
		kept[fe.Path] = legacy
	}
	// One records another file's key from before #1020, whose object is there.
	another := &pm.Files[stored[storedFirst-2]]
	_, err = f.plain.DeleteObject(f.ctx, &s3.DeleteObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(another.S3Key)})
	require.NoError(t, err)
	another.S3Key = kept[pm.Files[stored[0]].Path]
	// One records its key from before #1020, in another upload.
	elsewhere := &pm.Files[stored[storedFirst-1]]
	otherKey := strings.Replace(legacyOf(*elsewhere), "/uploads/"+uploadID+"/", "/uploads/"+other+"/", 1)
	move(elsewhere.S3Key, otherKey)
	elsewhere.S3Key = otherKey
	data, err := pm.ToJSONCompressed()
	require.NoError(t, err)
	_, err = f.plain.PutObject(f.ctx, &s3.PutObjectInput{Bucket: aws.String(f.bucket),
		Key: aws.String(manifest.UploadKey(prefix, uploadID, manifest.PartialManifestFileNameGZ)), Body: bytes.NewReader(data)})
	require.NoError(t, err)
	resent := map[string]bool{another.Path: true, elsewhere.Path: true}

	// The resume, rebuilt as `cargoship resume` does.
	counter := &directPutGate{next: http.DefaultTransport, allow: -1}
	cfg := resumeConfig(t, base, uploadID)
	cfg.S3Client = f.client(counter)
	p, err = NewPipeline(cfg)
	require.NoError(t, err)
	r, err := p.Run(f.ctx, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)

	sent, _, _ := counter.state()
	for path, legacy := range kept {
		key := root + DirectFilesSegment + "/" + strings.TrimPrefix(legacy, root)
		for _, s := range sent {
			assert.False(t, strings.HasSuffix(s, "/"+key), "%s, which the stopped run stored, is sent again", path)
		}
	}
	assert.Len(t, sent, files-len(kept), "the resume sends each file the stopped run didn't store, and the planted two")

	m, err := manifest.DownloadFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err)
	require.Len(t, m.Files, files)
	named := map[string]bool{}
	for _, fe := range m.Files {
		named[fe.S3Key] = true
		switch {
		case kept[fe.Path] != "":
			assert.Equal(t, kept[fe.Path], fe.S3Key, "%s keeps the object the stopped run stored", fe.Path)
		case resent[fe.Path]:
			assert.Equal(t, root+DirectFilesSegment+"/"+filepath.Base(fe.Path), fe.S3Key,
				"%s, whose entry named an object that isn't its own, is stored again at its key", fe.Path)
		}
	}
	assert.Zero(t, r.Swept.Objects, "the sweep takes none of the objects the manifest names")
	assert.Zero(t, r.Undeleted.Objects)
	for _, k := range f.allKeys(t, root) {
		assert.True(t, named[k] || strings.HasPrefix(strings.TrimPrefix(k, root), "manifest"),
			"%s is stored under the upload and named by no manifest", k)
	}
	_, err = f.plain.HeadObject(f.ctx, &s3.HeadObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(otherKey)})
	assert.NoError(t, err, "the other upload's object is left as it was")

	restored := restoreAll1766(t, f.plain, f.bucket, prefix, m)
	require.Len(t, restored, files)
	for name, got := range restored {
		want, err := os.ReadFile(filepath.Join(src, name))
		require.NoError(t, err)
		assert.True(t, bytes.Equal(want, got), "%s restores as it is", name)
	}
}
