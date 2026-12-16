//go:build integration && !linux

package cmd

import "testing"

// mkdirCheckIsDefinite2146 reports whether a dry run's check that a
// directory can be made in dir is mkdir's own (the #2448 review, round 3,
// N1b): only on Linux, with faccessat2, is it.
func mkdirCheckIsDefinite2146(t *testing.T, _ string) bool {
	t.Helper()
	return false
}
