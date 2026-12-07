//go:build integration

package cmd

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestUploadResume_ACompletedUploadKeepsItsEncryption pins #1786 review round
// 4, I1. Round 3 settled a resume that found its upload completed, with the
// source unchanged since, before the checks that hold a resume to the
// encryption its upload was started with: so `upload --resume --kms-key-id K`
// of a completed plaintext upload, or one under security.require_encryption,
// exited 0, "nothing to upload", and nothing said the data isn't under a key.
// Before round 3 the resume was refused for it, exit 2, and it is again, by
// the same checks (requireStartedEncryption, resumeEncryption), whether the
// state was found completed now or marked so by an earlier run. A flag that
// only shapes what a run writes, as --shard-count does, writes nothing here,
// so the run still exits 0. Round 6: create upload --resume, which now
// settles a completed upload before its other checks, as upload does, makes
// the same checks of one unchanged since.
func TestUploadResume_ACompletedUploadKeepsItsEncryption(t *testing.T) {
	const key = "alias/cargoship-test-1786-r4"
	for i, c := range []struct {
		name   string
		config string // the user config file, "" for none
		marked bool   // an earlier run found the upload completed, and marked its state
		args   func(st *resume.UploadState) []string
		usage  string // in the exit-2 refusal; "" when the run exits 0
		create bool   // run create upload --resume, not upload --resume
	}{
		{"--kms-key-id, state found completed", "", false,
			func(*resume.UploadState) []string { return []string{"--kms-key-id", key} }, "was started without a KMS key", false},
		{"--kms-key-id, state marked completed", "", true,
			func(*resume.UploadState) []string { return []string{"--kms-key-id", key} }, "was started without a KMS key", false},
		{"security.require_encryption, state found completed", "security:\n  require_encryption: true\n", false,
			func(*resume.UploadState) []string { return nil }, "sets security.require_encryption", false},
		{"security.require_encryption, state marked completed", "security:\n  require_encryption: true\n", true,
			func(*resume.UploadState) []string { return nil }, "sets security.require_encryption", false},
		{"--shard-count, which writes nothing here", "", false,
			func(st *resume.UploadState) []string {
				return []string{"--shard-count", strconv.Itoa(st.ShardCount + 1)}
			}, "", false},
		{"create upload --kms-key-id, state found completed", "", false,
			func(*resume.UploadState) []string { return []string{"--kms-key-id", key} }, "was started without a KMS key", true},
		{"create upload --kms-key-id, state marked completed", "", true,
			func(*resume.UploadState) []string { return []string{"--kms-key-id", key} }, "was started without a KMS key", true},
		{"create upload, security.require_encryption", "security:\n  require_encryption: true\n", false,
			func(*resume.UploadState) []string { return nil }, "sets security.require_encryption", true},
		{"create upload --shards, which writes nothing here", "", false,
			func(st *resume.UploadState) []string {
				return []string{"--shards", strconv.Itoa(st.ShardCount + 1)}
			}, "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("completed-encryption-1786-r4-%d", i)
			src, id := completedWithLeftState(t, e, prefix)
			if c.marked {
				out, err := e.upload(t, src, prefix, "--resume", "--direct-upload=false")
				require.NoError(t, err, out)
				require.Contains(t, out, "already completed — nothing to resume")
			}
			if c.config != "" {
				// After the upload, which require_encryption would have refused
				// without a key. The state dir moves with HOME, so the state is
				// copied there.
				st, err := resume.LoadState(id)
				require.NoError(t, err)
				encryptionConfigHome(t, c.config)
				require.NoError(t, resume.SaveState(st))
			}
			st, err := resume.LoadState(id)
			require.NoError(t, err)
			require.Equal(t, c.marked, st.IsComplete())
			if c.usage == "" {
				require.Positive(t, st.ShardCount, "a resume of it refuses another --shard-count")
			}
			before := e.keys(t, prefix)

			var out string
			if c.create {
				out, err = e.createUpload(t, append([]string{src, "--prefix", prefix, "--resume", "--upload-id", id}, c.args(st)...)...)
			} else {
				out, err = e.upload(t, src, prefix, append([]string{"--resume", "--direct-upload=false"}, c.args(st)...)...)
			}
			assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
			kept, lerr := resume.LoadState(id)
			require.NoError(t, lerr, "the state is kept")
			assert.True(t, kept.IsComplete(), "marked completed")
			if c.usage == "" {
				require.NoError(t, err, out)
				assert.Contains(t, out, "Upload "+id+" already completed — nothing to resume")
				return
			}
			require.Error(t, err, "a completed upload isn't done under encryption it wasn't stored with:\n%s", out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, c.usage)
			assert.NotContains(t, out, "nothing to resume", "it doesn't say there is nothing to upload")
		})
	}
}

