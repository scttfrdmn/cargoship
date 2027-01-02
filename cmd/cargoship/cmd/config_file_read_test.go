package cmd

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// recordingS3 is a stand-in S3 endpoint for the #989 tests. It records each
// request's signing region and the headers that carry the settings under test,
// answers HeadBucket 200 and everything else 403, which ends each command
// quickly.
type recordingS3 struct {
	mu   sync.Mutex
	reqs []recordedReq
}

type recordedReq struct {
	method, path, region, storageClass, kmsKeyID string
}

func (f *recordingS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m := credentialScope.FindStringSubmatch(r.Header.Get("Authorization"))
	if m == nil || m[2] != "s3" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	_, _ = io.Copy(io.Discard, r.Body)
	f.mu.Lock()
	f.reqs = append(f.reqs, recordedReq{
		method: r.Method, path: r.URL.Path, region: m[1],
		storageClass: r.Header.Get("x-amz-storage-class"),
		kmsKeyID:     r.Header.Get("x-amz-server-side-encryption-aws-kms-key-id"),
	})
	f.mu.Unlock()
	if r.Method == http.MethodHead && strings.Count(strings.Trim(r.URL.Path, "/"), "/") == 0 {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusForbidden)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`))
	}
}

func (f *recordingS3) seen() []recordedReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedReq(nil), f.reqs...)
}

// configHome isolates HOME, the data directory (and so the default budget
// store) and the working directory, writes ~/.cargoship.yaml with yamlText,
// with the format floor's line (floored, #3166), and points the SDK at a fresh recordingS3 with every region source cleared.
func configHome(t *testing.T, yamlText string) *recordingS3 {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile(filepath.Join(home, ".cargoship.yaml"), []byte(floored(yamlText)), 0o600))

	fake := &recordingS3{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDCONFIGTEST")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	for _, v := range []string{"AWS_REGION", "AWS_DEFAULT_REGION", "AWS_PROFILE", "AWS_DEFAULT_PROFILE"} {
		t.Setenv(v, "")
	}
	empty := filepath.Join(t.TempDir(), "aws-config")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	t.Setenv("AWS_CONFIG_FILE", empty)
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	return fake
}

// TestConfigHome_IsolatesTheBudgetStore: a test under configHome has its own
// default budget store. The store is under XDG_DATA_HOME, which the test
// binary sets once for every test (internal/testenv), so isolating HOME alone
// left each test reading the budgets and uploads of every test before it.
// `budget reconcile` then listed other tests' uploads against this test's
// fake S3 (#1931).
func TestConfigHome_IsolatesTheBudgetStore(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // as the test binary sets it, for every test
	t.Setenv(budgetStoreEnv, "")
	out, err := runWithConfig(t, "budget", "set", "an-earlier-test", "--cost", "5")
	require.NoError(t, err, out)
	require.True(t, budgetStoreExists())

	configHome(t, "")
	assert.False(t, budgetStoreExists(), "the store is an earlier test's")
	stdout, stderr, err := runSplit(t, "budget", "list")
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "No project budgets")
	assert.NotContains(t, stdout, "an-earlier-test")
}

func runWithConfig(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	root := NewRootCmd(&out)
	root.SetArgs(args)
	root.SetOut(&out)
	root.SetErr(&out)
	err := root.Execute()
	return out.String(), err
}

const configUploadID = "s3://bkt/archives/uploads/20261130-120000-abcd1234"

// TestConfigFile_RegionAndProfileAreRead pins #989: aws.region and aws.profile
// in the config file were written by setup and validated, but no command read
// them. The environment beats the file, as usual: aws.region is used when
// --region and the SDK chain (AWS_REGION, AWS_DEFAULT_REGION, the profile's
// region) give none, and aws.profile when --profile and AWS_PROFILE are unset.
// The file beating the environment would let a setup-written region hide
// AWS_REGION, which is #986 again.
func TestConfigFile_RegionAndProfileAreRead(t *testing.T) {
	t.Run("aws.region applies when AWS_REGION is unset", func(t *testing.T) {
		fake := configHome(t, "aws:\n  region: eu-west-2\n")
		_, _ = runWithConfig(t, "info", configUploadID)
		reqs := fake.seen()
		require.NotEmpty(t, reqs)
		for _, r := range reqs {
			assert.Equal(t, "eu-west-2", r.region, "%s %s", r.method, r.path)
		}
	})
	t.Run("AWS_REGION beats aws.region", func(t *testing.T) {
		fake := configHome(t, "aws:\n  region: eu-west-2\n")
		t.Setenv("AWS_REGION", "us-east-2")
		_, _ = runWithConfig(t, "info", configUploadID)
		reqs := fake.seen()
		require.NotEmpty(t, reqs)
		for _, r := range reqs {
			assert.Equal(t, "us-east-2", r.region, "%s %s", r.method, r.path)
		}
	})
	t.Run("the profile's region beats aws.region", func(t *testing.T) {
		fake := configHome(t, "aws:\n  region: eu-west-2\n")
		profiles := filepath.Join(t.TempDir(), "config")
		require.NoError(t, os.WriteFile(profiles, []byte("[default]\nregion = us-west-1\n"), 0o600))
		t.Setenv("AWS_CONFIG_FILE", profiles)
		_, _ = runWithConfig(t, "info", configUploadID)
		reqs := fake.seen()
		require.NotEmpty(t, reqs)
		assert.Equal(t, "us-west-1", reqs[0].region)
	})
	t.Run("--region beats aws.region", func(t *testing.T) {
		fake := configHome(t, "aws:\n  region: eu-west-2\n")
		_, _ = runWithConfig(t, "info", configUploadID, "--region", "ca-central-1")
		reqs := fake.seen()
		require.NotEmpty(t, reqs)
		assert.Equal(t, "ca-central-1", reqs[0].region)
	})
	t.Run("aws.profile selects the profile", func(t *testing.T) {
		fake := configHome(t, "aws:\n  profile: research\n")
		profiles := filepath.Join(t.TempDir(), "config")
		// A selected profile supplies its own credentials; the SDK doesn't fall
		// back to the environment's for it.
		require.NoError(t, os.WriteFile(profiles, []byte("[default]\nregion = us-west-1\n"+
			"[profile research]\nregion = ap-south-1\naws_access_key_id = AKIDRESEARCH\naws_secret_access_key = secret\n"), 0o600))
		t.Setenv("AWS_CONFIG_FILE", profiles)
		out, err := runWithConfig(t, "info", configUploadID)
		reqs := fake.seen()
		require.NotEmpty(t, reqs, "err %v, output:\n%s", err, out)
		assert.Equal(t, "ap-south-1", reqs[0].region, "the research profile's region")
	})
	t.Run("AWS_PROFILE beats aws.profile", func(t *testing.T) {
		fake := configHome(t, "aws:\n  profile: research\n")
		profiles := filepath.Join(t.TempDir(), "config")
		require.NoError(t, os.WriteFile(profiles, []byte(
			"[profile research]\nregion = ap-south-1\naws_access_key_id = AKIDRESEARCH\naws_secret_access_key = secret\n"+
				"[profile ops]\nregion = eu-north-1\naws_access_key_id = AKIDOPS\naws_secret_access_key = secret\n"), 0o600))
		t.Setenv("AWS_CONFIG_FILE", profiles)
		t.Setenv("AWS_PROFILE", "ops")
		out, err := runWithConfig(t, "info", configUploadID)
		reqs := fake.seen()
		require.NotEmpty(t, reqs, "err %v, output:\n%s", err, out)
		assert.Equal(t, "eu-north-1", reqs[0].region, "the ops profile's region, from AWS_PROFILE")
	})
	t.Run("a missing aws.profile names the config file", func(t *testing.T) {
		fake := configHome(t, "aws:\n  profile: no-such-profile\n")
		_, err := runWithConfig(t, "info", configUploadID)
		require.Error(t, err)
		assert.Contains(t, err.Error(), ".cargoship.yaml sets aws.profile \"no-such-profile\"")
		assert.Empty(t, fake.seen())
	})
}

// TestConfigFile_StorageDefaultsAreRead pins #989: storage.kms_key_id and
// storage.default_storage_class are the defaults for upload's --kms-key-id and
// --storage-class; a flag still wins.
func TestConfigFile_StorageDefaultsAreRead(t *testing.T) {
	const cfg = "storage:\n  kms_key_id: alias/from-config\n  default_storage_class: STANDARD_IA\n"
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("config defaults\n"), 0o600))

	put := func(reqs []recordedReq) *recordedReq {
		for i := range reqs {
			if reqs[i].method == http.MethodPut {
				return &reqs[i]
			}
		}
		return nil
	}
	t.Run("from the file", func(t *testing.T) {
		fake := configHome(t, cfg)
		_, _ = runWithConfig(t, "upload", src, "s3://bkt/archives", "--region", "us-east-1", "--quiet")
		p := put(fake.seen())
		require.NotNil(t, p, "upload sent no PutObject: %+v", fake.seen())
		assert.Equal(t, "alias/from-config", p.kmsKeyID)
		assert.Equal(t, "STANDARD_IA", p.storageClass)
	})
	t.Run("flags win", func(t *testing.T) {
		fake := configHome(t, cfg)
		_, _ = runWithConfig(t, "upload", src, "s3://bkt/archives", "--region", "us-east-1", "--quiet",
			"--kms-key-id", "alias/from-flag", "--storage-class", "GLACIER_IR")
		p := put(fake.seen())
		require.NotNil(t, p)
		assert.Equal(t, "alias/from-flag", p.kmsKeyID)
		assert.Equal(t, "GLACIER_IR", p.storageClass)
	})
}

// TestConfigFile_RequireEncryptionRefuses pins #989: security.require_encryption
// was referenced nowhere outside pkg/config, so a user who set it got no
// enforcement. upload and sync now refuse, before any S3 request, unless a KMS
// key is given.
func TestConfigFile_RequireEncryptionRefuses(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("secret\n"), 0o600))
	tests := []struct {
		name, cfg string
		args      []string
		wantErr   string
	}{
		{"upload without a key", "security:\n  require_encryption: true\n",
			[]string{"upload", src, "s3://bkt/archives", "--region", "us-east-1", "--quiet"}, "--kms-key-id"},
		{"sync without a key", "security:\n  require_encryption: true\n",
			[]string{"sync", src, "s3://bkt/archives", "--region", "us-east-1", "--quiet"}, "storage.kms_key_id"},
		{"upload with SSE disabled", "security:\n  require_encryption: true\nstorage:\n  sse_encryption: false\n",
			[]string{"upload", src, "s3://bkt/archives", "--region", "us-east-1", "--quiet", "--kms-key-id", "alias/k"}, "sse_encryption"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := configHome(t, tt.cfg)
			_, err := runWithConfig(t, tt.args...)
			require.Error(t, err, "require_encryption must refuse")
			assert.Contains(t, err.Error(), "require_encryption")
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Empty(t, fake.seen(), "nothing may be sent to S3 before the refusal")
		})
	}

	t.Run("upload with a key goes ahead", func(t *testing.T) {
		fake := configHome(t, "security:\n  require_encryption: true\nstorage:\n  kms_key_id: alias/k\n")
		_, err := runWithConfig(t, "upload", src, "s3://bkt/archives", "--region", "us-east-1", "--quiet")
		if err != nil {
			assert.NotContains(t, err.Error(), "require_encryption")
		}
		assert.NotEmpty(t, fake.seen())
	})
}

// TestConfigValidate_RefusesUnreadKeys pins #989 as #3171 left it:
// `config --validate` listed the keys the file sets that CargoShip doesn't
// read, and exited 0. Since #3171 it refuses them, exit 2, naming each, and
// names no key it reads.
func TestConfigValidate_RefusesUnreadKeys(t *testing.T) {
	configHome(t, "aws:\n  region: eu-west-1\n  max_retries: 5\nupload:\n  chunk_size: 32MB\n"+
		"cost_control:\n  auto_optimize: true\n")
	prev := configValidate
	t.Cleanup(func() { configValidate = prev })
	out, err := runWithConfig(t, "config", "--validate")
	require.Error(t, err, "unread keys must fail validation; output:\n%s", out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	for _, key := range []string{"aws.max_retries (line 3)", "upload.chunk_size (line 5)", "cost_control.auto_optimize (line 7)",
		"budget set"} {
		assert.Contains(t, err.Error(), key)
	}
	assert.NotContains(t, err.Error(), "aws.region")
}

// TestConfigFile_UnreadKeysStopTheRun: a run with a config that sets unread
// keys said so on stderr, once, and ran. Since #3171 it refuses, exit 2,
// naming each key once, before any request.
func TestConfigFile_UnreadKeysStopTheRun(t *testing.T) {
	fake := configHome(t, "aws:\n  region: eu-west-1\nupload:\n  chunk_size: 32MB\n  max_concurrency: 4\ncost_control:\n  max_budget: 100\n")
	out, err := runWithConfig(t, "info", configUploadID)
	require.Error(t, err, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Equal(t, 1, strings.Count(err.Error(), "upload.chunk_size"), "%v", err)
	assert.Contains(t, err.Error(), "upload.max_concurrency")
	assert.Contains(t, err.Error(), "budget set")
	assert.NotContains(t, err.Error(), "aws.region")
	assert.Empty(t, fake.seen(), "a refused run made a request")
}

// captureStderr runs fn and returns everything it wrote to os.Stderr.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	rd, wr, err := os.Pipe()
	require.NoError(t, err)
	os.Stderr = wr
	done := make(chan string)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, rd)
		done <- buf.String()
	}()
	defer func() { os.Stderr = orig }()
	fn()
	_ = wr.Close()
	os.Stderr = orig
	return <-done
}
