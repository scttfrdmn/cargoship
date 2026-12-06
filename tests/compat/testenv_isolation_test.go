//go:build compat

package compat

import "github.com/scttfrdmn/cargoship/internal/testenv"

// Isolate HOME, the XDG dirs and the AWS config before any test (or TestMain)
// runs. The released and current cargoship binaries these tests spawn inherit
// the environment, so they never read or write the developer's real
// ~/.cargoship* files or AWS profile (#1048). Each test also gives its
// binaries a home of their own (budgetStore.env).
func init() { testenv.Isolate() }
