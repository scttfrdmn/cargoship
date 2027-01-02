//go:build integration

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// plainDataset2697 syncs a.txt, then b.txt too, under prefix with no KMS key,
// so none of the data is under one, and returns the two versions, oldest
// first.
func (e *uploadEmulator) plainDataset2697(t *testing.T, prefix string) (v1, v2 *manifest.Manifest) {
	t.Helper()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2697 a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.txt", "cargoship-test 2697 b\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	return ms[0], ms[1]
}

// storeAgain2697 stores upload id's manifest under prefix again, as anyone
// who may PutObject can: body, or its bytes as they are when body is nil,
// under KMS key key, or with SSE-S3 when key is "".
func (e *uploadEmulator) storeAgain2697(t *testing.T, prefix, id string, body []byte, key string) {
	t.Helper()
	at := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
	if body == nil {
		body = e.objectBody(t, at)
	}
	in := &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(at), Body: bytes.NewReader(body),
		ServerSideEncryption: types.ServerSideEncryptionAes256}
	if key != "" {
		in.ServerSideEncryption, in.SSEKMSKeyId = types.ServerSideEncryptionAwsKms, aws.String(key)
	}
	_, err := e.s3.PutObject(context.Background(), in)
	require.NoError(t, err)
}

// claimingKey2697 returns m's manifest as one that records key for its data,
// which its data, outside KMS, isn't under. Stored outside that key, a read
// refuses it, and --trust-plaintext-manifest lets it through.
func claimingKey2697(t *testing.T, m *manifest.Manifest, key string) []byte {
	t.Helper()
	c := *m
	c.Encryption = &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key}
	body, err := c.ToJSONCompressed()
	require.NoError(t, err)
	return body
}

// configKey2697 has the config file that commands read from here on set
// storage.kms_key_id to key.
func configKey2697(t *testing.T, key string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile(filepath.Join(home, ".cargoship.yaml"),
		[]byte(floored("storage:\n  kms_key_id: "+key+"\n")), 0o600))
}

// TestPrune_RefusesACompactionUnderAKeyOnlyItsManifestsWriterVouchesFor pins
// #2697 and its review. With none of the chain's data under a KMS key,
// prune stored the compaction as the version's manifest object is stored,
// under its KMS key when it has one. Whoever stored that manifest chose that
// key: anyone with PutObject could store it under a key of their own the
// operator may use, and prune stored the dataset's one manifest of the
// versions it deleted under it, and its backup too, with the operator's
// credentials. Once the key's owner revoked the grant, neither could be
// read. Prune now refuses that, exit 1, before it stores anything, in a dry
// run too, unless the key is one the operator vouches for: the one
// --kms-key-id names, by default storage.kms_key_id, or the bucket's default
// encryption's. Then it stores the compaction under it, as v0.54.0 did.
func TestPrune_RefusesACompactionUnderAKeyOnlyItsManifestsWriterVouchesFor(t *testing.T) {
	for i, tc := range []struct {
		name string
		// vouch has the operator vouch for key, the key the head's manifest
		// is stored under, and returns prune's args; nil vouches for none.
		vouch func(t *testing.T, e *uploadEmulator, key string) []string
	}{
		{name: "a key only its writer vouches for"},
		{name: "the key --kms-key-id names", vouch: func(_ *testing.T, _ *uploadEmulator, key string) []string {
			return []string{"--kms-key-id", key}
		}},
		{name: "the key --kms-key-id names by an alias", vouch: func(t *testing.T, e *uploadEmulator, key string) []string {
			alias := "alias/cargoship-test-2697"
			_, err := e.kms.CreateAlias(context.Background(), &kms.CreateAliasInput{AliasName: aws.String(alias),
				TargetKeyId: aws.String(key)})
			require.NoError(t, err)
			return []string{"--kms-key-id", alias}
		}},
		{name: "storage.kms_key_id", vouch: func(t *testing.T, _ *uploadEmulator, key string) []string {
			configKey2697(t, key)
			return nil
		}},
		// Round 2, 3: an operator allowed kms:GenerateDataKey and
		// kms:Decrypt on the key, as a store under it takes, and no
		// kms:DescribeKey, was refused for the key its config file names by
		// an alias, which v0.54.0 stored under.
		{name: "storage.kms_key_id by an alias, with kms:DescribeKey denied",
			vouch: func(t *testing.T, e *uploadEmulator, key string) []string {
				alias := fmt.Sprintf("alias/cargoship-test-2697-nodescribe-%d", time.Now().UnixNano())
				_, err := e.kms.CreateAlias(context.Background(), &kms.CreateAliasInput{AliasName: aws.String(alias),
					TargetKeyId: aws.String(key)})
				require.NoError(t, err)
				raceProxy(t, &raceStep{every: true,
					match: func(r *http.Request) bool { return r.Header.Get("X-Amz-Target") == "TrentService.DescribeKey" },
					serve: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
						w.Header().Set("Content-Type", "application/x-amz-json-1.1")
						w.WriteHeader(http.StatusBadRequest)
						_, _ = fmt.Fprint(w, `{"__type":"AccessDeniedException","message":"cargoship-test 2697: not `+
							`authorized to perform kms:DescribeKey"}`)
					}})
				configKey2697(t, alias)
				return nil
			}},
		{name: "the bucket's default key", vouch: func(t *testing.T, e *uploadEmulator, key string) []string {
			_, err := e.s3.PutBucketEncryption(context.Background(), &s3.PutBucketEncryptionInput{Bucket: aws.String(e.bucket),
				ServerSideEncryptionConfiguration: &types.ServerSideEncryptionConfiguration{Rules: []types.ServerSideEncryptionRule{{
					ApplyServerSideEncryptionByDefault: &types.ServerSideEncryptionByDefault{
						SSEAlgorithm: types.ServerSideEncryptionAwsKms, KMSMasterKeyID: aws.String(key)}}}}})
			require.NoError(t, err)
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t) // KMS: skips without the emulator
			prefix := "compaction-writer-key-2697-" + string(rune('a'+i))
			_, head := e.plainDataset2697(t, prefix)
			writers := e.newKey(t)
			e.storeAgain2697(t, prefix, head.UploadID, nil, writers)
			require.Equal(t, writers, e.manifestSSEKey(t, prefix, head.UploadID), "the manifest is under the writer's key")

			if tc.vouch == nil {
				before := e.keys(t, prefix)
				for _, dry := range []bool{true, false} {
					var args []string
					if dry {
						args = []string{"--dry-run"}
					}
					out, err := e.prune2614(t, prefix, head.DatasetID, args...)
					t.Log(out)
					require.Error(t, err, "dry run %v:\n%s", dry, out)
					assert.Equal(t, ExitError, ExitCode(err), "dry run %v", dry)
					assert.ErrorContains(t, err, "so nothing was changed", "dry run %v", dry)
					assert.ErrorContains(t, err, "under KMS key "+writers, "dry run %v: it names the key", dry)
					assert.ErrorContains(t, err, "--kms-key-id "+writers, "dry run %v: and the flag that takes it", dry)
					assert.ErrorContains(t, err, "the bucket's default encryption is", "dry run %v", dry)
					assert.NotContains(t, out, "Compacted upload", "dry run %v", dry)
				}
				assert.Equal(t, before, e.keys(t, prefix), "nothing is stored, and nothing deleted")
				assert.Equal(t, writers, e.manifestSSEKey(t, prefix, head.UploadID))
				return
			}

			out, err := e.prune2614(t, prefix, head.DatasetID, tc.vouch(t, e, writers)...)
			t.Log(out)
			require.NoError(t, err, out)
			require.Contains(t, out, "Compacted upload")
			assert.Equal(t, writers, e.manifestSSEKey(t, prefix, head.UploadID),
				"stored under the key the operator vouches for, as v0.54.0 stored it")
			e.restoresAll2697(t, prefix, head.UploadID, map[string]string{
				"a.txt": "cargoship-test 2697 a\n", "b.txt": "cargoship-test 2697 b\n"})
		})
	}
}

