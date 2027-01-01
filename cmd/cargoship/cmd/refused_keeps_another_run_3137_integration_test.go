//go:build integration

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// completedOnAnotherHost returns what completes upload id, a resume of it
// that set configures as interruptedUploadWith's run of it was configured,
// with the settings its local state records, as
// `upload --resume` on another host completes it: it runs with a home
// directory of its own, so it holds the lock of the upload's runs, and keeps
// its local state, where this test's runs don't look, and its requests go
// straight to the emulator. It is for a parentRace's act, which runs on a
// request's goroutine, so it reports a failure as its error.
func completedOnAnotherHost(t *testing.T, e *uploadEmulator, src, prefix, id string, set func(*pipeline.PipelineConfig)) func() error {
	t.Helper()
	st, err := resume.LoadState(id)
	require.NoError(t, err, "the interrupted run's local state")
	other := t.TempDir()
	// Restored as the test ends, as well as as the run ends.
	t.Setenv("HOME", os.Getenv("HOME"))
	t.Setenv("USERPROFILE", os.Getenv("USERPROFILE"))
	return func() error {
		home, profile := os.Getenv("HOME"), os.Getenv("USERPROFILE")
		_ = os.Setenv("HOME", other)
		_ = os.Setenv("USERPROFILE", other)
		defer func() {
			_ = os.Setenv("HOME", home)
			_ = os.Setenv("USERPROFILE", profile)
		}()
		cfg := pipeline.DefaultUploadConfig()
		cfg.ScannerWorkers, cfg.ArchiverWorkers, cfg.UploaderWorkers = 1, 2, 2
		cfg.S3Bucket, cfg.S3Prefix, cfg.S3Region, cfg.S3Client = e.bucket, prefix, testRegion, e.s3
		cfg.S3StorageClass = "STANDARD"
		cfg.UploadID, cfg.SourcePath = id, src
		cfg.ShardCount = 2
		cfg.EnablePartialManifest = true
		pipeline.RequireChunkedUpload(cfg)
		set(cfg)
		cfg.ResumeMode, cfg.ResumeUploadID = true, id
		pipeline.ApplyUploadSettings(cfg, st.Settings, io.Discard)
		p, err := pipeline.NewPipeline(cfg)
		if err != nil {
			return fmt.Errorf("the other host's resume: %w", err)
		}
		defer func() { _ = p.Close() }() // #3155 review, round 3: the lock of its upload's runs
		res, err := p.Run(context.Background(), src)
		switch {
		case err != nil:
			return fmt.Errorf("the other host's resume: %w", err)
		case !res.Success:
			return fmt.Errorf("the other host's resume failed: %v", res.Errors)
		}
		return nil
	}
}

