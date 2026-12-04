package cmd

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestGhostship_RefusesAWritersSegmentInTheFleetBase pins #1424. With the
// fleet base s3://B/writers, every writer's control prefix,
// writers/fleet/<id>/, is inside the write grant of the writer whose id is
// fleet (B/writers/fleet/*), so that writer could overwrite the others'
// config objects. A base below a writers/<id>/ prefix overlaps that writer's
// data the same way. init, sign-config, run --config-url and iam-policy now
// refuse such a base, exit 2, before any AWS call.
func TestGhostship_RefusesAWritersSegmentInTheFleetBase(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1") // a command that got past the check must not reach AWS
	keyDir := t.TempDir()
	if out, err := runGhostship(t, "config-keygen", "--out", keyDir); err != nil {
		t.Fatalf("config-keygen: %v\n%s", err, out)
	}
	pub := filepath.Join(keyDir, "config-signing-public.pem")
	priv := filepath.Join(keyDir, "config-signing-private.pem")
	cfg := writeTypoBox(t, "id: lab1\nversion: 1\ns3_config:\n  bucket: b\nwatch_paths:\n  - path: /data\n")

	for _, base := range []string{"s3://b/writers", "s3://b/writers/x", "s3://b/a/writers"} {
		for name, args := range map[string][]string{
			"init":        {"init", base, "--writer-id", "lab1", "--public-key", pub, "--out", filepath.Join(t.TempDir(), "bundle")},
			"sign-config": {"sign-config", cfg, "--key", priv, "--config-url", base},
			"run":         {"run", "--config-url", base, "--public-key", pub, "--writer-id", "lab1", "--once", "--ignore-budget"},
			"iam-policy":  {"iam-policy", base, "--writer-id", "lab1"},
		} {
			t.Run(name+" "+base, func(t *testing.T) {
				out, err := runGhostship(t, args...)
				if err == nil {
					t.Fatalf("%s accepted the fleet base %s:\n%s", name, base, out)
				}
				if code := ExitCode(err); code != ExitUsage {
					t.Errorf("exit code %d, want %d (usage): %v", code, ExitUsage, err)
				}
				if !strings.Contains(err.Error(), `"writers"`) || !strings.Contains(err.Error(), "#1424") {
					t.Errorf("error does not explain the writers segment: %v", err)
				}
			})
		}
	}
}

// TestGhostship_RefusesReservedWriterIDs pins #1424's other half: the writer
// ids fleet and writers name the control and data segments, so they are
// refused like any invalid writer id.
func TestGhostship_RefusesReservedWriterIDs(t *testing.T) {
	keyDir := t.TempDir()
	if out, err := runGhostship(t, "config-keygen", "--out", keyDir); err != nil {
		t.Fatalf("config-keygen: %v\n%s", err, out)
	}
	pub := filepath.Join(keyDir, "config-signing-public.pem")
	for _, id := range []string{"fleet", "writers"} {
		out, err := runGhostship(t, "init", "s3://b/nas", "--writer-id", id, "--public-key", pub,
			"--out", filepath.Join(t.TempDir(), "bundle"))
		if err == nil {
			t.Errorf("init accepted the writer id %q:\n%s", id, out)
			continue
		}
		if !strings.Contains(err.Error(), "reserved") {
			t.Errorf("writer id %q: error does not say it is reserved: %v", id, err)
		}
	}
}
