package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestKeptOnResume_ByCreate pins #1887: `create upload --resume` keeps what
// `upload --resume` keeps (keptOnResume), with the refusals naming its own
// flags and its own way to start a new upload, since it has no --force-restart
// and names the shard count --shards. It resumes the version an upload started
// as from the state's settings (#1740), with no --incremental to check.
func TestKeptOnResume_ByCreate(t *testing.T) {
	none := func(string) bool { return false }
	only := func(flag string) func(string) bool { return func(f string) bool { return f == flag } }
	state := &resume.UploadState{UploadID: "u", KMSKeyID: "alias/k", StorageClass: "GLACIER", ShardCount: 6,
		Settings: &resume.UploadSettings{TransferMode: resume.TransferModeChunked,
			PreviousUploadID: "p", SyncType: manifest.SyncTypeIncremental}}
	asked := resumeAsked{by: resumeByCreate, storageClass: "STANDARD", changed: none}

	k, err := keptOnResume(state, asked)
	require.NoError(t, err, "create upload resumes the version from the state, with no --incremental to pass")
	assert.Equal(t, resumeKept{kmsKeyID: "alias/k", storageClass: "GLACIER", mode: resume.TransferModeChunked, shardCount: 6}, k)

	_, err = keptOnResume(state, resumeAsked{storageClass: "STANDARD", changed: none})
	require.Error(t, err, "upload --resume still checks --incremental")
	assert.ErrorContains(t, err, "with --incremental")

	tiered := &resume.UploadState{UploadID: "u", StorageClass: "STANDARD",
		Settings: &resume.UploadSettings{Tier: &resume.TierSettings{HotDays: 7}}}
	for _, tc := range []struct {
		name  string
		state *resume.UploadState
		set   func(*resumeAsked)
		want  string
	}{
		{"another key", state, func(a *resumeAsked) { a.encryption = encryptionFlags{kmsKeyID: "alias/other", keySet: true} },
			"was started with --kms-key-id alias/k"},
		{"another class", state, func(a *resumeAsked) { a.changed = only("storage-class") },
			"was started with --storage-class GLACIER, and --storage-class is STANDARD; resume it without --storage-class, or with GLACIER"},
		{"another --shards", state, func(a *resumeAsked) { a.shardCount = 9 },
			"stores its chunks over 6 shards, and --shards 9 would resume it over 9; resume it without --shards"},
		{"--storage-class on a tiered upload", tiered, func(a *resumeAsked) { a.autoTier, a.changed = true, only("storage-class") },
			"was started with --auto-tier, which picks each chunk's storage class, so --storage-class STANDARD"},
		// #1895 review round 2: the tier and transfer-mode refusals take the
		// command's restart too. create upload has none of their flags today.
		{"another --tier-hot-days", tiered, func(a *resumeAsked) {
			a.autoTier, a.changed, a.tiers = true, only("tier-hot-days"), tierSettings{hotDays: 9}
		}, "was started with --tier-hot-days 7, and --tier-hot-days is 9"},
		{"--direct-upload on a chunked upload", state, func(a *resumeAsked) { a.directUpload = true },
			"stores its files in chunks, and --direct-upload or --force-direct-upload would resume it as direct objects"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := asked
			tc.set(&a)
			_, err := keptOnResume(tc.state, a)
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, tc.want)
			assert.ErrorContains(t, err, ", or run it without --resume to start a new upload")
			assert.NotContains(t, err.Error(), "--force-restart", "create upload has none")
			assert.NotContains(t, err.Error(), "--shard-count", "create upload names it --shards")
		})
	}

	// upload's own wording is kept.
	_, err = keptOnResume(state, resumeAsked{storageClass: "STANDARD", changed: none, shardCount: 9, incremental: true,
		prev: &manifest.Manifest{UploadID: "p"}})
	require.Error(t, err)
	assert.ErrorContains(t, err, "--shard-count 9")
	assert.ErrorContains(t, err, "or use --force-restart to start a new upload")
}
