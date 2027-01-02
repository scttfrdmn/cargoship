//go:build integration

package cmd

import (
	"context"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// encryptedCompleted is completedWithLeftState of an upload stored under the
// KMS key key, and with --encrypt-manifest when encryptManifest.
func encryptedCompleted(t *testing.T, e *uploadEmulator, prefix, key string, encryptManifest bool) (string, string) {
	t.Helper()
	return completedWithLeftStateWith(t, e, prefix, func(cfg *pipeline.PipelineConfig) {
		cfg.KMSKeyID, cfg.EncryptManifest = key, encryptManifest
		if encryptManifest {
			cfg.KMSClient = e.kms
		}
	})
}

// TestResume_AChangedCompletedEncryptedUploadKeepsItsEncryption pins #1786
// review round 7, I2. A resume that finds its upload completed, with the
// source changed since, starts a new upload, which took only the run's
// flags. So `create upload --resume` or `upload --resume` with no encryption
// flags, of an upload stored under a KMS key (and --encrypt-manifest), stored
// the new upload, and a manifest that lists every path, in plaintext, saying
// only that it started a new upload. A resume of an unfinished upload keeps
// its encryption (#913, #1527), so --resume is relied on to. It exits 2 now,
// and the state is kept, so the same command is refused again. A run that
// names its encryption, or keeps a key in the config file, takes it. create
// upload has no --encrypt-manifest, so it is refused for an
// --encrypt-manifest upload whatever its flags, and names `cargoship upload`.
func TestResume_AChangedCompletedEncryptedUploadKeepsItsEncryption(t *testing.T) {
	for i, c := range []struct {
		name            string
		encryptManifest bool     // the completed upload was stored with --encrypt-manifest
		noState         bool     // this machine has no local resume state of it
		configKey       bool     // the config file sets storage.kms_key_id to another key
		create          bool     // create upload --resume, not upload --resume
		withKey         bool     // the run passes --kms-key-id, with another key
		extra           []string // more flags the run passes
		usage           string
	}{
		// Round 8, I1 and I2: a run that asks for less encryption is refused
		// too; the way to store less is a run without --resume.
		{name: "upload --resume --kms-key-id \"\", a KMS key", extra: []string{"--kms-key-id", ""},
			usage: "passes --kms-key-id \"\", so it would be stored without a KMS key"},
		{name: "upload --resume --encrypt-manifest=false, a KMS key", extra: []string{"--encrypt-manifest=false"},
			usage: "so it would be stored without a KMS key"},
		{name: "upload --resume --kms-key-id --encrypt-manifest=false, --encrypt-manifest", encryptManifest: true,
			withKey: true, extra: []string{"--encrypt-manifest=false"},
			usage: "passes --encrypt-manifest=false, so it would be stored with its manifest, which lists every file's path, in plaintext"},
		// #1895 review round 2: --encrypt-manifest=false isn't why there is no key.
		{name: "upload --resume --encrypt-manifest=false, --encrypt-manifest", encryptManifest: true,
			extra: []string{"--encrypt-manifest=false"},
			usage: "this run names no KMS key and passes --encrypt-manifest=false, so it would be stored without a KMS key " +
				"and with its manifest, which lists every file's path, in plaintext"},
		{name: "create upload --resume --kms-key-id \"\", a KMS key", create: true, extra: []string{"--kms-key-id", ""},
			usage: "passes --kms-key-id \"\", so it would be stored without one"},
		{name: "create upload --resume --kms-key-id \"\", a KMS key, no local state", create: true, noState: true,
			extra: []string{"--kms-key-id", ""}, usage: "passes --kms-key-id \"\", so it would be stored without one"},
		{name: "upload --resume, a KMS key", usage: "names no encryption for it, so it would be stored without a KMS key"},
		{name: "upload --resume, a KMS key and --encrypt-manifest", encryptManifest: true,
			usage: "would be stored without a KMS key and with its manifest, which lists every file's path, in plaintext"},
		{name: "create upload --resume, a KMS key", create: true, usage: "names no KMS key for it, so it would be stored without one"},
		{name: "create upload --resume, a KMS key, no local state", create: true, noState: true,
			usage: "names no KMS key for it, so it would be stored without one"},
		{name: "create upload --resume, --encrypt-manifest", create: true, encryptManifest: true,
			usage: "create upload would write in plaintext: it takes no --encrypt-manifest. Run `cargoship upload"},
		{name: "create upload --resume --kms-key-id, --encrypt-manifest", create: true, encryptManifest: true, withKey: true,
			usage: "it takes no --encrypt-manifest"},
		// Round 7b (a): a key named without --encrypt-manifest.
		{name: "upload --resume --kms-key-id, a KMS key and --encrypt-manifest", encryptManifest: true, withKey: true,
			usage: "names no --encrypt-manifest, so it would be stored with its manifest, which lists every file's path, in plaintext"},
		{name: "upload --resume --kms-key-id", withKey: true},
		{name: "create upload --resume --kms-key-id", create: true, withKey: true},
		{name: "upload --resume, storage.kms_key_id", configKey: true},
		{name: "create upload --resume, storage.kms_key_id", create: true, configKey: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("completed-encrypted-1786-r7-%d", i)
			stored := e.newKey(t)
			src, id := encryptedCompleted(t, e, prefix, stored, c.encryptManifest)
			if c.noState {
				require.NoError(t, resume.DeleteStateNoting(id, resume.NotesTo(io.Discard)), "as `cargoship resume clean` does, or another host")
			}
			want := "" // the key the new upload is stored under
			var args []string
			if c.withKey {
				want = e.newKey(t)
				args = []string{"--kms-key-id", want}
			}
			args = append(args, c.extra...)
			if c.configKey {
				want = e.newKey(t)
				st, err := resume.LoadState(id)
				require.NoError(t, err)
				// The state dir moves with HOME, so the state is copied there.
				encryptionConfigHome(t, fmt.Sprintf("storage:\n  kms_key_id: %s\n", want))
				require.NoError(t, resume.SaveState(st))
			}
			newTonight(t, src)
			before := e.keys(t, prefix)

			var out string
			var err error
			if c.create {
				out, err = e.createUpload(t, append([]string{src, "--prefix", prefix, "--resume", "--upload-id", id}, args...)...)
			} else {
				out, err = e.upload(t, src, prefix, append([]string{"--resume", "--direct-upload=false"}, args...)...)
			}
			if c.usage != "" {
				require.Error(t, err, "the new upload isn't stored in plaintext without a word:\n%s", out)
				assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
				assert.ErrorContains(t, err, c.usage)
				if c.noState {
					// #2844: no local state records the key, so only the final
					// manifest's content does, and it isn't named.
					assert.ErrorContains(t, err, "already completed, stored with a KMS key")
					assert.NotContains(t, err.Error(), stored)
				} else {
					assert.ErrorContains(t, err, "already completed, stored with KMS key "+stored)
				}
				assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
				assert.Equal(t, !c.noState, resume.StateExists(id), "the state is kept, so the same command is refused again")
				return
			}
			require.NoError(t, err, out)
			assert.Contains(t, out, "changed since")
			other, holds := e.otherUpload(t, prefix, id, "new-tonight.dat")
			assert.True(t, holds, "new upload %s stores new-tonight.dat", other)
			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, other)
			require.NoError(t, err)
			require.NotNil(t, m.Encryption, "the new upload is stored under the run's key")
			assert.Equal(t, want, m.Encryption.DataKMSKeyID)
		})
	}
}

