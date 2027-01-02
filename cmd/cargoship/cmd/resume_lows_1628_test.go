package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumeStorageClass pins #1628's rule for the storage class of an
// `upload --resume`: the one the upload started with, unless --storage-class
// names another, or --auto-tier is turned on or off, which exit 2.
func TestResumeStorageClass(t *testing.T) {
	plain := &resume.UploadState{UploadID: "u", StorageClass: "STANDARD_IA", Settings: &resume.UploadSettings{}}
	tiered := &resume.UploadState{UploadID: "u", StorageClass: "STANDARD", Settings: &resume.UploadSettings{Tier: &resume.TierSettings{}}}
	old := &resume.UploadState{UploadID: "u", StorageClass: "GLACIER"} // saved before #1011's settings
	tests := []struct {
		name      string
		state     *resume.UploadState
		class     string
		classSet  bool
		autoTier  bool
		want      string
		wantUsage string
	}{
		{"the flag's default", plain, "STANDARD", false, false, "STANDARD_IA", ""},
		{"the config file's default", plain, "GLACIER", false, false, "STANDARD_IA", ""},
		{"the same class", plain, "standard_ia", true, false, "STANDARD_IA", ""},
		{"another class", plain, "GLACIER", true, false, "", "--storage-class STANDARD_IA"},
		{"--auto-tier added", plain, "STANDARD", false, true, "", "without --auto-tier"},
		{"--auto-tier kept", tiered, "STANDARD", false, true, "STANDARD", ""},
		{"--auto-tier dropped", tiered, "STANDARD", false, false, "", "with --auto-tier"},
		{"a state with no settings", old, "STANDARD", false, false, "GLACIER", ""},
		{"a state with no class", &resume.UploadState{UploadID: "u"}, "GLACIER", true, false, "GLACIER", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resumeStorageClass(tt.state, tt.class, tt.classSet, tt.autoTier)
			if tt.wantUsage == "" {
				require.NoError(t, err)
				assert.Equal(t, tt.want, got)
				return
			}
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err))
			assert.ErrorContains(t, err, tt.wantUsage)
			assert.ErrorContains(t, err, "--force-restart")
		})
	}
}

// TestResumeFailure pins #1628: a failed resume says why, and how many
// errors there were.
func TestResumeFailure(t *testing.T) {
	var warn bytes.Buffer
	errs := make([]error, 7)
	for i := range errs {
		errs[i] = fmt.Errorf("chunk %d: refused", i)
	}
	err := resumeFailure(&warn, "u", "", &pipeline.Result{Errors: errs})
	assert.ErrorIs(t, err, errs[0])
	assert.ErrorContains(t, err, "7 error(s)")
	assert.ErrorContains(t, err, "`cargoship resume u`")
	assert.Contains(t, warn.String(), "chunk 4: refused")
	assert.NotContains(t, warn.String(), "chunk 5: refused")
	assert.Contains(t, warn.String(), "and 2 more errors")

	err = resumeFailure(&warn, "u", "", &pipeline.Result{})
	assert.ErrorContains(t, err, "reported no error")
}

// TestResumeInterruptedError: a stopped resume exits as a stopped upload does,
// and names the command that continues it.
func TestResumeInterruptedError(t *testing.T) {
	err := error(&resumeInterruptedError{InterruptedError: &InterruptedError{Signal: syscall.SIGINT, UploadID: "u"}})
	var interrupted *InterruptedError
	require.True(t, errors.As(err, &interrupted))
	assert.Equal(t, ExitInterrupted, ExitCode(err))
	assert.ErrorContains(t, err, "`cargoship resume u`")
	assert.NotContains(t, err.Error(), "--resume")
}

