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
		"s3://b/fleet/w1":        "#1610",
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

	// init builds the writer's policy before it writes the bundle, and a
	// bucket name with a metacharacter widens it as a base would: that is a
	// usage error too (#1662 review), as in iam-policy.
	out, err = runGhostship(t, "init", "s3://bk*/nas", "--writer-id", "lab1", "--public-key", pub,
		"--out", filepath.Join(t.TempDir(), "bundle"))
	if err == nil {
		t.Fatalf("init accepted the bucket bk*:\n%s", out)
	}
	if code := ExitCode(err); code != ExitUsage {
		t.Errorf("init s3://bk*/nas: exit code %d, want %d (usage): %v", code, ExitUsage, err)
	}

	// #1662 review: --kms-key-arn goes into the policy as given, so key/*
	// granted kms:GenerateDataKey and kms:Decrypt on every key in the account.
	const wildKey = "arn:aws:kms:us-east-1:123456789012:key/*"
	for name, args := range map[string][]string{
		"iam-policy": {"iam-policy", "s3://b/nas", "--writer-id", "x", "--data-under-base", "--write-only", "--kms-key-arn", wildKey},
		"init": {"init", "s3://b/nas", "--writer-id", "lab1", "--public-key", pub, "--kms-key-arn", wildKey,
			"--out", filepath.Join(t.TempDir(), "bundle")},
	} {
		out, err := runGhostship(t, args...)
		if err == nil {
			t.Errorf("%s accepted --kms-key-arn %s:\n%s", name, wildKey, out)
			continue
		}
		if code := ExitCode(err); code != ExitUsage {
			t.Errorf("%s --kms-key-arn %s: exit code %d, want %d (usage): %v", name, wildKey, code, ExitUsage, err)
		}
	}
}

// TestGhostship_AcceptsABaseEndingInFleet: only a fleet segment followed by
// another is refused (#1610). A base that ends in one, s3://corp/fleet, is no
// writer's control prefix, and an agent deployed on v0.51 at
// `ghostship run --config-url s3://corp/fleet` must still start after the
// upgrade, so init, sign-config, iam-policy and run take it.
func TestGhostship_AcceptsABaseEndingInFleet(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")
	keyDir := t.TempDir()
	if out, err := runGhostship(t, "config-keygen", "--out", keyDir); err != nil {
		t.Fatalf("config-keygen: %v\n%s", err, out)
	}
	pub := filepath.Join(keyDir, "config-signing-public.pem")
	priv := filepath.Join(keyDir, "config-signing-private.pem")
	cfg := writeTypoBox(t, "id: lab1\nversion: 1\ns3_config:\n  bucket: corp\nwatch_paths:\n  - path: /data\n")

	for name, args := range map[string][]string{
		"init":        {"init", "s3://corp/fleet", "--writer-id", "lab1", "--public-key", pub, "--out", filepath.Join(t.TempDir(), "bundle")},
		"sign-config": {"sign-config", cfg, "--key", priv, "--config-url", "s3://corp/fleet"},
		"iam-policy":  {"iam-policy", "s3://corp/fleet", "--writer-id", "lab1", "--data-under-base", "--write-only"},
	} {
		if out, err := runGhostship(t, args...); err != nil {
			t.Errorf("%s refused the fleet base s3://corp/fleet: %v\n%s", name, err, out)
		}
	}
	// run gets past the base to its first S3 request, which fails here.
	_, err := runGhostship(t, "run", "--config-url", "s3://corp/fleet", "--public-key", pub, "--writer-id", "lab1",
		"--once", "--ignore-budget")
	if err == nil || ExitCode(err) == ExitUsage || strings.Contains(err.Error(), "#1610") {
		t.Errorf("run --config-url s3://corp/fleet: %v, want it past the base check", err)
	}
}
