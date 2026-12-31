package config

import (
	"os"
	"path/filepath"
	"testing"
)

// TestManager_LoadConfig_EnvironmentSetsNoKey pins #1256: no config key is
// settable from the environment, as the docs say. The Manager's leftover
// SetEnvPrefix("CARGOSHIP") + AutomaticEnv() made every key settable by an
// env var named after it, "CARGOSHIP_AWS.REGION" for aws.region, which beat
// the config file.
func TestManager_LoadConfig_EnvironmentSetsNoKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cargoship.yaml")
	if err := os.WriteFile(path, []byte(floored("aws:\n  region: us-west-2\n  max_retries: 5\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CARGOSHIP_AWS.REGION", "eu-west-1")
	t.Setenv("CARGOSHIP_AWS.MAX_RETRIES", "9")

	m := NewManager()
	if err := m.LoadConfig(path); err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got := m.GetConfig().AWS; got.Region != "us-west-2" || got.MaxRetries != 5 {
		t.Errorf("aws.region/max_retries = %q/%d, want the file's us-west-2/5: an environment variable set a config key",
			got.Region, got.MaxRetries)
	}
}
