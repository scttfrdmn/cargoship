//go:build !unix && !windows

package config

import "os"

// untrustedConfig says why the config file p in the working directory must
// not be read (#2709): on a platform with neither POSIX file ownership nor
// Windows owner SIDs, CargoShip can't tell who owns it, so it reads none.
func untrustedConfig(_ string, _ os.FileInfo) string {
	return "CargoShip can't tell who owns it on this platform"
}
