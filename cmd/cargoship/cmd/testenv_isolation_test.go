package cmd

import (
	"os"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/testenv"
)

// sharedDataHome is the XDG_DATA_HOME that testenv.Isolate sets for the whole
// test binary, and so for every test that doesn't set its own.
var sharedDataHome string

// Isolate HOME, the XDG dirs and the AWS config before any test (or TestMain)
// runs, so the suite never writes the developer's real ~/.cargoship* files or
// reaches a real AWS profile (#1048).
func init() {
	testenv.Isolate()
	sharedDataHome = os.Getenv("XDG_DATA_HOME")
}

// isolateDataHome gives t a data directory of its own, and with it a default
// budget store, upload history and restore jobs of its own, unless t already
// has one. The test binary's is every test's: under it a test reads the
// budgets and uploads of every test before it, and records into them (#1931).
func isolateDataHome(t *testing.T) {
	t.Helper()
	if os.Getenv("XDG_DATA_HOME") == sharedDataHome {
		t.Setenv("XDG_DATA_HOME", t.TempDir())
	}
}