// restoresAll2697 restores upload id under prefix with --all, and checks
// every file of want, and that verify --deep passes.
func (e *uploadEmulator) restoresAll2697(t *testing.T, prefix, id string, want map[string]string) {
	t.Helper()
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), url, dest, "--region", testRegion, "--all")
	require.NoError(t, err, "restore --all of the compacted version:\n%s", out)
	for name, body := range want {
		got, err := os.ReadFile(findRestored(t, dest, path.Base(name)))
		require.NoError(t, err, name)
		assert.Equal(t, body, string(got), name)
	}
	out, err = runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--deep")
	require.NoError(t, err, "verify --deep of the compacted version:\n%s", out)
}

// policyProxy2697 fronts the emulator with a bucket policy that denies a
// PutObject or CopyObject that doesn't ask for SSE-KMS, as one that requires
// it does, and returns the number of writes it denied.
func policyProxy2697(t *testing.T) *atomic.Int32 {
	t.Helper()
	var denied atomic.Int32
	raceProxy(t, &raceStep{every: true,
		match: func(r *http.Request) bool {
			return r.Method == http.MethodPut && !r.URL.Query().Has("uploadId") && !r.URL.Query().Has("tagging") &&
				r.Header.Get("X-Amz-Server-Side-Encryption") != string(types.ServerSideEncryptionAwsKms)
		},
		serve: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
			denied.Add(1)
			refused(w)
		}})
	return &denied
}

// TestPrune_UnderABucketPolicyThatRequiresKMS pins the #2697 review, 2: the
// first fix stored such a compaction with SSE-S3, which a bucket policy that
// denies every write not under SSE-KMS refuses, and v0.54.0 never asked for.
// A dataset under its own key compacts as before under such a policy, and a
// manifest under a key only its writer vouches for is refused before
// anything is written, so no write is denied either.
func TestPrune_UnderABucketPolicyThatRequiresKMS(t *testing.T) {
	t.Run("a dataset under its own key", func(t *testing.T) {
		e := newUploadEmulator(t) // KMS: skips without the emulator
		const prefix = "compaction-policy-own-2697"
		key := e.newKey(t)
		_, head := e.keyedDataset2614(t, prefix, key)
		denied := policyProxy2697(t)
		out, err := e.prune2614(t, prefix, head.DatasetID)
		t.Log(out)
		require.NoError(t, err, out)
		require.Contains(t, out, "Compacted upload")
		assert.Zero(t, denied.Load(), "every write asked for SSE-KMS")
		assert.Equal(t, key, e.manifestSSEKey(t, prefix, head.UploadID))
	})
	t.Run("a manifest under a key only its writer vouches for", func(t *testing.T) {
		e := newUploadEmulator(t) // KMS: skips without the emulator
		const prefix = "compaction-policy-writer-2697"
		_, head := e.plainDataset2697(t, prefix)
		writers := e.newKey(t)
		e.storeAgain2697(t, prefix, head.UploadID, nil, writers)
		before := e.keys(t, prefix)
		denied := policyProxy2697(t)
		out, err := e.prune2614(t, prefix, head.DatasetID)
		t.Log(out)
		require.Error(t, err, out)
		assert.ErrorContains(t, err, "under KMS key "+writers)
		assert.ErrorContains(t, err, "so nothing was changed")
		assert.Zero(t, denied.Load(), "refused before any write, none of which the policy denies")
		assert.Equal(t, before, e.keys(t, prefix))
	})
}

// TestPrune_ATrustedManifestUnderAWritersKey pins the #2697 review, 3 and 4.
// With --trust-plaintext-manifest, prune stores the compaction as the
// manifest the flag let through is stored, and its backup as the version's
// own manifest is: under a key only whoever stored that manifest vouches
// for, when that is the key it is under. Each is refused now, exit 1,
// before anything is stored, in a dry run too, unless the operator vouches
// for the key.
func TestPrune_ATrustedManifestUnderAWritersKey(t *testing.T) {
	for i, tc := range []struct {
		name string
		// plant stores the chain's manifests again; it returns the key
		// the refusal names.
		plant func(t *testing.T, e *uploadEmulator, prefix string) string
		// vouched passes --kms-key-id the key plant returned.
		vouched bool
		// flagged is set when a read refuses the chain without the flag.
		// Over data outside KMS, a manifest under any key is no downgrade, so
		// the flag lets nothing through, and prune refuses it as without it.
		flagged bool
	}{
		{name: "the head, recording another key, over data outside KMS",
			plant: func(t *testing.T, e *uploadEmulator, prefix string) string {
				_, head := e.plainDataset2697(t, prefix)
				writers := e.newKey(t)
				e.storeAgain2697(t, prefix, head.UploadID, claimingKey2697(t, head, e.newKey(t)), writers)
				return writers
			}},
		{name: "the head, recording another key, over data outside KMS, the key --kms-key-id names",
			plant: func(t *testing.T, e *uploadEmulator, prefix string) string {
				_, head := e.plainDataset2697(t, prefix)
				writers := e.newKey(t)
				e.storeAgain2697(t, prefix, head.UploadID, claimingKey2697(t, head, e.newKey(t)), writers)
				return writers
			}, vouched: true},
		{name: "the head, over data under another key",
			plant: func(t *testing.T, e *uploadEmulator, prefix string) string {
				_, head := e.keyedDataset2614(t, prefix, e.newKey(t))
				writers := e.newKey(t)
				e.storeAgain2697(t, prefix, head.UploadID, nil, writers)
				return writers
			}, flagged: true},
		{name: "the head, over data under another key, the key --kms-key-id names",
			plant: func(t *testing.T, e *uploadEmulator, prefix string) string {
				_, head := e.keyedDataset2614(t, prefix, e.newKey(t))
				writers := e.newKey(t)
				e.storeAgain2697(t, prefix, head.UploadID, nil, writers)
				return writers
			}, flagged: true, vouched: true},
		// Of 4: the flag lets the version before the head through, whose
		// manifest the compaction is stored as, with SSE-S3; the backup is
		// stored as the head's.
		{name: "the head the backup is stored as, the flag letting the version before it through",
			plant: func(t *testing.T, e *uploadEmulator, prefix string) string {
				v1, head := e.plainDataset2697(t, prefix)
				e.storeAgain2697(t, prefix, v1.UploadID, claimingKey2697(t, v1, e.newKey(t)), "")
				writers := e.newKey(t)
				e.storeAgain2697(t, prefix, head.UploadID, nil, writers)
				return writers
			}, flagged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t) // KMS: skips without the emulator
			prefix := "compaction-trusted-writer-2697-" + string(rune('a'+i))
			writers := tc.plant(t, e, prefix)
			ms := e.manifestsUnder(t, prefix)
			require.Len(t, ms, 2)
			slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
			head := ms[1]

			if tc.flagged {
				out, err := e.prune2614(t, prefix, head.DatasetID, "--dry-run")
				require.Error(t, err, "without the flag a read refuses the chain:\n%s", out)
				assert.NotContains(t, err.Error(), "under KMS key "+writers)
			}

			if tc.vouched {
				out, err := e.prune2614(t, prefix, head.DatasetID, "--trust-plaintext-manifest", "--kms-key-id", writers)
				t.Log(out)
				require.NoError(t, err, out)
				require.Contains(t, out, "Compacted upload")
				assert.Equal(t, writers, e.manifestSSEKey(t, prefix, head.UploadID),
					"stored as the manifest the flag let through, under the key the operator vouches for")
				return
			}
			before := e.keys(t, prefix)
			for _, dry := range []bool{true, false} {
				args := []string{"--trust-plaintext-manifest"}
				if dry {
					args = append(args, "--dry-run")
				}
				out, err := e.prune2614(t, prefix, head.DatasetID, args...)
				t.Log(out)
				require.Error(t, err, "dry run %v:\n%s", dry, out)
				assert.Equal(t, ExitError, ExitCode(err), "dry run %v", dry)
				assert.ErrorContains(t, err, "so nothing was changed", "dry run %v", dry)
				assert.ErrorContains(t, err, "under KMS key "+writers, "dry run %v", dry)
				assert.ErrorContains(t, err, "--kms-key-id "+writers, "dry run %v", dry)
			}
			after := e.keys(t, prefix)
			assert.Equal(t, before, after, "nothing is stored, and nothing deleted")
			assert.False(t, slices.ContainsFunc(after, func(k string) bool {
				return strings.HasSuffix(k, preCompactBackupSuffix)
			}), "no backup under the writer's key, which an undo would need: %v", after)
			assert.Equal(t, writers, e.manifestSSEKey(t, prefix, head.UploadID))
		})
	}
}

