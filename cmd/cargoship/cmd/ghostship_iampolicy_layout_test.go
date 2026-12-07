package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// policyResources returns each statement's Resource, by Sid: one ARN, or
// several joined with ",".
func policyResources(t *testing.T, policy []byte) map[string]string {
	t.Helper()
	var doc struct {
		Statement []struct {
			Sid      string
			Resource json.RawMessage
		}
	}
	require.NoError(t, json.Unmarshal(policy, &doc), string(policy))
	out := map[string]string{}
	for _, s := range doc.Statement {
		var one string
		if json.Unmarshal(s.Resource, &one) == nil {
			out[s.Sid] = one
			continue
		}
		var many []string
		require.NoError(t, json.Unmarshal(s.Resource, &many), string(s.Resource))
		out[s.Sid] = strings.Join(many, ",")
	}
	return out
}

// iamPolicyStdout runs `ghostship iam-policy ARGS...` and returns the policy.
func iamPolicyStdout(t *testing.T, args ...string) []byte {
	t.Helper()
	c := NewGhostshipCmd()
	var out, errb bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&errb)
	c.SetArgs(append([]string{"iam-policy"}, args...))
	require.NoError(t, c.Execute(), errb.String())
	return out.Bytes()
}

// TestGhostshipIAMPolicy_MatchesInit pins #997: iam-policy scoped the writer's
// data under the base (base/writers/<id>/), while a --config-url agent, the one
// init provisions, writes at the bucket root (writers/<id>/). A policy from
// iam-policy denied every data write such an agent made, and the fleet docs
// tell users to run exactly that.
func TestGhostshipIAMPolicy_MatchesInit(t *testing.T) {
	pinShellRegion(t) // the ARNs below are aws's
	keyDir := t.TempDir()
	_, err := runGhostship(t, "config-keygen", "--out", keyDir)
	require.NoError(t, err)
	bundle := filepath.Join(t.TempDir(), "bundle")
	const key = "arn:aws:kms:us-west-2:111122223333:key/abcd"
	_, err = runGhostship(t, "init", "s3://backups/nas", "--writer-id", "lab-nas-1", "--kms-key-arn", key,
		"--public-key", filepath.Join(keyDir, "config-signing-public.pem"), "--out", bundle)
	require.NoError(t, err)
	initPolicy, err := os.ReadFile(filepath.Join(bundle, "iam-policy.json"))
	require.NoError(t, err)

	// The write-only policy is byte-for-byte the bundle's.
	got := iamPolicyStdout(t, "s3://backups/nas", "--writer-id", "lab-nas-1", "--kms-key-arn", key, "--write-only")
	assert.JSONEq(t, string(initPolicy), string(got), "iam-policy --write-only must emit init's policy")

	// The read-back variant scopes the same prefixes.
	res := policyResources(t, iamPolicyStdout(t, "s3://backups/nas", "--writer-id", "lab-nas-1"))
	assert.Equal(t, "arn:aws:s3:::backups/writers/lab-nas-1/*", res["WriterObjectAccess"])
	assert.Equal(t, "arn:aws:s3:::backups/nas/fleet/lab-nas-1/config.yaml,arn:aws:s3:::backups/nas/fleet/lab-nas-1/config.yaml.sig",
		res["WriterConfigRead"]) // #1610: by exact key
}

// TestIAMPolicyDataPrefix covers the layouts iam-policy can scope (#997).
func TestIAMPolicyDataPrefix(t *testing.T) {
	pinShellRegion(t) // the ARNs below are aws's
	for _, tc := range []struct {
		name, prefix, writer string
		underBase            bool
		want                 string
	}{
		{"config-mode agent", "nas", "w1", false, "writers/w1"},
		{"sync or flag-mode agent", "nas", "w1", true, "nas/writers/w1"},
		{"bucket root", "", "w1", false, "writers/w1"},
		{"bucket root, under base", "", "w1", true, "writers/w1"},
		{"single writer", "nas", "", false, "nas"},
		{"single writer, under base", "nas", "", true, "nas"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, iamPolicyDataPrefix(tc.prefix, tc.writer, tc.underBase))
		})
	}

	res := policyResources(t, iamPolicyStdout(t, "s3://backups/nas", "--writer-id", "w1", "--data-under-base"))
	assert.Equal(t, "arn:aws:s3:::backups/nas/writers/w1/*", res["WriterObjectAccess"])
	assert.Equal(t, "arn:aws:s3:::backups/nas/fleet/w1/config.yaml,arn:aws:s3:::backups/nas/fleet/w1/config.yaml.sig",
		res["WriterConfigRead"]) // #1610: by exact key
}