// TestResumeTierSettings pins #1628's review: an --auto-tier resume tiers by
// the --tier-* settings the upload started with, and a --tier-* flag passed
// with another value exits 2.
func TestResumeTierSettings(t *testing.T) {
	capped := &resume.UploadState{UploadID: "u", Settings: &resume.UploadSettings{
		Tier: &resume.TierSettings{HotDays: 7, ColdDays: 60, ArchiveDays: 120, MaxTier: "STANDARD_IA"}}}
	uncapped := &resume.UploadState{UploadID: "u", Settings: &resume.UploadSettings{TierChunkingStrategy: "tier-aware",
		Tier: &resume.TierSettings{HotDays: 7, ColdDays: 60, ArchiveDays: 120}}}
	defaults := tierSettings{hotDays: 30, coldDays: 90, archiveDays: 180, strategy: "youngest-file"}
	started := tierSettings{hotDays: 7, coldDays: 60, archiveDays: 120, max: types.StorageClassStandardIa, strategy: "youngest-file"}
	withMax := func(c types.StorageClass) tierSettings { s := defaults; s.max = c; return s }
	tests := []struct {
		name      string
		state     *resume.UploadState
		tiers     tierSettings
		passed    []string
		want      tierSettings
		wantUsage string
	}{
		{"the flags' defaults", capped, defaults, nil, started, ""},
		{"the same values", capped, started, []string{"tier-hot-days", "tier-max", "tier-strategy"}, started, ""},
		{"another --tier-hot-days", capped, defaults, []string{"tier-hot-days"}, tierSettings{},
			"with --tier-hot-days 7, and --tier-hot-days is 30; resume it without --tier-hot-days, or with 7,"},
		{"another --tier-cold-days", capped, defaults, []string{"tier-cold-days"}, tierSettings{}, "--tier-cold-days 60"},
		{"another --tier-archive-days", capped, defaults, []string{"tier-archive-days"}, tierSettings{}, "--tier-archive-days 120"},
		{"another --tier-max", capped, withMax(types.StorageClassGlacier), []string{"tier-max"}, tierSettings{},
			"with --tier-max STANDARD_IA, and --tier-max is GLACIER; resume it without --tier-max, or with STANDARD_IA"},
		{"an empty --tier-max", capped, defaults, []string{"tier-max"}, tierSettings{}, "--tier-max is empty"},
		{"a --tier-max on an uncapped upload", uncapped, withMax(types.StorageClassStandardIa), []string{"tier-max"}, tierSettings{},
			"started without --tier-max, and --tier-max is STANDARD_IA; resume it without --tier-max, or use"},
		{"the strategy it started with", uncapped, defaults, nil,
			tierSettings{hotDays: 7, coldDays: 60, archiveDays: 120, strategy: "tier-aware"}, ""},
		{"another --tier-strategy", uncapped, defaults, []string{"tier-strategy"}, tierSettings{}, "--tier-strategy tier-aware"},
		{"a state with no tier selector", &resume.UploadState{UploadID: "u", Settings: &resume.UploadSettings{}},
			defaults, []string{"tier-hot-days"}, defaults, ""},
		{"a state with no settings", &resume.UploadState{UploadID: "u"}, defaults, []string{"tier-hot-days"}, defaults, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resumeTierSettings(tt.state, tt.tiers, func(flag string) bool { return slices.Contains(tt.passed, flag) })
			if tt.wantUsage == "" {
				require.NoError(t, err)
				assert.Equal(t, tt.want, got)
				return
			}
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err))
			assert.ErrorContains(t, err, "upload u was started ")
			assert.ErrorContains(t, err, tt.wantUsage)
			assert.ErrorContains(t, err, "--force-restart")
		})
	}
}

// TestKeptOnResume: a resume keeps what the upload started with, and a flag
// that asks for another refuses it. upload settles this before it asks
// whether to resume (#1628).
func TestKeptOnResume(t *testing.T) {
	state := &resume.UploadState{UploadID: "u", KMSKeyID: "alias/k", EncryptManifest: true, ShardCount: 6,
		Settings: &resume.UploadSettings{TransferMode: resume.TransferModeChunked,
			Tier: &resume.TierSettings{HotDays: 7, ColdDays: 60, ArchiveDays: 120, MaxTier: "STANDARD_IA"}}}
	none := func(string) bool { return false }
	asked := resumeAsked{storageClass: "STANDARD", autoTier: true, changed: none,
		tiers: tierSettings{hotDays: 30, coldDays: 90, archiveDays: 180, strategy: "youngest-file"}}

	k, err := keptOnResume(state, asked)
	require.NoError(t, err)
	assert.Equal(t, resumeKept{kmsKeyID: "alias/k", encryptManifest: true, storageClass: "STANDARD",
		tiers: tierSettings{hotDays: 7, coldDays: 60, archiveDays: 120, max: types.StorageClassStandardIa, strategy: "youngest-file"},
		mode:  resume.TransferModeChunked, shardCount: 6,
		// #2386: a recorded shard strategy of none is round-robin.
		chunks: chunkSettings{shardStrategy: pipeline.ShardStrategyRoundRobin}}, k)

	for _, tc := range []struct {
		name string
		set  func(*resumeAsked)
		want string
	}{
		{"another key", func(a *resumeAsked) { a.encryption = encryptionFlags{kmsKeyID: "alias/other", keySet: true} },
			"was started with --kms-key-id alias/k"},
		{"--auto-tier dropped", func(a *resumeAsked) { a.autoTier = false }, "with --auto-tier"},
		{"another --tier-hot-days", func(a *resumeAsked) { a.changed = func(f string) bool { return f == "tier-hot-days" } },
			"--tier-hot-days 7"},
		{"--direct-upload", func(a *resumeAsked) { a.directUpload = true }, "stores its files in chunks"},
		{"another --shard-count", func(a *resumeAsked) { a.shardCount = 9 }, "over 6 shards"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := asked
			tc.set(&a)
			_, err := keptOnResume(state, a)
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, tc.want)
		})
	}

	direct := &resume.UploadState{UploadID: "u", Settings: &resume.UploadSettings{TransferMode: resume.TransferModeDirect}}
	_, err = keptOnResume(direct, resumeAsked{storageClass: "STANDARD", changed: none, chunkFlags: []string{"--chunk-size-mb"}})
	require.Error(t, err)
	assert.Equal(t, ExitUsage, ExitCode(err))
	assert.ErrorContains(t, err, "in no chunk")
}