// TestPrune_RefusesACompactionThatNamesNoDataUnderAWritersKey pins the
// #2697 review, round 2, 1. Prune checked the key of the manifest a
// compaction is stored as only where it found the data the compaction names
// outside KMS. A compaction that names no data, or names only data that
// isn't there, was stored under that manifest's key as before, unchecked:
// a head planted under a key of the planter's that tombstones every file
// had the dataset's one manifest of the versions prune deleted stored under
// that key. Now prune refuses it, exit 1, in a dry run too, unless the
// operator vouches for the key, and then stores it under the key, as v0.54.0
// did.
func TestPrune_RefusesACompactionThatNamesNoDataUnderAWritersKey(t *testing.T) {
	for i, tc := range []struct {
		name string
		// plant stores a head under key over the dataset under prefix and
		// returns its manifest.
		plant func(t *testing.T, e *uploadEmulator, prefix, key string) *manifest.Manifest
		// vouched passes --kms-key-id key.
		vouched bool
	}{
		{name: "a head that tombstones every file", plant: tombstonesEveryFile2697},
		{name: "a head that tombstones every file, the key --kms-key-id names", plant: tombstonesEveryFile2697,
			vouched: true},
		{name: "a head that names only data that isn't there",
			plant: func(t *testing.T, e *uploadEmulator, prefix, key string) *manifest.Manifest {
				v1, head := e.plainDataset2697(t, prefix)
				for _, m := range []*manifest.Manifest{v1, head} {
					for _, k := range namedDataKeys2614(m, prefix) {
						_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
							Key: aws.String(k)})
						require.NoError(t, err)
					}
				}
				e.storeAgain2697(t, prefix, head.UploadID, nil, key)
				return head
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t) // KMS: skips without the emulator
			prefix := "compaction-no-data-2697-" + string(rune('a'+i))
			writers := e.newKey(t)
			head := tc.plant(t, e, prefix, writers)
			require.Equal(t, writers, e.manifestSSEKey(t, prefix, head.UploadID), "the head is under the writer's key")

			if tc.vouched {
				out, err := e.prune2614(t, prefix, head.DatasetID, "--kms-key-id", writers)
				t.Log(out)
				require.NoError(t, err, out)
				require.Contains(t, out, "Compacted upload")
				assert.Equal(t, writers, e.manifestSSEKey(t, prefix, head.UploadID),
					"stored under the key the operator vouches for, as v0.54.0 stored it")
				return
			}
			before := e.keys(t, prefix)
			for _, dry := range []bool{true, false} {
				var args []string
				if dry {
					args = []string{"--dry-run"}
				}
				out, err := e.prune2614(t, prefix, head.DatasetID, args...)
				t.Log(out)
				require.Error(t, err, "dry run %v:\n%s", dry, out)
				assert.Equal(t, ExitError, ExitCode(err), "dry run %v", dry)
				assert.ErrorContains(t, err, "so nothing was changed", "dry run %v", dry)
				assert.ErrorContains(t, err, "under KMS key "+writers, "dry run %v: it names the key", dry)
				assert.ErrorContains(t, err, "--kms-key-id "+writers, "dry run %v: and the flag that takes it", dry)
			}
			assert.Equal(t, before, e.keys(t, prefix), "nothing is stored, and nothing deleted")
			assert.Equal(t, writers, e.manifestSSEKey(t, prefix, head.UploadID))
		})
	}
}

// tombstonesEveryFile2697 plants, over a dataset under prefix with none of
// its data under a KMS key (plainDataset2697), a head that builds on it and
// tombstones a.txt and b.txt, stored under key, and returns its manifest.
func tombstonesEveryFile2697(t *testing.T, e *uploadEmulator, prefix, key string) *manifest.Manifest {
	t.Helper()
	v1, head := e.plainDataset2697(t, prefix)
	planted := e.plantTombstones2614(t, prefix, v1, head, "a.txt")
	planted.DeletedPaths = append(planted.DeletedPaths, pathOf(t, head, "b.txt"))
	body, err := planted.ToJSONCompressed()
	require.NoError(t, err)
	e.storeAgain2697(t, prefix, planted.UploadID, body, key)
	return planted
}

// TestPrune_AFailedHEADOfTheDataIsNoPassForTheBackupsKey pins the #2697
// review, round 2, 2. With --trust-plaintext-manifest letting through the
// version before the head, whose manifest is outside KMS, the compaction is
// stored as that manifest is, and its backup as the head's, under a
// writer's key. Prune checks that key against what the compaction's data
// shows. A HEAD of that data that failed (throttled, a 5xx) was taken to
// show nothing, so the check was skipped and the backup stored under the
// writer's key. Now prune refuses, exit 1, before it stores anything.
func TestPrune_AFailedHEADOfTheDataIsNoPassForTheBackupsKey(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	const prefix = "compaction-trusted-head-fails-2697"
	v1, head := e.plainDataset2697(t, prefix)
	e.storeAgain2697(t, prefix, v1.UploadID, claimingKey2697(t, v1, e.newKey(t)), "")
	writers := e.newKey(t)
	e.storeAgain2697(t, prefix, head.UploadID, nil, writers)

	// Each data object answers its first HEAD, a check of the chain's, and
	// fails every one after with 503, the SDK's retries too.
	var mu sync.Mutex
	headed := map[string]int{}
	var backups atomic.Int32
	raceProxy(t,
		&raceStep{every: true,
			match: func(r *http.Request) bool {
				return r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, preCompactBackupSuffix)
			},
			run: func(*http.Request) { backups.Add(1) }},
		&raceStep{every: true, status: http.StatusServiceUnavailable,
			match: func(r *http.Request) bool {
				if r.Method != http.MethodHead || !strings.Contains(r.URL.Path, "/files/") {
					return false
				}
				mu.Lock()
				defer mu.Unlock()
				headed[r.URL.Path]++
				return headed[r.URL.Path] > 1
			}})
	before := e.keys(t, prefix)
	out, err := e.prune2614(t, prefix, head.DatasetID, "--trust-plaintext-manifest")
	t.Log(out)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.ErrorContains(t, err, "so nothing was changed")
	assert.ErrorContains(t, err, "StatusCode: 503", "the HEAD's failure is said, not a 503 in an ID (#3190)")
	assert.Zero(t, backups.Load(), "no backup is stored under the writer's key")
	assert.Equal(t, before, e.keys(t, prefix), "nothing is stored, and nothing deleted")
	assert.Equal(t, writers, e.manifestSSEKey(t, prefix, head.UploadID))
}