// TestUploadResume_AChangedCompletedUploadTakesTheRunsFlags pins the order
// round 3 set, which the merge with #1684's settleResume keeps (#1786 review
// round 4): a resume that finds its upload completed, with the source changed
// since, is a new upload, so it takes the run's own flags. Settled after the
// checks that hold a resume to its upload's settings (settleResume), a
// --shard-count other than the upload's exited 2. Round 6, I-A: create upload
// --resume checked the upload's encryption before it settled the upload, so
// a --kms-key-id the plaintext upload was stored without exited 2; it is
// settled first now, as upload settles it, and the new upload takes the key.
//
// #1895 review round 2, I-C: create upload --resume holds a resume to the
// upload's storage class and shard count (keptOnResume, #1887), once the
// upload is settled. Held before, a GLACIER upload over 2 shards that
// completed refused the new upload's --storage-class or --shards with exit
// 2, and without them the new upload was stored in GLACIER over 2 shards.
func TestUploadResume_AChangedCompletedUploadTakesTheRunsFlags(t *testing.T) {
	glacier := func(cfg *pipeline.PipelineConfig) { cfg.S3StorageClass = "GLACIER" }
	for i, c := range []struct {
		name string
		set  func(*pipeline.PipelineConfig) // the completed upload's settings; nil for none
		// run runs the resume, and returns its output, the KMS key the new
		// upload must be stored under ("" for no check), and its error.
		run func(t *testing.T, e *uploadEmulator, src, prefix, id string, st *resume.UploadState) (string, string, error)
		// check checks the new upload's manifest, and the data objects it
		// stored; nil for none.
		check func(t *testing.T, e *uploadEmulator, m *manifest.Manifest, data []string)
	}{
		{name: "upload --resume --shard-count", run: func(t *testing.T, e *uploadEmulator, src, prefix, _ string, st *resume.UploadState) (string, string, error) {
			require.Positive(t, st.ShardCount, "a resume of it refuses another --shard-count")
			out, err := e.upload(t, src, prefix, "--resume", "--direct-upload=false", "--shard-count", strconv.Itoa(st.ShardCount+1))
			return out, "", err
		}},
		{name: "create upload --resume --kms-key-id", run: func(t *testing.T, e *uploadEmulator, src, prefix, id string, st *resume.UploadState) (string, string, error) {
			require.Empty(t, st.KMSKeyID, "a resume of it refuses a --kms-key-id")
			key := e.newKey(t)
			out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--kms-key-id", key)
			return out, key, err
		}},
		{name: "create upload --resume --storage-class", set: glacier,
			run: func(t *testing.T, e *uploadEmulator, src, prefix, id string, st *resume.UploadState) (string, string, error) {
				require.Equal(t, "GLACIER", st.StorageClass, "a resume of it refuses another --storage-class")
				out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--storage-class", "STANDARD_IA")
				return out, "", err
			},
			check: func(t *testing.T, e *uploadEmulator, _ *manifest.Manifest, data []string) {
				assert.Equal(t, []string{"STANDARD_IA"}, e.classesOf(t, data), "the new upload is stored in the run's class")
			}},
		{name: "create upload --resume --shards", set: glacier,
			run: func(t *testing.T, e *uploadEmulator, src, prefix, id string, st *resume.UploadState) (string, string, error) {
				require.Equal(t, 2, st.ShardCount, "a resume of it refuses another --shards")
				out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--shards", "4")
				return out, "", err
			},
			check: func(t *testing.T, _ *uploadEmulator, m *manifest.Manifest, _ []string) {
				assert.Equal(t, 4, m.ShardCount, "the new upload is stored over the run's shards")
			}},
		{name: "create upload --resume, neither", set: glacier,
			run: func(t *testing.T, e *uploadEmulator, src, prefix, id string, _ *resume.UploadState) (string, string, error) {
				out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
				return out, "", err
			},
			check: func(t *testing.T, e *uploadEmulator, m *manifest.Manifest, data []string) {
				assert.Equal(t, []string{"STANDARD"}, e.classesOf(t, data), "the run's class, --storage-class's default")
				assert.Equal(t, 8, m.ShardCount, "the run's shards, --shards's default")
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("completed-changed-flags-1786-r4-%d", i)
			src, id := completedWithLeftStateWith(t, e, prefix, c.set)
			st, err := resume.LoadState(id)
			require.NoError(t, err)
			newTonight(t, src)
			before := e.keys(t, prefix)

			out, key, err := c.run(t, e, src, prefix, id, st)
			require.NoError(t, err, out)
			assert.Contains(t, out, "changed since")
			other, holds := e.otherUpload(t, prefix, id, "new-tonight.dat")
			assert.True(t, holds, "new upload %s stores new-tonight.dat", other)
			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, other)
			require.NoError(t, err)
			if key != "" {
				require.NotNil(t, m.Encryption, "the new upload is stored under the run's key")
				assert.Equal(t, key, m.Encryption.DataKMSKeyID)
			}
			if c.check != nil {
				_, data := splitKeys(e.keys(t, prefix))
				data = slices.DeleteFunc(data, func(k string) bool {
					return slices.Contains(before, k) || !strings.Contains(k, "/uploads/"+other+"/")
				})
				require.NotEmpty(t, data, "the new upload stored data objects")
				c.check(t, e, m, data)
			}
		})
	}
}

