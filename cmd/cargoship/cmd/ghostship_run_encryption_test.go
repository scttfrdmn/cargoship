package cmd

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/config"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// ghostshipBox is a ghostship config (--config) backing up dir to bucket bkt,
// with kmsLine added under s3_config.
func ghostshipBox(t *testing.T, dir, kmsLine string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "box.yaml")
	body := "id: box-1\nversion: 1\ns3_config:\n  bucket: bkt\n" + kmsLine + "watch_paths:\n  - path: " + dir + "\n"
	require.NoError(t, os.WriteFile(p, []byte(floored(body)), 0o600))
	return p
}

// firstPut is the first PutObject the fake S3 saw, or nil.
func firstPut(reqs []recordedReq) *recordedReq {
	for i := range reqs {
		if reqs[i].method == http.MethodPut {
			return &reqs[i]
		}
	}
	return nil
}

// TestGhostshipRun_RequireEncryptionRefuses pins #1459 for ghostship run:
// security.require_encryption was enforced only by upload and sync, so
// ghostship run wrote its data under the bucket's default encryption and
// exited 0. Every form now refuses, before any S3 request, unless a KMS key
// is given by --kms-key-id, the signed config's s3_config.kms_key_id, or the
// file's storage.kms_key_id.
func TestGhostshipRun_RequireEncryptionRefuses(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test secret\n"), 0o600))
	const requireEnc = "security:\n  require_encryption: true\n"
	for name, args := range map[string][]string{
		"SOURCE_DIR S3_URL": {"ghostship", "run", src, "s3://bkt/nas", "--writer-id", "box-1"},
		"--config":          {"ghostship", "run", "--config", ghostshipBox(t, src, "")},
	} {
		t.Run(name, func(t *testing.T) {
			fake := configHome(t, requireEnc)
			_, err := runWithConfig(t, append(args, "--once", "--ignore-budget", "--region", "us-east-1")...)
			if err == nil {
				t.Fatal("require_encryption must refuse a ghostship run with no KMS key")
			}
			assert.Contains(t, err.Error(), "require_encryption")
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Empty(t, fake.seen(), "nothing may be sent to S3 before the refusal")
		})
	}
	t.Run("SSE disabled", func(t *testing.T) {
		fake := configHome(t, requireEnc+"storage:\n  sse_encryption: false\n")
		_, err := runWithConfig(t, "ghostship", "run", src, "s3://bkt/nas", "--writer-id", "box-1",
			"--kms-key-id", "alias/k", "--once", "--ignore-budget", "--region", "us-east-1")
		if err == nil || !strings.Contains(err.Error(), "sse_encryption") {
			t.Fatalf("err = %v, want the sse_encryption conflict", err)
		}
		assert.Empty(t, fake.seen())
	})
	t.Run("a key in the signed config satisfies it", func(t *testing.T) {
		fake := configHome(t, requireEnc)
		_, err := runWithConfig(t, "ghostship", "run", "--config", ghostshipBox(t, src, "  kms_key_id: alias/from-box\n"),
			"--once", "--ignore-budget", "--region", "us-east-1")
		if err != nil {
			assert.NotContains(t, err.Error(), "require_encryption")
		}
		p := firstPut(fake.seen())
		require.NotNil(t, p, "the run sent no PutObject: %+v", fake.seen())
		assert.Equal(t, "alias/from-box", p.kmsKeyID)
	})
}

// TestGhostshipRun_FileKMSKeyIsTheDefault pins #1459: storage.kms_key_id in
// the config file is the key ghostship run uses when neither --kms-key-id
// nor the signed config's s3_config.kms_key_id names one; it used to take the
// key from the flag only.
func TestGhostshipRun_FileKMSKeyIsTheDefault(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test data\n"), 0o600))
	const file = "storage:\n  kms_key_id: alias/from-file\n"
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"SOURCE_DIR S3_URL", []string{"ghostship", "run", src, "s3://bkt/nas", "--writer-id", "box-1"}, "alias/from-file"},
		{"--config without a key", []string{"ghostship", "run", "--config", ghostshipBox(t, src, "")}, "alias/from-file"},
		{"the flag wins", []string{"ghostship", "run", src, "s3://bkt/nas", "--writer-id", "box-1", "--kms-key-id", "alias/from-flag"}, "alias/from-flag"},
		{"the signed config wins", []string{"ghostship", "run", "--config", ghostshipBox(t, src, "  kms_key_id: alias/from-box\n")}, "alias/from-box"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := configHome(t, file)
			_, _ = runWithConfig(t, append(tc.args, "--once", "--ignore-budget", "--region", "us-east-1")...)
			p := firstPut(fake.seen())
			require.NotNil(t, p, "the run sent no PutObject: %+v", fake.seen())
			assert.Equal(t, tc.want, p.kmsKeyID)
		})
	}
}

// TestConfigPullerPlan_FileEncryptionSettings pins #1459 for a pulled
// config: the file's storage.kms_key_id is the key when the signed config
// names none, and security.require_encryption refuses a pulled config that
// leaves the run with no key (it falls back to the last-good config).
func TestConfigPullerPlan_FileEncryptionSettings(t *testing.T) {
	box := floored("id: box-1\nversion: 1\ns3_config:\n  bucket: bkt\nwatch_paths:\n  - path: /data\n")
	p := &configPuller{bucket: "bkt", controlPrefix: fleet.ControlPrefix("nas", "box-1"), writerID: "box-1",
		defaults: runDefaults{storageClass: "STANDARD", shardCount: 10, shardStrategy: "round-robin",
			settings: &config.FileSettings{Path: "/home/u/.cargoship.yaml", RequireEncryption: true}}}
	_, err := p.plan([]byte(box), fleet.ConfigSignature{})
	if err == nil || !strings.Contains(err.Error(), "require_encryption") || !strings.Contains(err.Error(), "s3_config.kms_key_id") {
		t.Fatalf("plan = %v, want a require_encryption refusal naming s3_config.kms_key_id", err)
	}
	if ExitCode(err) != ExitUsage {
		t.Errorf("exit code %d, want %d", ExitCode(err), ExitUsage)
	}

	p.defaults.fileKMSKeyID = "alias/from-file"
	a, err := p.plan([]byte(box), fleet.ConfigSignature{})
	require.NoError(t, err)
	require.Len(t, a.sources, 1)
	assert.Equal(t, "alias/from-file", a.sources[0].enc.kmsKeyID)

	a, err = p.plan([]byte(strings.Replace(box, "  bucket: bkt\n", "  bucket: bkt\n  kms_key_id: alias/from-box\n", 1)), fleet.ConfigSignature{})
	require.NoError(t, err)
	assert.Equal(t, "alias/from-box", a.sources[0].enc.kmsKeyID, "the signed config's key wins over the file's")
}