// TestPrune_DataStoredOverIsNoPassForTheBackupsKey pins the #2697 review,
// round 3, 1. With --trust-plaintext-manifest letting through the version
// before the head, whose manifest is outside KMS and whose data was stored
// over under a writer's key, the backup is stored as the head's manifest is,
// under that key. Data stored over since its manifest shows no key
// (keyUnshown), and prune took that for no data seen:
// it skipped the check of the backup's key, and stored the backup under the
// writer's key. Now prune refuses it, exit 1, in a dry run too, unless the
// operator vouches for the key.
func TestPrune_DataStoredOverIsNoPassForTheBackupsKey(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	const prefix = "compaction-trusted-stored-over-2697"
	v1, head := e.plainDataset2697(t, prefix)
	writers := e.newKey(t)
	e.storeAgain2697(t, prefix, head.UploadID, nil, writers)
	// v1's a.txt, stored over under the writer's key after every manifest,
	// in a later second than each, as S3 dates objects: a read refuses v1,
	// whose manifest records no key, for it, and the flag lets v1 through.
	// The head's manifest is the last stored; the wait is by S3's clock
	// (#2604), not this machine's.
	keys := namedDataKeys2614(v1, prefix)
	require.NotEmpty(t, keys)
	inALaterSecond2081(t, e, manifest.UploadKey(prefix, head.UploadID, manifest.ManifestFileNameGZ))
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(keys[0]), Body: bytes.NewReader(e.objectBody(t, keys[0])),
		ServerSideEncryption: types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(writers)})
	require.NoError(t, err)

	var backups atomic.Int32
	raceProxy(t, &raceStep{every: true,
		match: func(r *http.Request) bool {
			return r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, preCompactBackupSuffix)
		},
		run: func(*http.Request) { backups.Add(1) }})
	before := e.keys(t, prefix)
	for _, dry := range []bool{true, false} {
		args := []string{"--trust-plaintext-manifest"}
		if dry {
			args = append(args, "--dry-run")
		}
		out, err := e.prune2614(t, prefix, head.DatasetID, args...)
		t.Log(out)
		require.Error(t, err, "dry run %v:\n%s", dry, out)
		assert.Equal(t, ExitError, ExitCode(err), "dry run %v", dry)
		assert.ErrorContains(t, err, "so nothing was changed", "dry run %v", dry)
		assert.ErrorContains(t, err, "under KMS key "+writers, "dry run %v", dry)
		assert.ErrorContains(t, err, "--kms-key-id "+writers, "dry run %v", dry)
	}
	assert.Zero(t, backups.Load(), "no backup is stored under the writer's key")
	assert.Equal(t, before, e.keys(t, prefix), "nothing is stored, and nothing deleted")
	assert.Equal(t, writers, e.manifestSSEKey(t, prefix, head.UploadID))

	// The operator who vouches for the key prunes, as before the fix.
	out, err := e.prune2614(t, prefix, head.DatasetID, "--trust-plaintext-manifest", "--kms-key-id", writers)
	t.Log(out)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload")
	assert.NotZero(t, backups.Load(), "the backup, under the key the operator vouches for")
}

// TestPrune_ATrustedRunHEADsTheVersionsManifestNoMoreThanBefore pins the
// #2697 review, round 3, 2. With --trust-plaintext-manifest letting
// through the version before the head, whose manifest is outside KMS, the
// backup check HEADed the head's manifest again, on every trusted run, a
// dry run too: a request the plan didn't make before, which a role denied
// it, or a throttle, failed with "read how ... is stored". Prune reads how
// that manifest is stored from the HEAD that finds it to back up
// (compactionSource), as before. A dry run HEADs it once, and every HEAD of
// it after that one is denied here.
func TestPrune_ATrustedRunHEADsTheVersionsManifestNoMoreThanBefore(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	const prefix = "compaction-trusted-one-head-2697"
	v1, head := e.plainDataset2697(t, prefix)
	e.storeAgain2697(t, prefix, v1.UploadID, claimingKey2697(t, v1, e.newKey(t)), "")
	at := manifest.UploadKey(prefix, head.UploadID, manifest.ManifestFileNameGZ)

	var heads atomic.Int32
	raceProxy(t, &raceStep{every: true, status: http.StatusForbidden,
		match: func(r *http.Request) bool {
			return r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, "/"+at) && heads.Add(1) > 1
		}})
	out, err := e.prune2614(t, prefix, head.DatasetID, "--trust-plaintext-manifest", "--dry-run")
	t.Log(out)
	require.NoError(t, err, "a HEAD of the head's manifest the plan didn't make before failed the run:\n%s", out)
	assert.Equal(t, int32(1), heads.Load(), "the dry run HEADs the head's manifest once, to find it to back up")
}

// TestPrune_VouchesForEveryKeyTheOperatorNames pins the #2697 review, round
// 3, 3. --kms-key-id took one key, and replaced storage.kms_key_id. A run
// that compacts two kept versions, each over data outside KMS, whose
// manifests are under two keys of the operator's, the config file's and
// another, was refused for the config's key once the flag named the other,
// as the refusal for that one advised. The flag now takes more than one
// key, repeated or comma-separated, and adds to the config file's.
func TestPrune_VouchesForEveryKeyTheOperatorNames(t *testing.T) {
	for i, tc := range []struct {
		name string
		// vouch names the keys the run vouches for: k1 is the key the head's
		// manifest is under, k2 the fork's.
		vouch func(t *testing.T, k1, k2 string) []string
		// refuses is set when the run vouches for k2 alone, and is refused
		// for k1.
		refuses bool
	}{
		{name: "storage.kms_key_id and --kms-key-id", vouch: func(t *testing.T, k1, k2 string) []string {
			configKey2697(t, k1)
			return []string{"--kms-key-id", k2}
		}},
		{name: "--kms-key-id twice", vouch: func(_ *testing.T, k1, k2 string) []string {
			return []string{"--kms-key-id", k2, "--kms-key-id", k1}
		}},
		{name: "--kms-key-id, comma-separated", vouch: func(_ *testing.T, k1, k2 string) []string {
			return []string{"--kms-key-id", k2 + "," + k1}
		}},
		{name: "--kms-key-id naming one of the keys", vouch: func(_ *testing.T, _, k2 string) []string {
			return []string{"--kms-key-id", k2}
		}, refuses: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t) // KMS: skips without the emulator
			prefix := "compaction-two-keys-2697-" + string(rune('a'+i))
			v1, head := e.plainDataset2697(t, prefix)
			// A fork of the head off v1, as a writer racing it stores one: with
			// --keep-last 2 both are kept, and each is compacted (#1019).
			fork := *head
			fork.UploadID = fmt.Sprintf("20991231-%016d", 26970+i)
			fork.CreatedAt = head.CreatedAt.Add(time.Hour)
			fork.VersionOrdinal = head.VersionOrdinal + 1
			require.Equal(t, v1.UploadID, fork.PreviousManifestID)
			body, err := fork.ToJSONCompressed()
			require.NoError(t, err)
			k1, k2 := e.newKey(t), e.newKey(t)
			e.storeAgain2697(t, prefix, head.UploadID, nil, k1)
			e.storeAgain2697(t, prefix, fork.UploadID, body, k2)
			args := append([]string{"--keep-last", "2"}, tc.vouch(t, k1, k2)...)

			if tc.refuses {
				before := e.keys(t, prefix)
				for _, dry := range []bool{true, false} {
					run := args
					if dry {
						run = append(slices.Clone(args), "--dry-run")
					}
					out, err := e.prune2614(t, prefix, head.DatasetID, run...)
					t.Log(out)
					require.Error(t, err, "dry run %v:\n%s", dry, out)
					assert.Equal(t, ExitError, ExitCode(err), "dry run %v", dry)
					assert.ErrorContains(t, err, "under KMS key "+k1, "dry run %v", dry)
					assert.ErrorContains(t, err, "--kms-key-id "+k1, "dry run %v", dry)
				}
				assert.Equal(t, before, e.keys(t, prefix), "nothing is stored, and nothing deleted")
				return
			}
			out, err := e.prune2614(t, prefix, head.DatasetID, append(slices.Clone(args), "--dry-run")...)
			t.Log(out)
			require.NoError(t, err, "dry run:\n%s", out)
			out, err = e.prune2614(t, prefix, head.DatasetID, args...)
			t.Log(out)
			require.NoError(t, err, out)
			assert.Equal(t, 2, strings.Count(out, "Compacted upload"), "each kept version is compacted:\n%s", out)
			assert.Equal(t, k1, e.manifestSSEKey(t, prefix, head.UploadID), "under the key the operator vouches for")
			assert.Equal(t, k2, e.manifestSSEKey(t, prefix, fork.UploadID), "under the key the operator vouches for")
			assert.Equal(t, []string{head.UploadID, fork.UploadID}, versionsUnder(t, e, prefix), "v1 is pruned")
		})
	}
}

