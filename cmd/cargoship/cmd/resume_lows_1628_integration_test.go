//go:build integration

package cmd

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestUploadResume_KeepsTheStorageClass pins #1628's first low: `upload
// --resume` didn't take the storage class from the saved state, as
// `cargoship resume` does, so the rest of an upload started with
// --storage-class STANDARD_IA went to the flag's default, STANDARD, beside
// the chunks already stored. A resume now keeps the class the upload
// started with; one that names another, or turns --auto-tier on or off,
// exits 2.
func TestUploadResume_KeepsTheStorageClass(t *testing.T) {
	interrupted := func(t *testing.T, e *uploadEmulator, src, prefix string, set func(*pipeline.PipelineConfig)) string {
		t.Helper()
		id := fmt.Sprintf("20261205-%016x", time.Now().UnixNano())
		e.interruptedUploadWith(t, src, prefix, id, set)
		return id
	}
	ia := func(cfg *pipeline.PipelineConfig) { cfg.S3StorageClass = "STANDARD_IA" }

	t.Run("the class it started with", func(t *testing.T) {
		e := newUploadEmulator(t)
		src := interruptedSource(t)
		const prefix = "resume-class-1628"
		interrupted(t, e, src, prefix, ia)
		out, err := e.upload(t, src, prefix, "--resume")
		require.NoError(t, err, out)
		stored := e.storedByClass(t, prefix)
		assert.Equal(t, []cargoconfig.StorageClass{cargoconfig.StorageClassStandardIA}, keysOf(stored),
			"every chunk in the class the upload started with: %v", stored)
	})

	for _, tc := range []struct {
		name string
		set  func(*pipeline.PipelineConfig)
		args []string
		want string
	}{
		{"another class", ia, []string{"--storage-class", "GLACIER"}, "--storage-class STANDARD_IA"},
		{"--auto-tier added", ia, []string{"--auto-tier", "--yes"}, "without --auto-tier"},
		{"--auto-tier dropped", func(cfg *pipeline.PipelineConfig) {
			cfg.TierSelector = &pipeline.StorageTierSelector{Enabled: true, DefaultClass: types.StorageClassStandard,
				HotDays: 30, ColdDays: 90, ArchiveDays: 180, FallbackToMtime: true}
		}, nil, "with --auto-tier"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := interruptedSource(t)
			prefix := "resume-class-1628-" + strings.ReplaceAll(strings.TrimPrefix(tc.name, "--"), " ", "-")
			id := interrupted(t, e, src, prefix, tc.set)
			before := e.keys(t, prefix)
			out, err := e.upload(t, src, prefix, append([]string{"--resume"}, tc.args...)...)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, id)
			assert.ErrorContains(t, err, tc.want)
			assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
		})
	}
}

// keysOf returns m's keys, sorted.
func keysOf(m map[cargoconfig.StorageClass]storedClass) []cargoconfig.StorageClass {
	out := make([]cargoconfig.StorageClass, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// chunkProxy is a proxy in front of the emulator that hands each chunk
// write (a PUT or POST of a key with "/chunk-" in it) to chunk, and forwards
// everything else, and any chunk write chunk returns false for.
func chunkProxy(t *testing.T, chunk func(w http.ResponseWriter, r *http.Request) bool) string {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == http.MethodPut || r.Method == http.MethodPost) && strings.Contains(r.URL.Path, "/chunk-") && chunk(w, r) {
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// useEndpoint points the commands' S3 clients at u for the rest of the test.
func useEndpoint(t *testing.T, u string) {
	t.Helper()
	t.Setenv("AWS_ENDPOINT_URL", u)
	// The commands cache their S3 client per bucket; a cached one skips u.
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
}

// TestResumeCmd_SaysWhyItFailed pins #1628's second low: a `cargoship
// resume` whose upload failed said only "resume did not complete
// successfully", and dropped the errors that said why.
func TestResumeCmd_SaysWhyItFailed(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	const prefix = "resume-errors-1628"
	id := fmt.Sprintf("20261205-%016x", time.Now().UnixNano())
	e.interruptedPipelineUpload(t, src, prefix, id, "")
	useEndpoint(t, chunkProxy(t, func(w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
			`<Message>cargoship-test 1628: chunk writes are refused</Message></Error>`))
		return true
	}))

	out, err := runResumeCmd(t, id)
	require.Error(t, err, out)
	assert.ErrorContains(t, err, "chunk writes are refused", "the error that failed the upload")
	assert.Contains(t, out, "Resume failed", "the errors are listed, as upload lists them")
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	_, serr := resume.LoadState(id)
	assert.NoError(t, serr, "a failed resume keeps its state, so it can be resumed again")
}

// TestUploadResume_KeepsTheTierThresholds pins #1628's review: `upload
// --resume --auto-tier` tiered the rest of an upload by the --tier-* flags
// as given, their defaults included, not by the thresholds and the
// --tier-strategy the upload started with. A resume now takes the recorded
// ones, and a --tier-* flag that names another exits 2.
func TestUploadResume_KeepsTheTierThresholds(t *testing.T) {
	capped := func(cfg *pipeline.PipelineConfig) {
		cfg.TierSelector = &pipeline.StorageTierSelector{Enabled: true, DefaultClass: types.StorageClassStandard,
			HotDays: 7, ColdDays: 60, ArchiveDays: 120, MaxTier: types.StorageClassStandardIa, FallbackToMtime: true}
	}

	t.Run("the thresholds it started with", func(t *testing.T) {
		e := newUploadEmulator(t)
		src := interruptedSource(t)
		const prefix = "resume-tiers-1628"
		id := fmt.Sprintf("20261205-%016x", time.Now().UnixNano())
		e.interruptedUploadWith(t, src, prefix, id, capped)
		// No --yes, and no --tier-max: the --tier-max STANDARD_IA the upload
		// started with keeps the archive classes out, so there is nothing to
		// confirm. With the flags' defaults there is, and no terminal to ask.
		out, err := e.upload(t, src, prefix, "--resume", "--auto-tier")
		require.NoError(t, err, out)
		for class := range e.storedByClass(t, prefix) {
			assert.NotContains(t, []cargoconfig.StorageClass{cargoconfig.StorageClassGlacier, cargoconfig.StorageClassDeepArchive},
				class, "the upload's --tier-max keeps the rest out of the archive classes")
		}
	})

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"another --tier-hot-days", []string{"--tier-hot-days", "30"}, "--tier-hot-days 7"},
		{"another --tier-max", []string{"--tier-max", "GLACIER"}, "--tier-max STANDARD_IA"},
		{"another --tier-strategy", []string{"--tier-strategy", "tier-aware"}, "--tier-strategy youngest-file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := interruptedSource(t)
			prefix := "resume-tiers-1628-" + strings.ReplaceAll(strings.TrimPrefix(tc.name, "another --"), " ", "-")
			id := fmt.Sprintf("20261205-%016x", time.Now().UnixNano())
			e.interruptedUploadWith(t, src, prefix, id, capped)
			before := e.keys(t, prefix)
			out, err := e.upload(t, src, prefix, append([]string{"--resume", "--auto-tier", "--yes"}, tc.args...)...)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, id)
			assert.ErrorContains(t, err, tc.want)
			assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
		})
	}
}