// TestCreateUploadResume_ACompletedUploadKeepsItsClass pins #1786 review
// round 7, I1: `create upload --resume --storage-class GLACIER` of a
// completed STANDARD upload, unchanged since, exited 0, saying there was
// nothing to resume, where `upload --resume` exits 2. Its check of a completed
// upload ran only the encryption checks. The class is checked now, as a
// resume of the upload checks it. create upload takes no --auto-tier, and
// keeps a tiered upload's tiers, so a --storage-class on one exits 2 too: it
// would be taken and not used.
func TestCreateUploadResume_ACompletedUploadKeepsItsClass(t *testing.T) {
	tiered := func(cfg *pipeline.PipelineConfig) {
		cfg.TierSelector = &pipeline.StorageTierSelector{Enabled: true, DefaultClass: "STANDARD",
			HotDays: 30, ColdDays: 90, ArchiveDays: 180, FallbackToMtime: true}
	}
	for i, c := range []struct {
		name  string
		set   func(*pipeline.PipelineConfig)
		args  []string
		usage string
	}{
		{"--storage-class GLACIER on a STANDARD upload", nil, []string{"--storage-class", "GLACIER"},
			"was started with --storage-class STANDARD, and --storage-class is GLACIER"},
		{"--storage-class GLACIER on an --auto-tier upload", tiered, []string{"--storage-class", "GLACIER"},
			"so --storage-class GLACIER would not be used"},
		{"its own --storage-class", nil, []string{"--storage-class", "STANDARD"}, ""},
		{"an --auto-tier upload", tiered, nil, ""},
	} {
		for _, marked := range []bool{false, true} {
			name := c.name + ", state found completed"
			if marked {
				name = c.name + ", state marked completed"
			}
			t.Run(name, func(t *testing.T) {
				e := newUploadEmulator(t)
				prefix := fmt.Sprintf("completed-create-class-1786-r7-%d-%t", i, marked)
				src, id := completedWithLeftStateWith(t, e, prefix, c.set)
				if marked {
					require.NoError(t, resume.MarkCompleted(id), "as an earlier run that found it completed marks it")
				}
				classResumeOfCompletedBy(t, e, src, prefix, id, c.set != nil, marked, true, c.args, c.usage)
			})
		}
	}
}

