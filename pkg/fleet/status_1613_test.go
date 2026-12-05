package fleet

import "testing"

// TestHealthy_ConfigError pins #1613 (item 1): a writer whose last config
// pull was refused runs the last config it adopted, which fleet monitor
// alerts on (#1420), so it isn't healthy, whatever its sources say.
func TestHealthy_ConfigError(t *testing.T) {
	ok := []SourceStatus{{Path: "/data", OK: true}}
	if !(WriterStatus{Sources: ok}).Healthy() {
		t.Fatal("a writer whose sources all succeeded is healthy")
	}
	if (WriterStatus{Sources: ok, ConfigError: "refusing config version 3: a rollback"}).Healthy() {
		t.Error("a writer with a config_error is healthy")
	}
}
