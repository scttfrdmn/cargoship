package cmd

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestGhostship_RefusesANestedOrWildcardFleetBase pins #1610 and #1613
// (item 4). A fleet base with a fleet segment, s3://B/nas/fleet/w1, sits
// inside fleet nas's control prefix for writer w1, which that writer can read.
// A base with an IAM metacharacter, s3://B/team*, puts a wildcard into the
// writer's policy, which then also grants fleet teamB's writer of the same
// name. init, sign-config, run --config-url and iam-policy refuse both, exit
// 2, before any AWS call; iam-policy without a writer id refuses the
// metacharacter too.
func TestGhostship_RefusesANestedOrWildcardFleetBase(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1") // a command that got past the check must not reach AWS
	keyDir := t.TempDir()
	if out, err := runGhostship(t, "config-keygen", "--out", keyDir); err != nil {
		t.Fatalf("config-keygen: %v\n%s", err, out)
	}
	pub := filepath.Join(keyDir, "config-signing-public.pem")
	priv := filepath.Join(keyDir, "config-signing-private.pem")
	cfg := writeTypoBox(t, "id: lab1\nversion: 1\ns3_config:\n  bucket: b\nwatch_paths:\n  - path: /data\n")

	for base, issue := range map[string]string{
		"s3://b/nas/fleet/w1":    "#1610",
		"s3://b/fleet":           "#1610",
		"s3://b/team*":           "#1613",
		"s3://b/a/${aws:userid}": "#1613",
	} {
		for name, args := range map[string][]string{
			"init":        {"init", base, "--writer-id", "lab1", "--public-key", pub, "--out", filepath.Join(t.TempDir(), "bundle")},
			"sign-config": {"sign-config", cfg, "--key", priv, "--config-url", base},
			"run":         {"run", "--config-url", base, "--public-key", pub, "--writer-id", "lab1", "--once", "--ignore-budget"},
			"iam-policy":  {"iam-policy", base, "--writer-id", "x", "--data-under-base", "--write-only"},
		} {
			t.Run(name+" "+base, func(t *testing.T) {
				out, err := runGhostship(t, args...)
				if err == nil {
					t.Fatalf("%s accepted the fleet base %s:\n%s", name, base, out)
				}
				if code := ExitCode(err); code != ExitUsage {
					t.Errorf("exit code %d, want %d (usage): %v", code, ExitUsage, err)
				}
				if !strings.Contains(err.Error(), issue) {
					t.Errorf("error does not cite %s: %v", issue, err)
				}
			})
		}
	}

	// Without a writer id, iam-policy scopes the policy to the base itself.
	out, err := runGhostship(t, "iam-policy", "s3://b/team*")
	if err == nil {
		t.Fatalf("iam-policy accepted the base s3://b/team* without a writer id:\n%s", out)
	}
	if code := ExitCode(err); code != ExitUsage {
		t.Errorf("iam-policy s3://b/team*: exit code %d, want %d (usage): %v", code, ExitUsage, err)
	}
}
