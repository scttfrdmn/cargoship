package cmd

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestFleetCommands_ABaseRefusalIsNotAnInvalidURL pins two review findings on
// #1611. A base the fleet layout refuses (a "writers" segment, #1424, or a dot
// segment, #1611) is in a valid S3 URL, but the error called it an "invalid S3
// URL" or an "invalid --config-url": it now names the fleet base. And
// `ghostship run` loaded AWS config, which can look the bucket's region up,
// before it checked the base in either mode, so a base that exits 2 could make
// a network call, or exit 1 first on a broken profile.
func TestFleetCommands_ABaseRefusalIsNotAnInvalidURL(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")
	// Loading AWS config fails, so a command that loads it before it checks
	// the base exits 1 here.
	t.Setenv("AWS_PROFILE", "cargoship-test-no-such-profile")
	keyDir := t.TempDir()
	if out, err := runGhostship(t, "config-keygen", "--out", keyDir); err != nil {
		t.Fatalf("config-keygen: %v\n%s", err, out)
	}
	pub := filepath.Join(keyDir, "config-signing-public.pem")
	priv := filepath.Join(keyDir, "config-signing-private.pem")
	cfg := writeTypoBox(t, "id: lab1\nversion: 1\ns3_config:\n  bucket: b\nwatch_paths:\n  - path: /data\n")
	src := t.TempDir()

	ghostship := func(base string) map[string][]string {
		return map[string][]string{
			"ghostship init":        {"init", base, "--writer-id", "lab1", "--public-key", pub, "--out", filepath.Join(t.TempDir(), "bundle")},
			"ghostship sign-config": {"sign-config", cfg, "--key", priv, "--config-url", base},
			"ghostship run --config-url": {"run", "--config-url", base, "--public-key", pub, "--writer-id", "lab1",
				"--once", "--ignore-budget"},
			"ghostship run SOURCE_DIR S3_URL": {"run", src, base, "--writer-id", "lab1", "--once", "--ignore-budget"},
			"ghostship iam-policy":            {"iam-policy", base, "--writer-id", "lab1"},
		}
	}
	cases := map[string]map[string][]string{"s3://b/a/writers": ghostship("s3://b/a/writers")}
	dot := ghostship("s3://b/a/..")
	dot["ghostship scuttle --purge-data"] = []string{"scuttle", "lab1", "--purge-data", "s3://b/a/..", "--yes"}
	dot["fleet status"] = []string{"status", "s3://b/a/.."}
	dot["fleet monitor"] = []string{"monitor", "s3://b/a/..", "--once"}
	dot["fleet lock-status"] = []string{"lock-status", "s3://b/a/.."}
	cases["s3://b/a/.."] = dot

	for base, commands := range cases {
		for name, args := range commands {
			t.Run(name+" "+base, func(t *testing.T) {
				var out string
				var err error
				if strings.HasPrefix(name, "fleet ") {
					out, err = runFleetCmd(t, args...)
				} else {
					out, err = runGhostship(t, args...)
				}
				if err == nil {
					t.Fatalf("%s accepted the fleet base %s:\n%s", name, base, out)
				}
				if code := ExitCode(err); code != ExitUsage {
					t.Errorf("exit code %d, want %d (usage): %v", code, ExitUsage, err)
				}
				msg := err.Error()
				for _, wrong := range []string{"invalid S3 URL", "invalid --config-url", "invalid S3 target", "invalid --purge-data"} {
					if strings.Contains(msg, wrong) {
						t.Errorf("a valid URL whose base is refused is reported as %q: %v", wrong, err)
					}
				}
				if !strings.Contains(msg, "fleet base ") {
					t.Errorf("the error doesn't name the fleet base: %v", err)
				}
			})
		}
	}
}

// TestCleanBaseHint_DoesNotSuggestTheBucketRoot: scuttle --purge-data refuses
// the bucket root, so the dot-segment refusal mustn't suggest it there (#1611
// review).
func TestCleanBaseHint_DoesNotSuggestTheBucketRoot(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")
	_, err := runGhostship(t, "scuttle", "lab1", "--purge-data", "s3://b/.", "--yes")
	if err == nil {
		t.Fatal("scuttle accepted the --purge-data base s3://b/.")
	}
	if strings.Contains(err.Error(), "s3://BUCKET for the bucket root") {
		t.Errorf("the refusal suggests the bucket root, which --purge-data refuses: %v", err)
	}
}
