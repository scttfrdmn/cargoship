//go:build integration

package pipeline

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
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

// TestResume_KeepsAndReportsTheCopiesADirectRunBefore1020Left is #2312's
// end to end check. A direct upload from v0.31.0 to v0.43.x stored each file
// at uploads/<id>/<path>, before #1020 moved them under files/, and saved no
// partial manifest (#1318) and no file's mode (#1342): what it left of a run
// stopped part way is those objects and a local resume state with no
// settings. Its resume finds no saved progress, starts afresh under the
// upload's ID, and stores every file again. The stopped run's copies
// stayed, billed, named by no manifest, with no word. They still stay, as
// nothing ties them to this resume's source or tells them from a run of
// that release still storing the upload (review round 2), but the resume
// says them, by count and bytes by class, lists their keys in a file, and
// counts them in Result.LegacyKept, whether it stores the files or packs
// them into chunks. Another upload's object at such a key is left out.
//
// The stopped run is made as such a release left it: each object PUT at
// that key, in the state's class, with the metadata that uploader gave it,
// no partial manifest, and a state file with only the fields such a release
// wrote, its shards' entries among them.
func TestResume_KeepsAndReportsTheCopiesADirectRunBefore1020Left(t *testing.T) {
	for _, tc := range []struct {
		mode  string
		class types.StorageClass
	}{
		{resume.TransferModeDirect, types.StorageClassGlacierIr},
		{resume.TransferModeChunked, types.StorageClassStandard},
	} {
		t.Run(tc.mode, func(t *testing.T) { resumeAfterADirectRunBefore1020(t, tc.mode, tc.class) })
	}
}

func resumeAfterADirectRunBefore1020(t *testing.T, mode string, class types.StorageClass) {
	const files, storedFirst, shards = 8, 5, 4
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
			Body: bytes.NewReader(body), ContentType: aws.String("application/octet-stream"), StorageClass: class,
			Metadata: map[string]string{"cargoship-mode": "direct", "cargoship-file-path": abs,
				"cargoship-file-size": strconv.Itoa(len(body))}})
		require.NoError(t, err)
		copies = append(copies, key)
		copyBytes += int64(len(body))
	}
	slices.Sort(copies)
	// Another upload's object, at such a key.
	other := path.Join(prefix, "uploads", uploadID+"-other", "d00000.dat")
	_, err := f.plain.PutObject(f.ctx, &s3.PutObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(other),
		Body: strings.NewReader("another upload's")})
	require.NoError(t, err)
	_, err = manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, prefix, uploadID)
	require.Error(t, err, "such a release saved no partial manifest for a direct upload")

	// The state such a release saved (pkg/resume.UploadState at v0.43.1): no
	// settings, no transfer mode, and an entry per shard, which a direct
	// upload left at zero.
	stateDir, err := resume.GetStateDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(stateDir, 0o700))
	started := time.Now().Add(-time.Minute).UTC()
	shardStates := make([]map[string]any, shards)
	for i := range shardStates {
		shardStates[i] = map[string]any{"shard_id": i, "completed_files": 0, "completed_bytes": 0}
	}
	state, err := json.Marshal(map[string]any{
		"upload_id": uploadID, "start_time": started, "last_save_time": started.Add(30 * time.Second),
		"source_dir": src, "bucket": f.bucket, "prefix": prefix, "region": f.region,
		"storage_class": string(class), "encrypt_manifest": false, "shard_count": shards, "shards": shardStates,
		"total_files": files + 1, "total_bytes": 7*8*1024 + 4*1024 + 2*1024,
		"completed_files": storedFirst + 1, "completed_bytes": copyBytes,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, uploadID+resume.StateFileExtension), state, 0o600))
	loaded, err := resume.LoadState(uploadID)
	require.NoError(t, err)
	require.Nil(t, loaded.Settings, "such a release recorded no settings")
	require.Len(t, loaded.Shards, shards)

	// The file is gone from the source before the resume.
	require.NoError(t, os.Remove(filepath.Join(src, "gone00000.dat")))

	base := PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region, S3StorageClass: loaded.StorageClass,
		UseRealS3: true, S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: src, DirectUploadWorkers: 2,
		EnableMultiPrefix: true, ShardCount: loaded.ShardCount, WorkersPerPrefix: 1,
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
	var r *Result
	stderr := captureStderr(t, func() {
		r, err = runClosed(f.ctx, p, src)
	})
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)

	kept := r.LegacyKept
	assert.Equal(t, LegacyKept{Objects: int64(len(copies)), Bytes: copyBytes, ByClass: map[types.StorageClass]ClassTotal{
		class: {Objects: int64(len(copies)), Bytes: copyBytes, Stored: copyBytes}}, KeysFile: kept.KeysFile}, kept,
		"the resume counts each copy the stopped run left, in the class S3 holds it in")
	require.NotEmpty(t, kept.KeysFile)
	data, err := os.ReadFile(kept.KeysFile)
	require.NoError(t, err)
	assert.Equal(t, strings.Join(copies, "\n")+"\n", string(data), "their keys, one per line")
	assert.Contains(t, stderr, fmt.Sprintf("⚠️  Kept 6 objects (%s in %s) under s3://%s/%s at keys a direct upload "+
		"before v0.44.0 stored its files at, which no manifest names (#2312).", sweptBytes(copyBytes), class, f.bucket, root))
	assert.Contains(t, stderr, "Their keys are in "+kept.KeysFile+", one per line.")
	assert.Zero(t, r.Swept.Objects, "the sweep deletes none of them")
	assert.Zero(t, r.Undeleted, "and the budget counts none")
	for _, k := range append(slices.Clone(copies), other) {
		_, err := f.plain.HeadObject(f.ctx, &s3.HeadObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(k)})
		assert.NoError(t, err, "%s is kept", k)
	}
	assert.NotContains(t, stderr, other, "another upload's object isn't named")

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
		assert.True(t, named[k] || slices.Contains(copies, k) || strings.HasPrefix(strings.TrimPrefix(k, root),
			manifestObjectPrefix), "%s is stored under the upload, named by no manifest and not reported", k)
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