// classesOf returns the storage classes the objects at keys are stored in,
// sorted, each once.
func (e *uploadEmulator) classesOf(t *testing.T, keys []string) []string {
	t.Helper()
	var classes []string
	for _, k := range keys {
		h, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err, k)
		class := string(h.StorageClass)
		if class == "" {
			class = "STANDARD" // S3 omits the header for STANDARD
		}
		if !slices.Contains(classes, class) {
			classes = append(classes, class)
		}
	}
	slices.Sort(classes)
	return classes
}

// TestResume_AChangedCompletedUploadNeedsAKeyUnderRequireEncryption pins
// #1786 review round 6: once the completed upload's source changed, the run
// is a new upload, which security.require_encryption holds to a key, as it
// holds any new upload. Without one it exits 2, and uploads nothing.
func TestResume_AChangedCompletedUploadNeedsAKeyUnderRequireEncryption(t *testing.T) {
	for i, c := range []struct {
		name string
		run  func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
	}{
		{"upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
			return e.upload(t, src, prefix, "--resume", "--direct-upload=false")
		}},
		{"create upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
			return e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("completed-changed-require-1786-r6-%d", i)
			src, id := completedWithLeftState(t, e, prefix)
			// After the upload, which require_encryption would have refused
			// without a key. The state dir moves with HOME, so the state is
			// copied there.
			st, err := resume.LoadState(id)
			require.NoError(t, err)
			encryptionConfigHome(t, "security:\n  require_encryption: true\n")
			require.NoError(t, resume.SaveState(st))
			newTonight(t, src)
			before := e.keys(t, prefix)

			out, err := c.run(t, e, src, prefix, id)
			require.Error(t, err, "a new upload under security.require_encryption needs a key:\n%s", out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, "needs a KMS key")
			assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
		})
	}
}

