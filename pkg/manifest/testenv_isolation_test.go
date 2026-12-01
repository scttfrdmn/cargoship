package manifest

import "github.com/scttfrdmn/cargoship/internal/testenv"

// Isolate HOME, the XDG dirs, the AWS config and git's repository variables
// before any test (or TestMain) runs. This package's git tests are the ones a
// GIT_DIR exported by the pre-commit hook pointed at the developer's checkout
// (#384, #1255); gitEnv strips it for each call, and this clears it for the
// whole binary.
func init() { testenv.Isolate() }