// TestPrune_RefusesTheBackupOfAHeadUnderAWritersKeyOverKeyedData pins the
// #2697 review, round 4, 1. Without a trust flag, prune checked the key of
// the version's manifest only where none of the data the compaction names
// is under a KMS key. A head with no data of its own, stored under the
// planter's key over data under the dataset's key, had its compaction
// stored under the dataset's key, as its data is, and its backup, and the
// backup's checked copy, under the planter's: an undo stored back a
// manifest only that key's owner let anyone read. Now prune refuses, exit
// 1, in a dry run too, with no backup stored, unless the operator vouches
// for that key.
func TestPrune_RefusesTheBackupOfAHeadUnderAWritersKeyOverKeyedData(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	const prefix = "compaction-backup-writer-key-2697"
	key := e.newKey(t)
	v1, v2 := e.keyedDataset2614(t, prefix, key)
	head := e.plantTombstones2614(t, prefix, v1, v2, "a.txt")
	writers := e.newKey(t)
	e.storeAgain2697(t, prefix, head.UploadID, nil, writers)

	var backups atomic.Int32
	raceProxy(t, &raceStep{every: true,
		match: func(r *http.Request) bool {
			return r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, preCompactBackupSuffix)
		},
		run: func(*http.Request) { backups.Add(1) }})
	before := e.keys(t, prefix)
	for _, dry := range []bool{true, false} {
		var args []string
		if dry {
			args = append(args, "--dry-run")
		}
		out, err := e.prune2614(t, prefix, head.DatasetID, args...)
		t.Log(out)
		require.Error(t, err, "dry run %v:\n%s", dry, out)
		assert.Equal(t, ExitError, ExitCode(err), "dry run %v", dry)
		assert.ErrorContains(t, err, "the backup of its manifest", "dry run %v", dry)
		assert.ErrorContains(t, err, "under KMS key "+writers, "dry run %v", dry)
		assert.ErrorContains(t, err, "--kms-key-id "+writers, "dry run %v", dry)
	}
	assert.Zero(t, backups.Load(), "no backup is stored under the writer's key")
	assert.Equal(t, before, e.keys(t, prefix), "nothing is stored, and nothing deleted")
	assert.Equal(t, writers, e.manifestSSEKey(t, prefix, head.UploadID))

	// The operator who vouches for the key prunes, as before the fix: the
	// compaction under its data's key, the backup under the writer's.
	out, err := e.prune2614(t, prefix, head.DatasetID, "--kms-key-id", writers)
	t.Log(out)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload")
	assert.Equal(t, key, e.manifestSSEKey(t, prefix, head.UploadID), "the compaction, under its data's key")
	assert.NotZero(t, backups.Load())
	bak, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, head.UploadID, manifest.ManifestFileNameGZ) + preCompactBackupSuffix)})
	require.NoError(t, err)
	assert.Equal(t, writers, aws.ToString(bak.SSEKMSKeyId), "the backup, as the manifest prune read is stored")
}

// TestPrune_StoresTheBackupAsTheManifestWasJudged pins the #2697 review,
// round 4, 2. The compaction judged the key of the version's manifest, which
// its backup is stored as, by the HEAD that found it (compactionSource), and
// stored the backup as a HEAD after the judgment found it
// (manifestStoredAs), which compared ETags only. The same bytes stored again
// under another key in between keep their ETag, so the backup was stored
// under a key no check saw. Now a manifest stored otherwise than it was
// judged is a change of the version: nothing is stored, and the run says to
// prune again.
func TestPrune_StoresTheBackupAsTheManifestWasJudged(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	const prefix = "compaction-backup-as-judged-2697"
	key := e.newKey(t)
	_, head := e.keyedDataset2614(t, prefix, key)
	other := e.newKey(t)
	at := manifest.UploadKey(prefix, head.UploadID, manifest.ManifestFileNameGZ)
	body := e.objectBody(t, at)

	// The HEADs of the head's manifest: the plan's two, then the
	// compaction's, which finds it to back up (compactionSource). Once that
	// one is answered, the same bytes are stored again under another key.
	var heads atomic.Int32
	var restored atomic.Bool
	var backups atomic.Int32
	raceProxy(t, &raceStep{every: true, after: true,
		match: func(r *http.Request) bool { return isManifestHead(head.UploadID)(r) },
		run: func(*http.Request) {
			if heads.Add(1) != 3 {
				return
			}
			_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
				Key: aws.String(at), Body: bytes.NewReader(body),
				ServerSideEncryption: types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(other)})
			assert.NoError(t, err)
			restored.Store(true)
		}}, &raceStep{every: true,
		match: func(r *http.Request) bool {
			return r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, preCompactBackupSuffix)
		},
		run: func(*http.Request) { backups.Add(1) }})
	before := e.keys(t, prefix)
	out, err := e.prune2614(t, prefix, head.DatasetID)
	t.Log(out)
	require.True(t, restored.Load(), "the manifest was stored again between the judgment and the store")
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "its manifest changed while prune compacted upload "+head.UploadID)
	assert.ErrorContains(t, err, "nothing deleted")
	assert.Zero(t, backups.Load(), "no backup, under a key no check saw")
	assert.Equal(t, before, e.keys(t, prefix), "nothing is stored, and nothing deleted")
	assert.Equal(t, other, e.manifestSSEKey(t, prefix, head.UploadID), "the manifest as the other writer stored it")
}