// TestUploadResume_ACompletedUploadKeepsItsClassAndTiers pins #1786 review
// round 5. A resume of an unfinished upload refuses a --storage-class or
// --tier-* setting other than the upload's, and --auto-tier turned on or off
// (keptOnResume), but round 4 checked only the encryption before it said a
// completed, unchanged upload had nothing to upload. So `upload --resume
// --storage-class GLACIER` of a completed STANDARD upload exited 0, and
// nothing said its data isn't in GLACIER. Each now exits 2, as the resume of
// an unfinished upload does, with the state kept, marked completed. Round 6:
// whether the state is found completed now or was marked so by an earlier
// run, which upload settles on its own path.
func TestUploadResume_ACompletedUploadKeepsItsClassAndTiers(t *testing.T) {
	tiered := func(cfg *pipeline.PipelineConfig) {
		cfg.TierSelector = &pipeline.StorageTierSelector{Enabled: true, DefaultClass: "STANDARD",
			HotDays: 30, ColdDays: 90, ArchiveDays: 180, FallbackToMtime: true}
	}
	for i, c := range []struct {
		name  string
		set   func(*pipeline.PipelineConfig) // the upload's settings; nil for none
		args  []string
		usage string // in the exit-2 refusal; "" when the run exits 0
	}{
		{"--storage-class GLACIER on a STANDARD upload", nil, []string{"--storage-class", "GLACIER"},
			"was started with --storage-class STANDARD, and --storage-class is GLACIER"},
		{"--auto-tier on an upload started without it", nil, []string{"--auto-tier"}, "was started without --auto-tier"},
		{"no --auto-tier on an --auto-tier upload", tiered, nil, "was started with --auto-tier"},
		{"--tier-hot-days 7 on an --auto-tier upload of 30", tiered, []string{"--auto-tier", "--tier-hot-days", "7"},
			"was started with --tier-hot-days 30, and --tier-hot-days is 7"},
		{"--auto-tier on an --auto-tier upload", tiered, []string{"--auto-tier"}, ""},
		{"its own --storage-class", nil, []string{"--storage-class", "STANDARD"}, ""},
	} {
		for _, marked := range []bool{false, true} {
			name := c.name + ", state found completed"
			if marked {
				name = c.name + ", state marked completed"
			}
			t.Run(name, func(t *testing.T) {
				e := newUploadEmulator(t)
				prefix := fmt.Sprintf("completed-class-1786-r5-%d-%t", i, marked)
				src, id := completedWithLeftStateWith(t, e, prefix, c.set)
				if marked {
					require.NoError(t, resume.MarkCompleted(id), "as an earlier run that found it completed marks it")
				}
				classResumeOfCompleted(t, e, src, prefix, id, c.set != nil, marked, c.args, c.usage)
			})
		}
	}
}

// classResumeOfCompleted runs `upload --resume` with args on the completed
// upload id, whose state is marked completed when marked and records
// --auto-tier when tiered, and checks it exits 2 with usage in the refusal,
// or, for usage "", 0 with nothing to upload.
func classResumeOfCompleted(t *testing.T, e *uploadEmulator, src, prefix, id string, tiered, marked bool, args []string, usage string) {
	t.Helper()
	classResumeOfCompletedBy(t, e, src, prefix, id, tiered, marked, false, args, usage)
}

// classResumeOfCompletedBy is classResumeOfCompleted, by `create upload
// --resume --upload-id id` when create (#1786 review round 7).
func classResumeOfCompletedBy(t *testing.T, e *uploadEmulator, src, prefix, id string, tiered, marked, create bool,
	args []string, usage string) {
	t.Helper()
	st, err := resume.LoadState(id)
	require.NoError(t, err)
	require.Equal(t, marked, st.IsComplete())
	require.Equal(t, "STANDARD", st.StorageClass)
	require.NotNil(t, st.Settings)
	require.Equal(t, tiered, st.Settings.Tier != nil, "the state records the upload's --auto-tier")
	before := e.keys(t, prefix)

	var out string
	if create {
		out, err = e.createUpload(t, append([]string{src, "--prefix", prefix, "--resume", "--upload-id", id}, args...)...)
	} else {
		out, err = e.upload(t, src, prefix, append([]string{"--resume", "--direct-upload=false"}, args...)...)
	}
	assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded")
	kept, lerr := resume.LoadState(id)
	require.NoError(t, lerr, "the state is kept")
	assert.True(t, kept.IsComplete(), "marked completed")
	if usage == "" {
		require.NoError(t, err, out)
		assert.Contains(t, out, "Upload "+id+" already completed — nothing to resume")
		return
	}
	require.Error(t, err, "a completed upload isn't done in a class or tiers it wasn't stored in:\n%s", out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, usage)
	assert.NotContains(t, out, "nothing to resume", "it doesn't say there is nothing to upload")
}
