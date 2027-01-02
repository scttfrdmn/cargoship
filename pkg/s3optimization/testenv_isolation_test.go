package s3optimization

import "github.com/scttfrdmn/cargoship/internal/testenv"

// Isolate HOME, the XDG dirs and the AWS config, and block the network,
// before any test (or TestMain) runs, so the suite never writes the
// developer's real ~/.cargoship* files, reaches a real AWS profile or sends a
// request off the machine (#1048, #3235).
func init() { testenv.Isolate() }