// TestCreateUploadResume_ACompletedUploadWithNoLocalState pins #1786 review
// round 7, I1 and I3, for `create upload --resume` of a completed upload this
// machine has no local resume state of: one another host ran, or one
// `cargoship resume clean` cleared. The pipeline found the upload completed.
// Unchanged, it exited 0 whatever the flags, so a --kms-key-id the upload
// wasn't stored under and a --storage-class were taken and ignored. Changed,
// it exited 1, "run the same command again, and it starts a new upload", and
// every run did the same. The flags are checked now against what the final
// manifest records: its encryption. It doesn't record the class, so a
// --storage-class exits 2, as one that can't be checked. A changed directory
// is a new upload, as with a state.
func TestCreateUploadResume_ACompletedUploadWithNoLocalState(t *testing.T) {
	for i, c := range []struct {
		name    string
		changed bool
		args    func(t *testing.T, e *uploadEmulator) []string
		usage   string // in the exit-2 refusal; "" when the run exits 0
	}{
		{"unchanged", false, func(*testing.T, *uploadEmulator) []string { return nil }, ""},
		{"unchanged, --kms-key-id", false, func(t *testing.T, e *uploadEmulator) []string {
			return []string{"--kms-key-id", e.newKey(t)}
		}, "was started without a KMS key"},
		{"unchanged, --storage-class", false, func(*testing.T, *uploadEmulator) []string {
			return []string{"--storage-class", "GLACIER"}
		}, "its storage class can't be checked against --storage-class GLACIER"},
		{"changed", true, func(*testing.T, *uploadEmulator) []string { return nil }, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("completed-create-nostate-1786-r7-%d", i)
			src, id := completedWithLeftState(t, e, prefix)
			require.NoError(t, resume.DeleteStateNoting(id, resume.NotesTo(io.Discard)), "as `cargoship resume clean` does, or another host")
			if c.changed {
				newTonight(t, src)
			}
			before := e.keys(t, prefix)

			out, err := e.createUpload(t, append([]string{src, "--prefix", prefix, "--resume", "--upload-id", id}, c.args(t, e)...)...)
			if c.usage != "" {
				require.Error(t, err, "a flag a completed upload wasn't stored with isn't taken and ignored:\n%s", out)
				assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
				assert.ErrorContains(t, err, c.usage)
				assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
				return
			}
			require.NoError(t, err, out)
			if !c.changed {
				assert.Contains(t, out, "Upload "+id+" already completed — nothing to resume")
				assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
				return
			}
			assert.Contains(t, out, "changed since")
			assert.Contains(t, out, "starting a new upload")
			assert.NotContains(t, out, "local resume state is removed", "there was none")
			other, holds := e.otherUpload(t, prefix, id, "new-tonight.dat")
			assert.True(t, holds, "new upload %s stores new-tonight.dat", other)
			newUploadNamed(t, e, src, prefix, id, other, out)
		})
	}
}

// newUploadNamed pins #1786 review round 7b (c): `create upload --resume
// --upload-id id` that started new upload other, since its directory changed
// since id completed, says so, loudly: id stays changed, so a later run with
// --upload-id id starts another new upload, every time. It names other, and a
// run with --upload-id other finds it completed, with nothing to do.
func newUploadNamed(t *testing.T, e *uploadEmulator, src, prefix, id, other, out string) {
	t.Helper()
	// src as named: macOS's temp dir is under a link the run may resolve.
	assert.Contains(t, out, "upload "+id+" is complete, and ")
	assert.Contains(t, out, " changed since it, so this run starts new upload "+other)
	assert.Contains(t, out, "A later run with --upload-id "+id+" starts another new upload, every time: run it with "+
		"--upload-id "+other+" instead")
	again, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", other)
	require.NoError(t, err, again)
	assert.Contains(t, again, "Upload "+other+" already completed — nothing to resume")
}