// TestUploadResume_PromptsWithTheTiersItStartedWith pins the #1684 review:
// of the --tier-* settings an `upload --resume --auto-tier` takes from the
// upload (resumeTierSettings), only --tier-max was pinned end to end, so a
// resume that tiered by the flags' threshold days or strategy passed. The
// cost prompt of an upload that can reach the archive classes shows the
// selector the run tiers by, each threshold and a tier-aware strategy, so
// each is checked there. A "no" uploads nothing.
func TestUploadResume_PromptsWithTheTiersItStartedWith(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	const prefix = "resume-tiers-prompt-1684"
	id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.TierSelector = &pipeline.StorageTierSelector{Enabled: true, DefaultClass: types.StorageClassStandard,
			HotDays: 7, ColdDays: 60, ArchiveDays: 120, FallbackToMtime: true}
		cfg.TierChunkingStrategy = "tier-aware"
	})
	before := e.keys(t, prefix)

	// The flags' defaults (30, 90 and 180 days, youngest-file), and no --yes:
	// a reader that isn't a terminal's is taken for one (isInteractive).
	var out bytes.Buffer
	c := NewUploadCmd()
	c.SetArgs([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet", "--ignore-budget",
		"--resume", "--auto-tier"})
	c.SetIn(strings.NewReader("n\n"))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	err := c.Execute()
	require.Error(t, err, out.String())
	assert.ErrorContains(t, err, "cancelled by user")
	for _, want := range []string{
		"STANDARD (accessed within 7 days)",
		"GLACIER (not accessed for 60 days)",
		"DEEP_ARCHIVE (not accessed for 120 days)",
		"--tier-strategy tier-aware groups files by tier first",
	} {
		assert.Contains(t, out.String(), want, "the resume tiers by what the upload started with")
	}
	assert.ElementsMatch(t, before, e.keys(t, prefix), "a no uploads nothing")
}

// TestUploadResume_AutoTierOnAnOldStateInAnotherClass pins #1628's review: a
// state saved before #1011 recorded the settings says nothing of
// --auto-tier, so `upload --resume --auto-tier` wasn't checked, and an upload
// started in GLACIER resumed tiered, its chunks in GLACIER and the rest in
// the classes --auto-tier picks. --auto-tier never stores in a recorded class
// other than STANDARD (it refuses --storage-class), so such a state started
// without it, and the resume now exits 2.
func TestUploadResume_AutoTierOnAnOldStateInAnotherClass(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	const prefix = "resume-old-class-1628"
	id := fmt.Sprintf("20261205-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) { cfg.S3StorageClass = "GLACIER" })
	old, err := resume.LoadState(id)
	require.NoError(t, err)
	old.Settings = nil // as saved before #1011
	require.NoError(t, resume.SaveState(old))
	before := e.keys(t, prefix)

	out, err := e.upload(t, src, prefix, "--resume", "--auto-tier", "--yes")
	require.Error(t, err, "an upload started in GLACIER must not resume tiered: %s", out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, id)
	assert.ErrorContains(t, err, "GLACIER")
	assert.ErrorContains(t, err, "without --auto-tier")
	assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
}

// TestUploadResume_ChecksAccessWithTheUploadsKey pins #1628's review:
// --check-access ran before the resume decided the KMS key, so `upload
// --resume --check-access` of an upload started with --kms-key-id checked the
// bucket's default key, or none, instead of the key the rest is stored under.
func TestUploadResume_ChecksAccessWithTheUploadsKey(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	const prefix = "resume-access-1628"
	key := e.newKey(t)
	id := fmt.Sprintf("20261205-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) { cfg.KMSKeyID = key })

	var out string
	var err error
	stdout := captureStdout(t, func() { out, err = e.upload(t, src, prefix, "--resume", "--check-access") })
	require.NoError(t, err, out)
	assert.Contains(t, stdout, "Access-control posture", "the access check ran")
	assert.Contains(t, stdout, key, "it checks the key the upload stores the rest under")
	assert.NotContains(t, stdout, "No default SSE-KMS key on the bucket to inspect")
}