// TestPrune_SaysWhichCompactionsAStoreTimeRefusalLeaves pins the #2697
// review, round 4, 3. A prune compacts each kept version whose parent it
// removes, one after the other (#1019), and judges how to store each again
// just before it stores it. A refusal there of the second came after the
// first was stored, and the error said only that nothing was deleted. Now
// it names each compaction stored before it, which is valid and stands, and
// says to run prune again, which finds those compacted and finishes.
func TestPrune_SaysWhichCompactionsAStoreTimeRefusalLeaves(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "compaction-second-refused-2697"
	v1, head := e.plainDataset2697(t, prefix)
	// A fork of the head off v1: with --keep-last 2 both are kept, and each
	// is compacted.
	fork := *head
	fork.UploadID = fmt.Sprintf("20991231-%016d", 26974)
	fork.CreatedAt = head.CreatedAt.Add(time.Hour)
	fork.VersionOrdinal = head.VersionOrdinal + 1
	require.Equal(t, v1.UploadID, fork.PreviousManifestID)
	body, err := fork.ToJSONCompressed()
	require.NoError(t, err)
	e.storeAgain2697(t, prefix, fork.UploadID, body, "")

	// Once the first compaction is stored, every HEAD of the data fails
	// with 503, the SDK's retries included: the second compaction's check
	// of its data's key, just before its store, fails.
	var first atomic.Value
	stored := &raceStep{every: true, after: true,
		match: func(r *http.Request) bool {
			return first.Load() == nil && (isManifestWrite(head.UploadID)(r) || isManifestWrite(fork.UploadID)(r))
		},
		run: func(r *http.Request) {
			id := head.UploadID
			if strings.Contains(r.URL.Path, fork.UploadID) {
				id = fork.UploadID
			}
			first.Store(id)
		}}
	fail := &raceStep{every: true, status: http.StatusServiceUnavailable,
		match: func(r *http.Request) bool {
			return first.Load() != nil && r.Method == http.MethodHead && strings.Contains(r.URL.Path, "/files/")
		}}
	raceProxy(t, stored, fail)
	out, err := e.prune2614(t, prefix, head.DatasetID, "--keep-last", "2")
	t.Log(out)
	require.Error(t, err, out)
	require.NotNil(t, first.Load(), "the first compaction was stored")
	done := first.Load().(string)
	second := head.UploadID
	if done == head.UploadID {
		second = fork.UploadID
	}
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "compaction of "+second+" failed")
	assert.ErrorContains(t, err, "Prune compacted upload "+done+" before it")
	assert.ErrorContains(t, err, "nothing is deleted")
	assert.ErrorContains(t, err, "Run prune again")
	assert.Empty(t, e.manifestOf(t, prefix, done).PreviousManifestID, "the first compaction stands")
	assert.Equal(t, v1.UploadID, e.manifestOf(t, prefix, second).PreviousManifestID, "the second isn't compacted")
	assert.ElementsMatch(t, []string{v1.UploadID, head.UploadID, fork.UploadID}, versionsUnder(t, e, prefix),
		"nothing is deleted")

	// Run again, with S3 answering: the first is compacted already, the
	// second is compacted, and v1 is deleted.
	fail.off.Store(true)
	stored.off.Store(true)
	out, err = e.prune2614(t, prefix, head.DatasetID, "--keep-last", "2")
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Compacted upload "+second)
	assert.Empty(t, e.manifestOf(t, prefix, second).PreviousManifestID)
	assert.ElementsMatch(t, []string{head.UploadID, fork.UploadID}, versionsUnder(t, e, prefix), "v1 is pruned")
}

// TestPrune_AfterAKeyRotationVouchForTheNewKey pins the #2697 review, round
// 5, 2. A dataset synced under the config file's storage.kms_key_id, k1, and
// then, as its writers rotate keys, with --kms-key-id k2, with only a
// deletion since, has a head with no data of its own, its manifest under k2,
// over data under k1. With the config still naming k1, prune vouches for k1
// alone and refuses to store the backup of the head's manifest under k2,
// exit 1, in a dry run too, as round 4, 1 must. The refusal names a change
// of key as a likely cause, and how to vouch for the new one; with
// --kms-key-id k2 prune compacts, under k1, and stores the backup under k2.
func TestPrune_AfterAKeyRotationVouchForTheNewKey(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	const prefix = "compaction-key-rotation-2697"
	k1, k2 := e.newKey(t), e.newKey(t)
	configKey2697(t, k1)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2697 rotation a\n",
		"b.txt": "cargoship-test 2697 rotation b\n"})
	require.NoError(t, e.sync(t, src, prefix, "--track-deletes"))
	touchFile(t, src, "c.txt", "cargoship-test 2697 rotation c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--track-deletes"))
	require.NoError(t, os.Remove(filepath.Join(src, "a.txt")))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", k2, "--track-deletes"))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 3)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	v1, head := ms[0], ms[2]
	require.Equal(t, k1, e.manifestSSEKey(t, prefix, v1.UploadID), "the dataset was synced under the config's key")
	require.Equal(t, k2, e.manifestSSEKey(t, prefix, head.UploadID), "and its head under the new key")
	require.Empty(t, namedDataKeys2614(head, prefix), "the head has no data of its own")

	before := e.keys(t, prefix)
	for _, dry := range []bool{true, false} {
		var args []string
		if dry {
			args = []string{"--dry-run"}
		}
		out, err := e.prune2614(t, prefix, head.DatasetID, args...)
		t.Log(out)
		require.Error(t, err, "dry run %v:\n%s", dry, out)
		assert.Equal(t, ExitError, ExitCode(err), "dry run %v", dry)
		assert.ErrorContains(t, err, "the backup of its manifest", "dry run %v", dry)
		assert.ErrorContains(t, err, "under KMS key "+k2, "dry run %v: it names the new key", dry)
		assert.ErrorContains(t, err, "after a change of key", "dry run %v: and a rotation as a likely cause", dry)
		assert.ErrorContains(t, err, "--kms-key-id "+k2, "dry run %v", dry)
		assert.ErrorContains(t, err, "storage.kms_key_id", "dry run %v", dry)
	}
	assert.Equal(t, before, e.keys(t, prefix), "nothing is stored, and nothing deleted")

	out, err := e.prune2614(t, prefix, head.DatasetID, "--kms-key-id", k2)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Compacted upload "+head.UploadID)
	assert.Equal(t, k1, e.manifestSSEKey(t, prefix, head.UploadID), "the compaction, under its data's key")
	bak, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, head.UploadID, manifest.ManifestFileNameGZ) + preCompactBackupSuffix)})
	require.NoError(t, err)
	assert.Equal(t, k2, aws.ToString(bak.SSEKMSKeyId), "the backup, under the new key, which the operator vouches for")
	assert.Equal(t, []string{head.UploadID}, versionsUnder(t, e, prefix), "the older versions are pruned")
}