// putCopyBefore1020 stores body at key, as a direct upload from v0.31.0 to
// v0.43.x stored its copy of the file at abs: in class, with the metadata
// that release's uploader gave it (v0.43.1 pkg/pipeline/direct_uploader.go).
func putCopyBefore1020(t *testing.T, f *modeFixture, key, abs, body string, class types.StorageClass) {
	t.Helper()
	_, err := f.plain.PutObject(f.ctx, &s3.PutObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(key),
		Body: strings.NewReader(body), ContentType: aws.String("application/octet-stream"), StorageClass: class,
		Metadata: map[string]string{"cargoship-mode": "direct", "cargoship-file-path": abs,
			"cargoship-file-size": strconv.Itoa(len(body))}})
	require.NoError(t, err)
}

// resumeBefore1020 writes the resume state a direct upload from v0.31.0 to
// v0.43.x saved of uploadID, of src to prefix, stopped after it stored
// stored files (pkg/resume.UploadState at v0.43.1), and returns the
// pipeline that resumes it in mode.
func resumeBefore1020(t *testing.T, f *modeFixture, mode, prefix, uploadID, src string, stored int) *Pipeline {
	t.Helper()
	t.Cleanup(func() { _ = resume.DeleteState(uploadID) })
	stateDir, err := resume.GetStateDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(stateDir, 0o700))
	started := time.Now().Add(-time.Minute).UTC()
	const shards = 4
	shardStates := make([]map[string]any, shards)
	for i := range shardStates {
		shardStates[i] = map[string]any{"shard_id": i, "completed_files": 0, "completed_bytes": 0}
	}
	state, err := json.Marshal(map[string]any{
		"upload_id": uploadID, "start_time": started, "last_save_time": started.Add(30 * time.Second),
		"source_dir": src, "bucket": f.bucket, "prefix": prefix, "region": f.region,
		"storage_class": string(types.StorageClassStandard), "encrypt_manifest": false, "shard_count": shards,
		"shards": shardStates, "total_files": stored + 1, "total_bytes": 1024, "completed_files": stored,
		"completed_bytes": 512,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, uploadID+resume.StateFileExtension), state, 0o600))
	base := PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region, S3StorageClass: string(types.StorageClassStandard),
		UseRealS3: true, S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: src, DirectUploadWorkers: 2,
		EnableMultiPrefix: true, ShardCount: shards, WorkersPerPrefix: 1,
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
	return p
}

// writeSource2312 writes each of files under src, its path its content.
func writeSource2312(t *testing.T, src string, files ...string) {
	t.Helper()
	for _, rel := range files {
		abs := filepath.Join(src, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o700))
		require.NoError(t, os.WriteFile(abs, []byte(rel+", now"), 0o600))
	}
}

