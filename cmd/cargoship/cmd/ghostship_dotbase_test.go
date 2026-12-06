package cmd

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

// dotBases are fleet bases whose meaning depends on who reads them: S3 keys
// are literal, but the fleet's prefixes are built with path.Join, which
// resolves "." and "..". The first three clean to the bucket root.
var dotBases = []string{"s3://b/.", "s3://b/a/..", "s3://b/./", "s3://b/a/../c", "s3://b/./a", "s3://b/../a"}

// TestGhostshipScuttle_PurgeRefusesADotBase pins #1611. The #920 guard
// refused an empty --purge-data base by its raw string, so s3://B/. and
// s3://B/a/.. passed it, and fleetPurgePrefixes' path.Join cleaned them to
// the bucket root: the purge deleted the bucket-root writers/<id>/ and
// fleet/<id>/ the guard exists to protect. It now exits 2 before any AWS call.
func TestGhostshipScuttle_PurgeRefusesADotBase(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1") // a command that got past the check must not reach AWS
	for _, url := range dotBases {
		t.Run(url, func(t *testing.T) {
			out, err := runGhostship(t, "scuttle", "nas-1", "--purge-data", url, "--yes")
			if err == nil {
				t.Fatalf("scuttle accepted the --purge-data base %s:\n%s", url, out)
			}
			if code := ExitCode(err); code != ExitUsage {
				t.Errorf("exit code %d, want %d (usage): %v", code, ExitUsage, err)
			}
			if !strings.Contains(err.Error(), "#1611") {
				t.Errorf("error does not explain the dot segment: %v", err)
			}
			if strings.Contains(out, "Revoked") {
				t.Errorf("the IAM identity was revoked before the base was checked:\n%s", out)
			}
		})
	}
}

// TestFleetCommands_RefuseADotBase pins #1611's other half: every ghostship
// and fleet command that builds prefixes from a fleet base parses it the one
// way, so none of them reads s3://B/a/.. as the bucket root while the others
// read it as typed. init, sign-config and iam-policy wrote a bundle, a
// signature or a policy for the bucket root's fleet/<id>/.
func TestFleetCommands_RefuseADotBase(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")
	keyDir := t.TempDir()
	if out, err := runGhostship(t, "config-keygen", "--out", keyDir); err != nil {
		t.Fatalf("config-keygen: %v\n%s", err, out)
	}
	pub := filepath.Join(keyDir, "config-signing-public.pem")
	priv := filepath.Join(keyDir, "config-signing-private.pem")
	cfg := writeTypoBox(t, "id: lab1\nversion: 1\ns3_config:\n  bucket: b\nwatch_paths:\n  - path: /data\n")
	src := t.TempDir()

	for _, base := range []string{"s3://b/a/..", "s3://b/."} {
		for name, args := range map[string][]string{
			"ghostship init":        {"init", base, "--writer-id", "lab1", "--public-key", pub, "--out", filepath.Join(t.TempDir(), "bundle")},
			"ghostship sign-config": {"sign-config", cfg, "--key", priv, "--config-url", base},
			"ghostship run --config-url": {"run", "--config-url", base, "--public-key", pub, "--writer-id", "lab1",
				"--once", "--ignore-budget"},
			"ghostship run SOURCE_DIR S3_URL": {"run", src, base, "--writer-id", "lab1", "--once", "--ignore-budget"},
			"ghostship iam-policy":            {"iam-policy", base, "--writer-id", "lab1"},
			"fleet status":                    {"status", base},
			"fleet monitor":                   {"monitor", base, "--once"},
			"fleet lock-status":               {"lock-status", base},
		} {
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
				if !strings.Contains(err.Error(), "#1611") {
					t.Errorf("error does not explain the dot segment: %v", err)
				}
			})
		}
	}
}

// TestGhostshipRun_FlagModeRefusesAWritersSegment pins the flag-mode half of
// #1424 (#1610): `ghostship run SOURCE_DIR S3_URL` never called ValidateBase,
// so it accepted a base the --config-url form refuses. It now parses S3_URL
// as every fleet command parses its base.
func TestGhostshipRun_FlagModeRefusesAWritersSegment(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")
	out, err := runGhostship(t, "run", t.TempDir(), "s3://b/a/writers", "--writer-id", "lab1", "--once", "--ignore-budget")
	if err == nil {
		t.Fatalf("run accepted the fleet base s3://b/a/writers:\n%s", out)
	}
	if code := ExitCode(err); code != ExitUsage {
		t.Errorf("exit code %d, want %d (usage): %v", code, ExitUsage, err)
	}
	if !strings.Contains(err.Error(), "#1424") {
		t.Errorf("error does not explain the writers segment: %v", err)
	}
}

// runFleetCmd executes the fleet command tree with args, returning combined
// output.
func runFleetCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := NewFleetCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	err := cmd.Execute()
	return out.String(), err
}