// TestPrune_ATrustedRunWhoseDataShowsNoKeyVouchesForNoBackupKey pins the
// #2697 review, round 5, 3. On a run --trust-plaintext-manifest let a
// version through, prune checks the keys of the manifests it stores the
// compaction and its backup as against the keys its data shows. Where
// nothing showed the data's key, as for a chain whose newest version is
// sealed, nothing was checked: the backup was stored as the version's
// manifest object is, under any KMS key. Here a genuine sealed head is
// copied, as anyone who may PutObject can, to its plaintext manifest's name
// under the planter's key, which the backup is stored as, over an older
// version whose plaintext manifest is outside KMS, which the flag lets
// through. Prune refuses an encrypted-manifest dataset before it plans, so
// the compaction is judged here directly, as a prune that compacts one
// would. It refuses, unless the operator vouches for the key.
func TestPrune_ATrustedRunWhoseDataShowsNoKeyVouchesForNoBackupKey(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	const prefix = "compaction-sealed-head-2697"
	ctx := context.Background()
	key, planters := e.newKey(t), e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2697 sealed a\n"})
	// Chunked, as an --encrypt-manifest version is (#1037).
	out, err := e.upload(t, src, prefix, "--direct-upload=false", "--kms-key-id", key)
	require.NoError(t, err, out)
	ids := uploadIDs1937(t, e, prefix)
	require.Len(t, ids, 1)
	v1 := ids[0]
	require.NoError(t, os.WriteFile(filepath.Join(src, "b.txt"), []byte("cargoship-test 2697 sealed b\n"), 0o600))
	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1),
		"--kms-key-id", key, "--encrypt-manifest")
	require.NoError(t, err, out)
	ids = uploadIDs1937(t, e, prefix)
	require.Len(t, ids, 2)
	v2 := ids[slices.IndexFunc(ids, func(id string) bool { return id != v1 })]
	// v1's manifest stored again outside KMS, over its data under key: a
	// read refuses it without the flag.
	e.storeAgain2697(t, prefix, v1, nil, "")

	all, unreadable, sources, err := listUploadManifestSources(ctx, e.s3, e.kms, e.bucket, prefix)
	require.NoError(t, err)
	require.Empty(t, unreadable)
	require.True(t, sources[v2].Encrypted, "the head is read sealed")
	fetch := inMemoryFetch(all)
	head := all[slices.IndexFunc(all, func(m *manifest.Manifest) bool { return m.UploadID == v2 })]
	datasetID, err := manifest.DatasetIDOf(ctx, head, fetch)
	require.NoError(t, err)
	// The sealed head copied to its plaintext manifest's name under the
	// planter's key.
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key:                  aws.String(manifest.UploadKey(prefix, v2, manifest.ManifestFileNameGZ)),
		Body:                 bytes.NewReader(e.objectBody(t, manifest.UploadKey(prefix, v2, manifest.EncryptedManifestFileNameGZ))),
		ServerSideEncryption: types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(planters)})
	require.NoError(t, err)

	judge := func(keys *pruneKeys) error {
		t.Helper()
		var warn bytes.Buffer
		err := newPruneTrust(e.s3, e.kms, e.bucket, prefix, true, keys).judgeKept(ctx, &warn, datasetID,
			[]*manifest.Manifest{head}, []string{v2}, fetch, sources)
		t.Log(warn.String())
		return err
	}
	err = judge(nil)
	var w *writersKeyError
	require.ErrorAs(t, err, &w, "%v", err)
	assert.Equal(t, "the backup of its manifest", w.what)
	assert.Equal(t, planters, w.key)
	assert.ErrorContains(t, err, "nothing shows the data the compaction names to be under that key")
	assert.ErrorContains(t, err, "sealed")
	assert.ErrorContains(t, err, "--kms-key-id "+planters)

	require.NoError(t, judge(newPruneKeys(e.s3, e.kms, e.bucket, givenKey{name: planters, from: "--kms-key-id"})),
		"the operator vouches for the key")
}

// TestPrune_AFailedReadOfTheBucketsDefaultIsTheRunsError pins the #2697
// review, round 5, 4. Prune reads the bucket's default encryption once a run
// (pruneKeys.vouches), and kept the first answer, an error too: one
// throttle or 5xx, past the SDK's retries, refused the compaction, and
// every later one, with advice to pass --kms-key-id. Now only an answer that
// stands is kept (the default, or AccessDenied); a failure otherwise is the
// run's error, exit 1, with no such advice, and the next run reads the
// default again. Two kept versions, each over data outside KMS, have their
// manifests under the bucket's default key: the first run's every
// GetBucketEncryption fails with 503; the next run's succeed, and both are
// compacted with the default read once.
func TestPrune_AFailedReadOfTheBucketsDefaultIsTheRunsError(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	const prefix = "compaction-default-503-2697"
	v1, head := e.plainDataset2697(t, prefix)
	fork := *head
	fork.UploadID = fmt.Sprintf("20991231-%016d", 26975)
	fork.CreatedAt = head.CreatedAt.Add(time.Hour)
	fork.VersionOrdinal = head.VersionOrdinal + 1
	require.Equal(t, v1.UploadID, fork.PreviousManifestID)
	body, err := fork.ToJSONCompressed()
	require.NoError(t, err)
	def := e.newKey(t)
	_, err = e.s3.PutBucketEncryption(context.Background(), &s3.PutBucketEncryptionInput{Bucket: aws.String(e.bucket),
		ServerSideEncryptionConfiguration: &types.ServerSideEncryptionConfiguration{Rules: []types.ServerSideEncryptionRule{{
			ApplyServerSideEncryptionByDefault: &types.ServerSideEncryptionByDefault{
				SSEAlgorithm: types.ServerSideEncryptionAwsKms, KMSMasterKeyID: aws.String(def)}}}}})
	require.NoError(t, err)
	e.storeAgain2697(t, prefix, head.UploadID, nil, def)
	e.storeAgain2697(t, prefix, fork.UploadID, body, def)

	isDefaultRead := func(r *http.Request) bool {
		return r.Method == http.MethodGet && r.URL.Query().Has("encryption")
	}
	var reads atomic.Int32
	count := &raceStep{every: true, match: isDefaultRead, run: func(*http.Request) { reads.Add(1) }}
	fail := &raceStep{every: true, match: isDefaultRead,
		serve: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
			reads.Add(1)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>ServiceUnavailable</Code>`+
				`<Message>cargoship-test 2697: please retry</Message></Error>`)
		}}
	raceProxy(t, fail, count)
	before := e.keys(t, prefix)
	out, err := e.prune2614(t, prefix, head.DatasetID, "--keep-last", "2")
	t.Log(out)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "so nothing was changed")
	assert.ErrorContains(t, err, "ServiceUnavailable")
	var w *writersKeyError
	assert.False(t, errors.As(err, &w), "a failed read is no refusal of the key: %v", err)
	assert.NotContains(t, err.Error(), "pass --kms-key-id", "nor advice to vouch for it")
	assert.Greater(t, reads.Load(), int32(1), "the SDK retried the read")
	assert.Equal(t, before, e.keys(t, prefix), "nothing is stored, and nothing deleted")

	// S3 answers: the default is read once, for both compactions.
	fail.off.Store(true)
	reads.Store(0)
	out, err = e.prune2614(t, prefix, head.DatasetID, "--keep-last", "2")
	t.Log(out)
	require.NoError(t, err, out)
	assert.Equal(t, 2, strings.Count(out, "Compacted upload"), "each kept version is compacted:\n%s", out)
	assert.Equal(t, int32(1), reads.Load(), "the default, read once a run")
	assert.Equal(t, def, e.manifestSSEKey(t, prefix, head.UploadID))
	assert.Equal(t, def, e.manifestSSEKey(t, prefix, fork.UploadID))
	assert.ElementsMatch(t, []string{head.UploadID, fork.UploadID}, versionsUnder(t, e, prefix), "v1 is pruned")
}

// TestPrune_AThrottledResolveOfAnAliasIsTheRunsError pins the #2697 review,
// round 6. Prune resolves an alias the operator names, and the bucket
// default's, once a run (pruneKeys.resolve), and kept any failure: a
// throttled kms:DescribeKey and kms:GenerateDataKey, past the SDK's retries,
// refused the compaction as under a key only its writer vouches for, with
// advice to pass --kms-key-id, which the operator had passed. Now only an
// answer that stands is kept (the key, or KMS's NotFound or AccessDenied);
// any other failure is the run's error, exit 1, and the next run, with KMS
// answering, compacts.
func TestPrune_AThrottledResolveOfAnAliasIsTheRunsError(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	const prefix = "compaction-alias-throttled-2697"
	_, head := e.plainDataset2697(t, prefix)
	writers := e.newKey(t)
	e.storeAgain2697(t, prefix, head.UploadID, nil, writers)
	alias := fmt.Sprintf("alias/cargoship-test-2697-throttled-%d", time.Now().UnixNano())
	_, err := e.kms.CreateAlias(context.Background(), &kms.CreateAliasInput{AliasName: aws.String(alias),
		TargetKeyId: aws.String(writers)})
	require.NoError(t, err)

	var throttled atomic.Int32
	throttle := &raceStep{every: true,
		match: func(r *http.Request) bool {
			target := r.Header.Get("X-Amz-Target")
			return target == "TrentService.DescribeKey" || target == "TrentService.GenerateDataKey"
		},
		serve: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
			throttled.Add(1)
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"__type":"ThrottlingException","message":"cargoship-test 2697: rate exceeded"}`)
		}}
	raceProxy(t, throttle)
	before := e.keys(t, prefix)
	for _, dry := range []bool{true, false} {
		args := []string{"--kms-key-id", alias}
		if dry {
			args = append(args, "--dry-run")
		}
		out, err := e.prune2614(t, prefix, head.DatasetID, args...)
		t.Log(out)
		require.Error(t, err, "dry run %v:\n%s", dry, out)
		assert.Equal(t, ExitError, ExitCode(err), "dry run %v: %v", dry, err)
		assert.ErrorContains(t, err, "so nothing was changed", "dry run %v", dry)
		assert.ErrorContains(t, err, "ThrottlingException", "dry run %v", dry)
		assert.ErrorContains(t, err, "Run prune again once KMS answers", "dry run %v", dry)
		var w *writersKeyError
		assert.False(t, errors.As(err, &w), "dry run %v: a failed resolve is no refusal of the key: %v", dry, err)
		assert.NotContains(t, err.Error(), "pass --kms-key-id", "dry run %v: nor advice to pass the flag it was given", dry)
	}
	assert.Greater(t, throttled.Load(), int32(2), "the SDK retried")
	assert.Equal(t, before, e.keys(t, prefix), "nothing is stored, and nothing deleted")

	// KMS answers: the alias resolves to the writer's key, which the
	// operator vouches for, and the run compacts under it.
	throttle.off.Store(true)
	out, err := e.prune2614(t, prefix, head.DatasetID, "--kms-key-id", alias)
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Compacted upload "+head.UploadID)
	assert.Equal(t, writers, e.manifestSSEKey(t, prefix, head.UploadID), "under the key the operator vouches for")
}

