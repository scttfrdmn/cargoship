package cmd

import (
	"bytes"
	"strings"
	"testing"
)

// TestSync_WriterIDRefusesALayoutBase pins the sync half of #1611 (and
// #1424). `cargoship sync SRC s3://B/BASE --writer-id ID` writes under
// BASE/writers/ID/, as `ghostship run SOURCE_DIR S3_URL` does, but never
// checked the base the way ghostship does: a base with a writers segment puts
// every writer's control prefix inside a writer's data prefix. It exits 2
// before any AWS call. Without a writer id the URL is a plain prefix, so it
// isn't checked.
func TestSync_WriterIDRefusesALayoutBase(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1") // a sync that got past the check must not reach AWS
	src := t.TempDir()
	for base, issue := range map[string]string{
		"s3://b/writers":     "#1424",
		"s3://b/a/writers/x": "#1424",
		// #1683 review: ghostship reads a base through fleet.CleanBase
		// (#1658), which refuses these. sync resolved them: s3://b/a/.. wrote
		// to the bucket root's writers/lab1/, which --config-url agents of
		// every fleet in the bucket share.
		"s3://b/a/..":   "#1611",
		"s3://b/./nas":  "#1611",
		"s3://b/nas/..": "#1611",
	} {
		t.Run(base, func(t *testing.T) {
			c := NewSyncCmd()
			var out bytes.Buffer
			c.SetOut(&out)
			c.SetErr(&out)
			c.SetArgs([]string{src, base, "--writer-id", "lab1", "--ignore-budget"})
			c.SilenceUsage, c.SilenceErrors = true, true
			err := c.Execute()
			if err == nil {
				t.Fatalf("sync --writer-id accepted the fleet base %s:\n%s", base, out.String())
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
