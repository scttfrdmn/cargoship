package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestChangeSince pins the test #1786's review round 3 makes of a source a
// resume found an upload of completed: by size and modification time, as
// incremental planning and sync compare a file, a file new, changed or gone
// is a change, and a file the upload's exclude patterns keep out is none.
func TestChangeSince(t *testing.T) {
	stored := func(t *testing.T) (string, *manifest.Manifest) {
		t.Helper()
		src := t.TempDir()
		m := &manifest.Manifest{UploadID: "u-1786", SourcePath: src}
		for _, name := range []string{"a.txt", "b.txt"} {
			p := filepath.Join(src, name)
			require.NoError(t, os.WriteFile(p, []byte("cargoship-test 1786 "+name), 0o600))
			fi, err := os.Stat(p)
			require.NoError(t, err)
			m.Files = append(m.Files, manifest.FileEntry{Path: p, Size: fi.Size(), ModTime: fi.ModTime(),
				S3Key: "uploads/u-1786/files/" + name})
		}
		return src, m
	}
	for _, tc := range []struct {
		name      string
		edit      func(t *testing.T, src string)
		excludes  []string
		countGone bool
		want      sourceChange
	}{
		{"unchanged", func(*testing.T, string) {}, nil, true, sourceChange{}},
		{"a file new", func(t *testing.T, src string) {
			require.NoError(t, os.WriteFile(filepath.Join(src, "new-tonight.dat"), []byte("x"), 0o600))
		}, nil, true, sourceChange{added: 1}},
		{"a file touched", func(t *testing.T, src string) {
			require.NoError(t, os.Chtimes(filepath.Join(src, "a.txt"), time.Now(), time.Now().Add(-time.Hour)))
		}, nil, true, sourceChange{changed: 1}},
		{"a file rewritten", func(t *testing.T, src string) {
			require.NoError(t, os.WriteFile(filepath.Join(src, "b.txt"), []byte("cargoship-test 1786, longer"), 0o600))
		}, nil, true, sourceChange{changed: 1}},
		{"a file gone", func(t *testing.T, src string) {
			require.NoError(t, os.Remove(filepath.Join(src, "a.txt")))
		}, nil, true, sourceChange{gone: 1}},
		{"a file gone, from an incremental upload's chain", func(t *testing.T, src string) {
			require.NoError(t, os.Remove(filepath.Join(src, "a.txt")))
		}, nil, false, sourceChange{}},
		{"a file the upload excludes, new", func(t *testing.T, src string) {
			require.NoError(t, os.WriteFile(filepath.Join(src, "scratch.tmp"), []byte("x"), 0o600))
		}, []string{"*.tmp"}, true, sourceChange{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, m := stored(t)
			tc.edit(t, src)
			got, err := changeSince(m, src, tc.excludes, tc.countGone)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.want != sourceChange{}, got.any())
		})
	}

	t.Run("a source that can't be scanned", func(t *testing.T) {
		_, err := changeSince(&manifest.Manifest{UploadID: "u-1786"}, filepath.Join(t.TempDir(), "gone"), nil, true)
		assert.Error(t, err)
	})
	assert.Equal(t, "1 new, 2 changed and 3 gone", sourceChange{added: 1, changed: 2, gone: 3}.String())
}

