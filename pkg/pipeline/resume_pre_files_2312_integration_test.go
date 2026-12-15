//go:build integration

package pipeline

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_SweepsTheCopiesADirectRunBefore1020Left is #2312's end to end
// check. A direct upload from v0.31.0 to v0.43.x stored each file at
// uploads/<id>/<path>, before #1020 moved them under files/, and saved no
// partial manifest (#1318) and no file's mode (#1342): what it left of a run
// stopped part way is those objects and a local resume state with no
// settings. Its resume finds no saved progress, starts afresh under the
// upload's ID, and stores every file again. The stopped run's copies stayed:
// swept 0, undeleted 0, named by no manifest, billed, with no word. The
// sweep takes them now, once the manifest is stored, as it takes any object
// a stopped run left, whether the resume stores its files or packs them into
// chunks: each copy is deleted and counted, that of a file the source no
// longer has too. Another upload's object at such a key is left.
//
// The stopped run is made as such a release left it: each object PUT at
// that key with the metadata that uploader gave it, no partial manifest, and
// a state file with only the fields such a release wrote.
func TestResume_SweepsTheCopiesADirectRunBefore1020Left(t *testing.T) {
	for _, mode := range []string{resume.TransferModeDirect, resume.TransferModeChunked} {
		t.Run(mode, func(t *testing.T) { resumeAfterADirectRunBefore1020(t, mode) })
	}
}

func resumeAfterADirectRunBefore1020(t *testing.T, mode string) {
	const files, storedFirst = 8, 5
	f := newModeFixture(t)
	src := t.TempDir()
	writePrefixedFiles(t, src, "d", files-1, 8*1024)
	writePrefixedFiles(t, filepath.Join(src, "sub"), "s", 1, 4*1024)
	writePrefixedFiles(t, src, "gone", 1, 2*1024)
	prefix := fmt.Sprintf("resume-pre-files-2312-%s-%d", mode, time.Now().UnixNano())
	uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.DeleteState(uploadID) })
	root := manifest.UploadKey(prefix, uploadID, "")

	// The stopped run stored storedFirst files and the one the source loses,
	// each at the key a release before #1020 gave it, as that release's
	// direct uploader PUT them.
	rels := []string{"d00000.dat", "d00001.dat", "d00002.dat", "d00003.dat", "sub/s00000.dat", "gone00000.dat"}
	require.Len(t, rels, storedFirst+1)
	var copies []string
	var copyBytes int64
	for _, rel := range rels {
		abs := filepath.Join(src, filepath.FromSlash(rel))
		body, err := os.ReadFile(abs)
		require.NoError(t, err)
		key := path.Join(prefix, "uploads", uploadID, rel)
		require.Equal(t, root+rel, key, "such a release keyed %s in the upload's own root", rel)
		_, err = f.plain.PutObject(f.ctx, &s3.PutObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(key),
			Body: bytes.NewReader(body), ContentType: aws.String("application/octet-stream"),
			Metadata: map[string]string{"cargoship-mode": "direct", "cargoship-file-path": abs,
				"cargoship-file-size": strconv.Itoa(len(body))}})
		require.NoError(t, err)
		copies = append(copies, key)
		copyBytes += int64(len(body))
	}
	// Another upload's object, at such a key.
	other := path.Join(prefix, "uploads", uploadID+"-other", "d00000.dat")
	_, err := f.plain.PutObject(f.ctx, &s3.PutObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(other),
		Body: strings.NewReader("another upload's")})
	require.NoError(t, err)
	_, err = manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.Error(t, err, "such a release saved no partial manifest for a direct upload")

	// The state such a release saved: no settings, no transfer mode.
	stateDir, err := resume.GetStateDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(stateDir, 0o700))
	started := time.Now().Add(-time.Minute).UTC()
	state, err := json.Marshal(map[string]any{
		"upload_id": uploadID, "start_time": started, "last_save_time": started.Add(30 * time.Second),
		"source_dir": src, "bucket": f.bucket, "prefix": prefix, "region": f.region, "encrypt_manifest": false,
		"shard_count": 4, "total_files": files, "total_bytes": 7*8*1024 + 4*1024 + 2*1024,
		"completed_files": storedFirst + 1, "completed_bytes": copyBytes,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, uploadID+resume.StateFileExtension), state, 0o600))

	// The file is gone from the source before the resume.
	require.NoError(t, os.Remove(filepath.Join(src, "gone00000.dat")))
	// The resume starts in a later second than S3 dated the copies to,
	// whatever the skew between the clocks (#2182, #2203), as the #2052 test
	// waits.
	wait := time.Until(time.Now().Truncate(time.Second).Add(1100 * time.Millisecond))
	if s3Wait := time.Until(f.lastModified(t, root, "/gone00000.dat").Truncate(time.Second).Add(3100 * time.Millisecond)); s3Wait > wait {
		wait = s3Wait
	}
	time.Sleep(wait)

	base := PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region,
		UseRealS3: true, S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: src, DirectUploadWorkers: 2,
		EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 1,
	}
	cfg := resumeConfig(t, base, uploadID)
	if mode == resume.TransferModeDirect {
		cfg.ForceDirectUpload = true
	} else {
		RequireChunkedUpload(cfg)
	}
	cfg.S3Client = f.client(http.DefaultTransport)
	p, err := NewPipeline(cfg)
	require.NoError(t, err)
	r, err := p.Run(f.ctx, src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)

	assert.Equal(t, int64(len(copies)), r.Swept.Objects, "the resume sweeps each copy the stopped run left")
	assert.Equal(t, copyBytes, r.Swept.Bytes)
	assert.Zero(t, r.Undeleted, "nothing is kept")
	for _, k := range copies {
		_, err := f.plain.HeadObject(f.ctx, &s3.HeadObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(k)})
		var nf *types.NotFound
		assert.True(t, errors.As(err, &nf), "%s is deleted: %v", k, err)
	}
	_, err = f.plain.HeadObject(f.ctx, &s3.HeadObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(other)})
	assert.NoError(t, err, "the other upload's object is left as it was")

	m, err := manifest.DownloadFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.NoError(t, err)
	require.Len(t, m.Files, files)
	named := map[string]bool{}
	for _, c := range m.Chunks {
		named[objectKeyFor(prefix, c.S3Key)] = true
	}
	for _, fe := range m.Files {
		if mode == resume.TransferModeDirect {
			assert.True(t, strings.HasPrefix(fe.S3Key, root+DirectFilesSegment+"/"), "%s is stored under files/: %s",
				fe.Path, fe.S3Key)
			named[fe.S3Key] = true
		}
	}
	for _, k := range f.allKeys(t, root) {
		assert.True(t, named[k] || strings.HasPrefix(strings.TrimPrefix(k, root), manifestObjectPrefix),
			"%s is stored under the upload and named by no manifest", k)
	}

	restored := restoreAll1766(t, f.plain, f.bucket, prefix, m)
	require.Len(t, restored, files)
	for name, got := range restored {
		rel := name
		if strings.HasPrefix(name, "s") {
			rel = filepath.Join("sub", name)
		}
		want, err := os.ReadFile(filepath.Join(src, rel))
		require.NoError(t, err)
		assert.True(t, bytes.Equal(want, got), "%s restores as it is", name)
	}
}
