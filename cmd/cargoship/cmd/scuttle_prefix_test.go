package cmd

import (
	"bytes"
	"strings"
	"testing"
)

// TestScuttlePrefix pins #920: --prefix backup also matched backup-2024/...
func TestScuttlePrefix(t *testing.T) {
	for in, want := range map[string]string{"": "", "backup": "backup/", "backup/": "backup/", "a/b": "a/b/"} {
		if got := scuttlePrefix(in); got != want {
			t.Errorf("scuttlePrefix(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestScuttle_RefusesAPositionalArgument pins #1645. scuttle set no cobra
// Args, so cobra's legacyArgs accepted any positional on the leaf command:
// `scuttle --bucket B test-data/` ignored the prefix the user meant and
// targeted the whole bucket. A positional is now a usage error, exit 2,
// before any AWS call.
func TestScuttle_RefusesAPositionalArgument(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1") // a command that got past the check must not reach AWS
	for _, args := range [][]string{
		{"--bucket", "b", "test-data/", "--dry-run"},
		{"--bucket", "b", "--prefix", "keep/", "test-data/", "--dry-run"},
		{"test-data/", "--bucket", "b", "--force"},
	} {
		cmd := NewScuttleCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		err := cmd.Execute()
		if err == nil {
			t.Errorf("scuttle %v accepted a positional argument:\n%s", args, out.String())
			continue
		}
		if code := ExitCode(err); code != ExitUsage {
			t.Errorf("scuttle %v: exit code %d, want %d (usage): %v", args, code, ExitUsage, err)
		}
		if !strings.Contains(err.Error(), "test-data/") {
			t.Errorf("scuttle %v: error does not name the stray argument: %v", args, err)
		}
	}
}

// TestScuttle_RefusesAnEmptyPrefix pins #2315. An explicitly empty --prefix
// was taken as no --prefix: it targeted every object in the bucket, so a
// script's `--prefix "$DATASET" --force` with DATASET unset deleted the whole
// bucket without asking. An empty --prefix is now a usage error, exit 2,
// before any AWS call; the whole bucket is still the target when --prefix is
// left off.
func TestScuttle_RefusesAnEmptyPrefix(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1") // a command that got past the check must not reach AWS
	for _, args := range [][]string{
		{"--bucket", "b", "--prefix", "", "--force"},
		{"--bucket", "b", "--prefix=", "--force"},
		{"--bucket", "b", "-p", "", "--dry-run"},
		{"--prefix", "", "--bucket", "b"},
	} {
		cmd := NewScuttleCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		err := cmd.Execute()
		if err == nil {
			t.Errorf("scuttle %q accepted an empty --prefix:\n%s", args, out.String())
			continue
		}
		if code := ExitCode(err); code != ExitUsage {
			t.Errorf("scuttle %q: exit code %d, want %d (usage): %v", args, code, ExitUsage, err)
		}
		for _, want := range []string{"--prefix is empty", "leave --prefix off"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("scuttle %q: error doesn't say %q: %v", args, want, err)
			}
		}
	}
}