// TestResume_KeepsTheCopiesADirectRunBefore1020StoredUnderFilesOrShard is
// #2312 review round 4's end to end check of the sweep. A direct upload
// from v0.31.0 to v0.43.x stored a source file whose path starts with files/
// or shard- at uploads/<id>/files/… or uploads/<id>/shard-…, where a run
// since v0.44.0 stores its files and chunks, and the resume's sweep deleted
// such a copy as a stopped run's data object, though it may be the only copy
// of its file. It keeps and reports it with the others now, whether the
// resume stores the files or packs them into chunks.
func TestResume_KeepsTheCopiesADirectRunBefore1020StoredUnderFilesOrShard(t *testing.T) {
	for _, mode := range []string{resume.TransferModeDirect, resume.TransferModeChunked} {
		t.Run(mode, func(t *testing.T) {
			f := newModeFixture(t)
			src := t.TempDir()
			writeSource2312(t, src, "a.txt", "files/x.txt", "shard-notes.txt")
			prefix := fmt.Sprintf("resume-pre-files-2312-data-%s-%d", mode, time.Now().UnixNano())
			uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
			root := manifest.UploadKey(prefix, uploadID, "")
			copies := []string{root + "a.txt", root + "files/x.txt", root + "shard-notes.txt"}
			for _, k := range copies {
				rel := strings.TrimPrefix(k, root)
				putCopyBefore1020(t, f, k, filepath.Join(src, filepath.FromSlash(rel)), rel+", as it was",
					types.StorageClassStandard)
			}
			// The sweep takes no object S3 dates from the second the resume
			// started on, so it starts three seconds after the copies, by
			// S3's clock, as #2052's check does.
			wait := time.Until(time.Now().Truncate(time.Second).Add(1100 * time.Millisecond))
			at := f.lastModified(t, root, "/shard-notes.txt")
			if s3Wait := time.Until(at.Truncate(time.Second).Add(3100 * time.Millisecond)); s3Wait > wait {
				wait = s3Wait
			}
			time.Sleep(wait)
			p := resumeBefore1020(t, f, mode, prefix, uploadID, src, len(copies))
			var r *Result
			var err error
			stderr := captureStderr(t, func() { r, err = runClosed(f.ctx, p, src) })
			require.NoError(t, err)
			require.True(t, r.Success, "errors: %v", r.Errors)

			assert.Equal(t, int64(len(copies)), r.LegacyKept.Objects, "each copy is kept and counted")
			require.NotEmpty(t, r.LegacyKept.KeysFile)
			data, err := os.ReadFile(r.LegacyKept.KeysFile)
			require.NoError(t, err)
			assert.Equal(t, strings.Join(copies, "\n")+"\n", string(data), "their keys, one per line")
			assert.Contains(t, stderr, fmt.Sprintf("⚠️  Kept 3 objects (%s in STANDARD) under s3://%s/%s at keys a "+
				"direct upload before v0.44.0 stored its files at", sweptBytes(r.LegacyKept.Bytes), f.bucket, root))
			assert.Zero(t, r.Swept.Objects, "the sweep deletes none of them")
			for _, k := range copies {
				out, err := f.plain.GetObject(f.ctx, &s3.GetObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(k)})
				require.NoError(t, err, "%s is kept", k)
				body, err := io.ReadAll(out.Body)
				_ = out.Body.Close()
				require.NoError(t, err)
				assert.Equal(t, strings.TrimPrefix(k, root)+", as it was", string(body), "%s is as it was", k)
			}
		})
	}
}

// TestResume_RefusesToStoreOverACopyADirectRunBefore1020Stored is #2312
// review round 4's end to end check of the refusal. Such an upload stored
// files/a.txt at uploads/<id>/files/a.txt, the key a run since v0.44.0
// stores a.txt at, and a chunk-shaped file at a chunk's key. The resume
// stored over the copy, which may be the only one of that file's bytes as
// they were. It refuses now, before it stores anything, naming the key and
// the file, and leaves the copy and the resume state as they were.
func TestResume_RefusesToStoreOverACopyADirectRunBefore1020Stored(t *testing.T) {
	for _, tc := range []struct {
		mode, at, what, store string
	}{
		{resume.TransferModeDirect, "files/a.txt", "a file", " (where it would store a.txt)"},
		{resume.TransferModeChunked, "shard-0/chunk-0.tar.zst", "a chunk", ""},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f := newModeFixture(t)
			src := t.TempDir()
			writeSource2312(t, src, "a.txt", tc.at)
			prefix := fmt.Sprintf("resume-pre-files-2312-over-%s-%d", tc.mode, time.Now().UnixNano())
			uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
			root := manifest.UploadKey(prefix, uploadID, "")
			copies := []string{root + "a.txt", root + tc.at}
			for _, k := range copies {
				rel := strings.TrimPrefix(k, root)
				putCopyBefore1020(t, f, k, filepath.Join(src, filepath.FromSlash(rel)), rel+", as it was",
					types.StorageClassStandard)
			}
			p := resumeBefore1020(t, f, tc.mode, prefix, uploadID, src, len(copies))
			_, err := runClosed(f.ctx, p, src)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "refusing to resume upload "+uploadID+" (#2312): 1 object is a copy a "+
				"direct upload before v0.44.0 stored of a file, which may be the only copy of that file, at a key "+
				"this resume would store "+tc.what+" at")
			assert.True(t, strings.HasSuffix(err.Error(), "s3://"+f.bucket+"/"+root+tc.at+tc.store), err)

			assert.ElementsMatch(t, copies, f.allKeys(t, root), "the resume stored nothing")
			out, err := f.plain.GetObject(f.ctx, &s3.GetObjectInput{Bucket: aws.String(f.bucket),
				Key: aws.String(root + tc.at)})
			require.NoError(t, err)
			body, err := io.ReadAll(out.Body)
			_ = out.Body.Close()
			require.NoError(t, err)
			assert.Equal(t, tc.at+", as it was", string(body), "the copy is as it was")
			_, err = resume.LoadState(uploadID)
			assert.NoError(t, err, "the resume state is kept, to resume again")
		})
	}
}
