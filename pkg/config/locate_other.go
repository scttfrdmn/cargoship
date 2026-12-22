//go:build !unix && !windows

package config

import "os"

// cwdOpenFlags are the flags the search opens a config file in the working
// directory with.
const cwdOpenFlags = os.O_RDONLY

// untrustedConfig says why the config file f in the working directory must
// not be read (#2709): on a platform with neither POSIX file ownership nor
// Windows owner SIDs, CargoShip can't tell who owns it, so it reads none.
func untrustedConfig(_ *os.File, _ os.FileInfo) string {
	return "CargoShip can't tell who owns it on this platform"
}