// TestPrune_KMSsStandingAnswerToAnAliasIsTheRefusal pins the #2697 review,
// round 7, 2: KMS's answer that stands, here a ValidationException to
// kms:DescribeKey and kms:GenerateDataKey on the alias the operator names,
// is kept for the run, and the compaction under the writer's key refused,
// in a dry run too, as a key no other vouches for. Round 6 took any code it
// didn't list for a failure that may pass: every run failed, asking for
// another once KMS answered, which it had.
func TestPrune_KMSsStandingAnswerToAnAliasIsTheRefusal(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	const prefix = "compaction-alias-invalid-2697"
	_, head := e.plainDataset2697(t, prefix)
	writers := e.newKey(t)
	e.storeAgain2697(t, prefix, head.UploadID, nil, writers)
	alias := fmt.Sprintf("alias/cargoship-test-2697-invalid-%d", time.Now().UnixNano())
	_, err := e.kms.CreateAlias(context.Background(), &kms.CreateAliasInput{AliasName: aws.String(alias),
		TargetKeyId: aws.String(writers)})
	require.NoError(t, err)

	var answered atomic.Int32
	invalid := &raceStep{every: true,
		match: func(r *http.Request) bool {
			target := r.Header.Get("X-Amz-Target")
			return target == "TrentService.DescribeKey" || target == "TrentService.GenerateDataKey"
		},
		serve: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
			answered.Add(1)
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"__type":"ValidationException","message":"cargoship-test 2697: invalid key"}`)
		}}
	raceProxy(t, invalid)
	before := e.keys(t, prefix)
	for _, dry := range []bool{true, false} {
		args := []string{"--kms-key-id", alias}
		if dry {
			args = append(args, "--dry-run")
		}
		answered.Store(0)
		out, err := e.prune2614(t, prefix, head.DatasetID, args...)
		t.Log(out)
		require.Error(t, err, "dry run %v:\n%s", dry, out)
		assert.Equal(t, ExitError, ExitCode(err), "dry run %v: %v", dry, err)
		var w *writersKeyError
		require.True(t, errors.As(err, &w), "dry run %v: KMS's answer refuses the key: %v", dry, err)
		assert.Equal(t, writers, w.key, "dry run %v", dry)
		assert.Contains(t, w.why, "the key --kms-key-id names, "+alias+", can't be resolved", "dry run %v", dry)
		assert.Contains(t, w.why, "ValidationException", "dry run %v", dry)
		assert.NotContains(t, err.Error(), "Run prune again once KMS answers", "dry run %v", dry)
		assert.Equal(t, int32(2), answered.Load(), "dry run %v: the answer, asked for once, is kept for the run", dry)
	}
	assert.Equal(t, before, e.keys(t, prefix), "nothing is stored, and nothing deleted")
}

// TestPrune_TheBackupIsStoredUnderTheKeyJudged pins the #2697 review, round
// 9: with none of the data a compaction names under a KMS key, the
// compaction and its backup are stored as the version's manifest is, and
// storedSSE judged the key a fresh HEAD of it reported, while the backup is
// stored as the HEAD before found it. A writer who stores the head under
// its own key, then the same bytes under the operator's for the second HEAD
// alone, keeps the ETag, so the backup and its checked copy went under the
// writer's key, which no check judged. Here a proxy answers those HEADs with
// the two keys, in the order the run reads the manifest (the plan's HEAD,
// then storedSSE's, then the compaction's, storedSSE's again, and the
// backup's), as the writer's stores would: prune now refuses, exit 1, before
// anything is stored, naming both keys.
func TestPrune_TheBackupIsStoredUnderTheKeyJudged(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	const prefix = "compaction-backup-key-2697"
	_, head := e.plainDataset2697(t, prefix)
	writers, operators := e.newKey(t), e.newKey(t)
	e.storeAgain2697(t, prefix, head.UploadID, nil, writers)

	var mu sync.Mutex
	heads := 0
	// The operator's key for storedSSE's HEADs, the second and the
	// fourth: the writer's for the plan's, the compaction's and the
	// backup's.
	lie := &raceStep{every: true, match: isManifestHead(head.UploadID),
		serve: func(w http.ResponseWriter, r *http.Request, next http.Handler) {
			rec := httptest.NewRecorder()
			next.ServeHTTP(rec, r)
			mu.Lock()
			heads++
			n := heads
			mu.Unlock()
			for k, v := range rec.Header() {
				w.Header()[k] = v
			}
			if n == 2 || n == 4 {
				assert.Equal(t, writers, w.Header().Get("X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id"))
				w.Header().Set("X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id", operators)
			}
			w.WriteHeader(rec.Code)
		}}
	var backups atomic.Int32
	backup := &raceStep{every: true,
		match: func(r *http.Request) bool {
			return r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, preCompactBackupSuffix)
		},
		serve: func(w http.ResponseWriter, r *http.Request, next http.Handler) {
			backups.Add(1)
			next.ServeHTTP(w, r)
		}}
	raceProxy(t, lie, backup)
	before := e.keys(t, prefix)
	out, err := e.prune2614(t, prefix, head.DatasetID, "--kms-key-id", operators)
	t.Log(out)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "under KMS key "+operators+" now, and was stored", "the key the HEAD judged")
	assert.ErrorContains(t, err, "under KMS key "+writers+" when prune read it to back it up", "the key backed up")
	assert.Zero(t, backups.Load(), "no backup is stored")
	assert.Equal(t, before, e.keys(t, prefix), "nothing is stored, and nothing deleted")
	assert.Equal(t, writers, e.manifestSSEKey(t, prefix, head.UploadID), "the manifest is as it was")
}
