//go:build integration && unix

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

// numberRace is a proxy in front of the emulator that runs act at the
// resume's first data write and, with failList, answers every LIST of the
// destination's uploads/ (the versions a number check reads) with 503
// SlowDown from then on.
type numberRace struct {
	url    string
	fired  atomic.Bool
	failed atomic.Int32
	mu     sync.Mutex
	actErr error
}

func newNumberRace(t *testing.T, e *uploadEmulator, u interruptedIncremental, act func() error, failList bool) *numberRace {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	data := firstDataWrite(u.prefix, u.root, u.parent)
	nr := &numberRace{}
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/"+e.bucket), "/")
		if data(r, key, "") {
			once.Do(func() {
				err := act()
				nr.mu.Lock()
				nr.actErr = err
				nr.mu.Unlock()
				nr.fired.Store(true)
			})
		}
		if failList && nr.fired.Load() && r.Method == http.MethodGet && r.URL.Query().Get("prefix") == u.prefix+"/uploads/" {
			nr.failed.Add(1)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>SlowDown</Code>` +
				`<Message>cargoship-test 1759: please reduce your request rate</Message></Error>`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	nr.url = srv.URL
	return nr
}

func (nr *numberRace) err() error {
	nr.mu.Lock()
	defer nr.mu.Unlock()
	return nr.actErr
}

// againFor is what a resume through command name says to run to try again.
func againFor(name, id string) string {
	if name == "cargoship resume" {
		return "run `cargoship resume " + id + "` again"
	}
	return "run the same command with --resume again"
}

// TestResume_AWriteTimeNumberCheckThatCantRun pins #1759's review round 3,
// item 1: the check of the version number just before the manifest is
// written sent what it couldn't list or read to io.Discard and let the write
// go. With another version 3 stored while the resume ran and the list of the
// destination's versions answering 503, both resumes exited 0 without a word,
// and the dataset held two version 3s; a manifest stored while the resume ran
// that couldn't be read was passed over the same way. A check that can't run
// at the write now refuses, as the parent's does: nothing is deleted, and the
// local state is kept to run the resume again.
func TestResume_AWriteTimeNumberCheckThatCantRun(t *testing.T) {
	ctx := context.Background()
	for i, c := range resumeCmds1759 {
		t.Run(c.name+"/the versions can't be listed", func(t *testing.T) {
			e := newUploadEmulator(t)
			u, prev := interruptedIncrementalCmd(t, e, fmt.Sprintf("resume-1759-r3-503-%d", i))
			taken := fmt.Sprintf("20261206-%016x", time.Now().UnixNano())
			race := newNumberRace(t, e, u, func() error {
				// Another version 3 on the same parent, as a concurrent
				// `upload --incremental` would store it.
				m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, u.prefix, u.parent)
				if err != nil {
					return err
				}
				m.UploadID, m.VersionOrdinal, m.PreviousManifestID = taken, 3, u.parent
				return m.UploadToS3(ctx, e.s3, true)
			}, true)
			endpointFor1625(t, race.url)

			out, err := c.run(t, e, u, prev)
			require.True(t, race.fired.Load(), "the resume never stored a data object: %v\n%s", err, out)
			require.NoError(t, race.err())
			require.Positive(t, race.failed.Load(), "the versions were never listed after the data")
			require.Error(t, err, "a resume whose version number couldn't be checked must not record its version: %s", out)
			assert.ErrorContains(t, err, "couldn't be checked just before its manifest was written")
			assert.ErrorContains(t, err, "SlowDown")
			assert.ErrorContains(t, err, "local resume state is kept: "+againFor(c.name, u.id))
			assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
			assert.True(t, resume.StateExists(u.id), "the local state is kept, so the upload can be resumed")

			// Once S3 answers, the resume finds the number taken.
			endpointFor1625(t, substrateURL)
			out, err = c.run(t, e, u, prev)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, taken)
		})
		t.Run(c.name+"/a manifest stored while it ran can't be read", func(t *testing.T) {
			e := newUploadEmulator(t)
			u, prev := interruptedIncrementalCmd(t, e, fmt.Sprintf("resume-1759-r3-unreadable-%d", i))
			other := fmt.Sprintf("20261206-%016x", time.Now().UnixNano())
			race := newNumberRace(t, e, u, func() error {
				_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
					Key:  aws.String(manifest.UploadKey(u.prefix, other, manifest.ManifestFileNameGZ)),
					Body: strings.NewReader("cargoship-test 1759: not a manifest")})
				return err
			}, false)
			endpointFor1625(t, race.url)

			out, err := c.run(t, e, u, prev)
			require.True(t, race.fired.Load(), "the resume never stored a data object: %v\n%s", err, out)
			require.NoError(t, race.err())
			require.Error(t, err, "a manifest that could hold the number can't be read, so the version must not be recorded: %s", out)
			assert.ErrorContains(t, err, "couldn't be checked just before its manifest was written")
			assert.ErrorContains(t, err, other)
			assert.ErrorContains(t, err, "local resume state is kept: "+againFor(c.name, u.id))
			assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
			assert.True(t, resume.StateExists(u.id), "the local state is kept, so the upload can be resumed")
		})
	}
}

// TestUploadResume_AnEncryptedVersionHoldsAFullVersionsNumber pins #1759's
// review round 3, item 2: only the version-number check (`versionCheck`,
// once `resumedVersionFree`) guards a resume that isn't --incremental, so its
// KMS read is tested there: a full version that continues a dataset, as
// `sync --force` stores one (NextFullVersion), whose number an encrypted
// version took while it was interrupted.
func TestUploadResume_AnEncryptedVersionHoldsAFullVersionsNumber(t *testing.T) {
	ctx := context.Background()
	e := newUploadEmulator(t) // KMS: skips without the emulator
	v := newTwoVersions(t, e, "resume-1759-r3-full")
	src, err := filepath.EvalSymlinks(v.src) // as upload resolves it, to find the state
	require.NoError(t, err)
	rewriteVersion(t, src, "v3")
	id := fmt.Sprintf("20261206-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, v.prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType = manifest.SyncTypeFull
		cfg.DatasetID, cfg.VersionOrdinal = v.datasetID, 3
	})
	_, err = e.upload(t, copySource(t, src), v.prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, v.prefix, v.parent),
		"--direct-upload=false", "--kms-key-id", e.newKey(t), "--encrypt-manifest", "--allow-mixed-roots")
	require.NoError(t, err)
	taken := e.newUploadID(t, v.prefix, v.root, v.parent, id)
	m, err := manifest.DownloadFromS3WithDecryption(ctx, e.s3, e.kms, e.bucket, v.prefix, taken)
	require.NoError(t, err)
	require.Equal(t, 3, m.VersionOrdinal)
	require.True(t, m.Encryption != nil && m.Encryption.ManifestEncrypted, "the other version 3 is encrypted")

	out, err := e.upload(t, src, v.prefix, "--resume", "--direct-upload=false")
	require.Error(t, err, "a resume must not record a second version 3 after an encrypted one: %s", out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, taken)
	assert.NotContains(t, versionsUnder(t, e, v.prefix), id, "no version is recorded")
}

// TestResumedParent_ASnapshotAResumeTook pins #1759's review round 3, item 5:
// the snapshot a resume takes, of a state that had none it could use, is
// saved, and a later resume compared with it without a word, as if the
// upload had taken it when it started. A change before the first resume
// isn't seen, and every later resume says so now.
func TestResumedParent_ASnapshotAResumeTook(t *testing.T) {
	ctx := context.Background()
	t.Run("taken by a resume", func(t *testing.T) {
		e := newUploadEmulator(t)
		u := newInterruptedIncremental(t, e, "resume-1759-r3-snapshot")
		state, err := resume.LoadState(u.id)
		require.NoError(t, err)
		var warn bytes.Buffer
		_, err = resumedParent(ctx, &warn, e.s3, nil, state, nil)
		require.NoError(t, err)
		require.Contains(t, warn.String(), "records no snapshot of the version it builds on")

		warn.Reset()
		p, err := resumedParent(ctx, &warn, e.s3, nil, state, nil)
		require.NoError(t, err)
		require.NotNil(t, p)
		assert.Contains(t, warn.String(), "was taken by an earlier resume, not when the upload started, so a rewrite of it before "+
			"that resume isn't seen; one since then is")
	})
	t.Run("taken when the upload started", func(t *testing.T) {
		e := newUploadEmulator(t)
		u, _ := interruptedIncrementalCmd(t, e, "resume-1759-r3-snapshot-own")
		state, err := resume.LoadState(u.id)
		require.NoError(t, err)
		var warn bytes.Buffer
		p, err := resumedParent(ctx, &warn, e.s3, nil, state, nil)
		require.NoError(t, err)
		require.NotNil(t, p)
		assert.Empty(t, warn.String(), "the upload's own snapshot needs no warning")
	})
}