// TestUploadResume_ARefusedVersionKeepsAnotherRunsUpload pins #3137's
// review of #3155, finding 4: refusedIncremental, which runs as `upload
// --resume`, `cargoship resume` or `create upload --resume` returns once
// the check just before the manifest refused the version, deleted every
// object under the upload's own uploads/<id>/, without the check
// cleanupPartialUpload makes first. R1, a resume of upload X on another
// host, completes X while R2, an `upload --incremental --resume` of X here,
// runs; X's parent is deleted then, and R2 is refused. R2 deleted R1's
// final manifest, and the chunks it names, which R2 stored at the same keys.
// It looks for a final manifest of the upload first now, and deletes
// nothing when one is stored.
func TestUploadResume_ARefusedVersionKeepsAnotherRunsUpload(t *testing.T) {
	ctx := context.Background()
	e := newUploadEmulator(t)
	prefix := "refused-keeps-3137"
	v := newTwoVersions(t, e, prefix)
	changed := rewriteVersion(t, v.src, "v3")
	id := fmt.Sprintf("20261230-%016x", time.Now().UnixNano())
	set := func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, v.parent
		cfg.IncludeOnlyFiles = changed
		cfg.DatasetID, cfg.VersionOrdinal = v.datasetID, 3
		cfg.AllowMixedRoots = new(bool)
	}
	e.interruptedUploadWith(t, v.src, prefix, id, set)
	prev := e.prevManifestFile(t, prefix, v.parent)

	r1 := completedOnAnotherHost(t, e, v.src, prefix, id, set)
	deleteParent := parentChanges[0].act(t, e, prefix, v.parent)
	race := newParentRace(t, e, firstDataWrite(prefix, v.root, v.parent), func() error {
		if err := r1(); err != nil {
			return err
		}
		return deleteParent()
	})
	endpointFor1625(t, race.url)

	out, err := e.upload(t, v.src, prefix, "--resume", "--incremental", "--prev-manifest", prev)
	require.True(t, race.fired, "R2 never stored a data object: %v\n%s", err, out)
	require.NoError(t, race.actErr)
	require.Error(t, err, "R2's parent was deleted while it ran, so its version must be refused: %s", out)
	var refused *parentChangedError
	require.True(t, errors.As(err, &refused), "%v", err)

	m, merr := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, merr, "R1's final manifest of upload %s must survive R2's refusal: %v", id, err)
	require.NotEmpty(t, m.Chunks)
	var missing []string
	for _, c := range m.Chunks {
		key := c.S3Key
		if !strings.HasPrefix(key, prefix+"/") {
			key = prefix + "/" + key
		}
		if _, herr := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)}); herr != nil {
			missing = append(missing, key)
		}
	}
	assert.Empty(t, missing, "R2's refusal deleted %d of the %d chunk(s) R1's manifest names", len(missing), len(m.Chunks))
	assert.ErrorContains(t, err, "Nothing was deleted")
	assert.ErrorContains(t, err, "s3://"+e.bucket+"/"+manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ))
}

// TestUploadResume_ARefusedVersionsDeleteHoldsTheUploadsLock pins #3155
// review, round 3, item A: the lock of upload X's runs under this state directory was
// released as the pipeline's Run returned, so refusedIncremental's HEAD of
// X's final manifest, and its delete of what X stored, ran without it: a
// cron `cargoship resume X` here could take the lock in between, and store
// at the keys the delete removes. The command holds the lock until its last
// delete is done now: a run that tries to take it at each delete the
// refusal makes is refused.
func TestUploadResume_ARefusedVersionsDeleteHoldsTheUploadsLock(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := "refused-locked-3155"
	v := newTwoVersions(t, e, prefix)
	changed := rewriteVersion(t, v.src, "v3")
	id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, v.src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, v.parent
		cfg.IncludeOnlyFiles = changed
		cfg.DatasetID, cfg.VersionOrdinal = v.datasetID, 3
		cfg.AllowMixedRoots = new(bool)
	})
	prev := e.prevManifestFile(t, prefix, v.parent)

	var mu sync.Mutex
	var takes []error // a run's take of the lock at each delete
	write := firstDataWrite(prefix, v.root, v.parent)
	race := newParentRace(t, e, func(r *http.Request, key, list string) bool {
		if r.Method == http.MethodDelete || r.Method == http.MethodPost && r.URL.Query().Has("delete") {
			l, err := resume.LockUpload(id) // as a cron `cargoship resume` of the upload here would
			if err == nil {
				_ = l.Release()
			}
			mu.Lock()
			takes = append(takes, err)
			mu.Unlock()
			return false
		}
		return write(r, key, list)
	}, parentChanges[0].act(t, e, prefix, v.parent))
	endpointFor1625(t, race.url)

	out, err := e.upload(t, v.src, prefix, "--resume", "--incremental", "--prev-manifest", prev)
	require.True(t, race.fired, "the resume never stored a data object: %v\n%s", err, out)
	require.NoError(t, race.actErr)
	require.Error(t, err, "the resume's parent was deleted while it ran, so its version must be refused: %s", out)
	require.ErrorContains(t, err, "The objects this upload stored were deleted")
	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, takes, "the refusal made no delete")
	for i, take := range takes {
		var locked *resume.UploadLockedError
		assert.True(t, errors.As(take, &locked), "delete %d of %d of what upload %s stored ran without the lock of its "+
			"runs: another run took it then: %v", i+1, len(takes), id, take)
	}
}