// TestSettleResume_AnsweredYes pins the #1684 review: after a "yes" at the
// prompt, a resume the flags can't make, or that security.require_encryption
// refuses, says that answering no starts a new upload, as resuming.md says.
// The encryption refusal didn't. With --resume there is no prompt, and
// neither says it.
func TestSettleResume_AnsweredYes(t *testing.T) {
	const suffix = "Answering no to the prompt starts a new upload instead"
	none := func(string) bool { return false }
	plain := &resume.UploadState{UploadID: "u", Settings: &resume.UploadSettings{TransferMode: resume.TransferModeChunked}}
	asked := resumeAsked{storageClass: "STANDARD", changed: none}
	required := &config.FileSettings{Path: "/c.yaml", RequireEncryption: true}
	for _, tc := range []struct {
		name     string
		settings *config.FileSettings
		asked    resumeAsked
		want     string
	}{
		{"security.require_encryption", required, asked, "security.require_encryption"},
		{"a flag it can't keep", &config.FileSettings{}, resumeAsked{storageClass: "STANDARD", changed: none, directUpload: true},
			"stores its files in chunks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, answered := range []bool{true, false} {
				_, err := settleResume(tc.settings, plain, tc.asked, answered)
				require.Error(t, err)
				assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
				assert.ErrorContains(t, err, tc.want)
				if answered {
					assert.ErrorContains(t, err, suffix, "after a yes at the prompt")
				} else {
					assert.NotContains(t, err.Error(), suffix, "with --resume, nothing was asked")
				}
			}
		})
	}

	kept, err := settleResume(&config.FileSettings{}, plain, asked, true)
	require.NoError(t, err)
	assert.Equal(t, resume.TransferModeChunked, kept.mode, "what the resume keeps")
}

// TestResumeStorageClass_AutoTierOnAnOldState pins #1628's review: a state
// saved before #1011 says nothing of --auto-tier, but one in a class other
// than STANDARD wasn't started with it (--auto-tier refuses --storage-class,
// and doesn't read the config file's class), so --auto-tier on it exits 2.
func TestResumeStorageClass_AutoTierOnAnOldState(t *testing.T) {
	glacier := &resume.UploadState{UploadID: "u", StorageClass: "GLACIER"}
	_, err := resumeStorageClass(glacier, "STANDARD", false, true)
	require.Error(t, err)
	assert.Equal(t, ExitUsage, ExitCode(err))
	assert.ErrorContains(t, err, "upload u was started in GLACIER")
	assert.ErrorContains(t, err, "resume it without --auto-tier")

	for _, class := range []string{"STANDARD", "standard", ""} {
		got, err := resumeStorageClass(&resume.UploadState{UploadID: "u", StorageClass: class}, "STANDARD", false, true)
		require.NoError(t, err, "a STANDARD state may have been tiered: %q", class)
		assert.Equal(t, "STANDARD", got)
	}
}

// TestNothingToResume_SaysDeleteWaits pins #1628's review of #1623:
// nothingToResume names `cargoship delete` for what the upload stored, and
// delete refuses an upload whose partial manifest was saved in the last 5
// minutes, as a running upload's is. The message says so.
func TestNothingToResume_SaysDeleteWaits(t *testing.T) {
	err := nothingToResume("b", "p", "20261205-nothing", "20261205-prev", 0)
	require.Error(t, err)
	assert.ErrorContains(t, err, "cargoship delete s3://b/p/uploads/20261205-nothing")
	assert.ErrorContains(t, err, "5 minutes")
}

// TestLoadPrevManifest_NoUploadID pins #1628's review of #1623: a
// --prev-manifest that records no upload ID was refused as "upload ," by the
// resume's check. It is refused as it is read, saying what is wrong and
// naming the file: no release since v0.58.0 records an empty upload ID, so
// FromJSON refuses it as the format floor refuses (#3168).
func TestLoadPrevManifest_NoUploadID(t *testing.T) {
	data, err := (&manifest.Manifest{Version: manifest.ManifestVersion}).ToJSON()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "prev.json")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	_, err = loadPrevManifest(path)
	require.Error(t, err)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.True(t, floor.Refused(err), "%v", err)
	assert.ErrorContains(t, err, `upload_id "" is not an upload ID`)
	assert.ErrorContains(t, err, path)
}