// TestCompletedKept pins the checks #1786's review rounds 4 and 5 make before
// a resume of a completed, unchanged upload says there is nothing to upload,
// as a resume of an unfinished one is checked (settleResume): the encryption
// the run asks for, and security.require_encryption, against the upload's
// (round 4), and its storage class and --tier-* settings (round 5). Each
// mismatch is a usage error, with the prompt's suffix after a "yes". A
// layout flag, --shard-count, isn't checked.
func TestCompletedKept(t *testing.T) {
	const key = "alias/cargoship-test-1786-r4"
	plain := &resume.UploadState{UploadID: "u-plain", StorageClass: "STANDARD", Settings: &resume.UploadSettings{}}
	keyed := &resume.UploadState{UploadID: "u-keyed", KMSKeyID: key}
	tiered := &resume.UploadState{UploadID: "u-tiered", StorageClass: "STANDARD", Settings: &resume.UploadSettings{
		Tier: &resume.TierSettings{HotDays: 30, ColdDays: 90, ArchiveDays: 180, DefaultClass: "STANDARD"}}}
	none := &config.FileSettings{}
	required := &config.FileSettings{Path: "/home/u/.cargoship.yaml", RequireEncryption: true}
	// asked is the run's flags: f, and the flags passed, with their values.
	asked := func(f encryptionFlags, passed ...string) resumeAsked {
		a := resumeAsked{encryption: f, storageClass: "STANDARD",
			tiers: tierSettings{hotDays: 30, coldDays: 90, archiveDays: 180, strategy: "youngest-file"}}
		set := map[string]bool{}
		for _, p := range passed {
			set[p] = true
			switch p {
			case "storage-class":
				a.storageClass = "GLACIER"
			case "auto-tier":
				a.autoTier = true
			case "tier-hot-days":
				a.tiers.hotDays = 7
			case "shard-count":
				a.shardCount = 99
			}
		}
		a.changed = func(flag string) bool { return set[flag] }
		return a
	}
	for _, tc := range []struct {
		name     string
		settings *config.FileSettings
		state    *resume.UploadState
		asked    resumeAsked
		answered bool
		want     string // in the error; "" for none
	}{
		{"plaintext, no flags", none, plain, asked(encryptionFlags{}), false, ""},
		{"keyed, its own key", none, keyed, asked(encryptionFlags{kmsKeyID: key, keySet: true}, "kms-key-id"), false, ""},
		{"keyed, no flags", none, keyed, asked(encryptionFlags{}), false, ""},
		{"plaintext, --kms-key-id", none, plain, asked(encryptionFlags{kmsKeyID: key, keySet: true}, "kms-key-id"), false,
			"was started without a KMS key"},
		{"keyed, another key", none, keyed, asked(encryptionFlags{kmsKeyID: "alias/other", keySet: true}, "kms-key-id"), false,
			"not --kms-key-id alias/other"},
		{"plaintext, --encrypt-manifest", none, plain,
			asked(encryptionFlags{encryptManifest: true, manifestSet: true}, "encrypt-manifest"), false,
			"was started without --encrypt-manifest"},
		{"plaintext, require_encryption", required, plain, asked(encryptionFlags{}), false, "sets security.require_encryption"},
		{"keyed, require_encryption", required, keyed, asked(encryptionFlags{}), false, ""},
		{"plaintext, --kms-key-id, after a yes", none, plain, asked(encryptionFlags{kmsKeyID: key, keySet: true}, "kms-key-id"),
			true, "Answering no to the prompt starts a new upload instead"},
		// Round 5: the storage class and the tiers, as keptOnResume checks them.
		{"STANDARD, --storage-class GLACIER", none, plain, asked(encryptionFlags{}, "storage-class"), false,
			"was started with --storage-class STANDARD, and --storage-class is GLACIER"},
		{"untiered, --auto-tier", none, plain, asked(encryptionFlags{}, "auto-tier"), false, "was started without --auto-tier"},
		{"tiered, without --auto-tier", none, tiered, asked(encryptionFlags{}), false, "was started with --auto-tier"},
		{"tiered, --auto-tier", none, tiered, asked(encryptionFlags{}, "auto-tier"), false, ""},
		{"tiered, --tier-hot-days 7", none, tiered, asked(encryptionFlags{}, "auto-tier", "tier-hot-days"), false,
			"was started with --tier-hot-days 30, and --tier-hot-days is 7"},
		{"STANDARD, --storage-class GLACIER, after a yes", none, plain, asked(encryptionFlags{}, "storage-class"), true,
			"Answering no to the prompt starts a new upload instead"},
		{"--shard-count, a layout flag", none, plain, asked(encryptionFlags{}, "shard-count"), false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := completedKept(tc.settings, tc.state, tc.asked, tc.answered)
			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrUsage), "exit 2: %v", err)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}
