//go:build !unix && !windows

package config

import "os"

// cwdOpenFlags are the flags the search opens a config file in the working
// directory with.
const cwdOpenFlags = os.O_RDONLY

// noFollowFlag is the flag the search adds to cwdOpenFlags to open a config
// file in the working directory that isn't a symbolic link: none here.
const noFollowFlag = 0

// linkReason says why the symbolic link p in the working directory must not
// be followed (#2709 review): CargoShip can't tell who owns it here.
func linkReason(_ string, _ os.FileInfo) string {
	return "it is a symbolic link, and CargoShip can't tell who owns it on this platform"
}

// untrustedPath is untrustedConfig of the config file p in the working
// directory, which the search couldn't open (#2709 review).
func untrustedPath(_ string, _ os.FileInfo) string {
	return "CargoShip can't tell who owns it on this platform"
}

// rootTookReason is "": CargoShip can't tell a file's owner here (#2709
// review round 9, 3).
func rootTookReason(_ string, _, _ os.FileInfo, _ int) string {
	return ""
}

// hardLinks is how many hard links a file has: 1, as CargoShip can't count
// them here.
func hardLinks(_ string, _ os.FileInfo) uint64 {
	return 1
}

// untrustedConfig says why the config file f in the working directory must
// not be read (#2709): on a platform with neither POSIX file ownership nor
// Windows owner SIDs, CargoShip can't tell who owns it, so it reads none.
func untrustedConfig(_ *os.File, _ os.FileInfo) string {
	return "CargoShip can't tell who owns it on this platform"
}

// keepOwner gives the file writeFileAtomic renames into place the owner of
// the one it replaces, under sudo (#2709 review round 7, 2), where a file has
// a uid: not here.
func keepOwner(_, _ string, _ os.FileInfo, _ int, _ func(name string, uid, gid int) error) (string, error) {
	return "", nil
}

// sharedDirReason says why others can create entries in dir, the directory
// of the config file config --edit opens (#2765): never here, where
// CargoShip can't tell who can.
func sharedDirReason(_ string) string { return "" }

// sharedEditDir is the directory others can create entries in that config
// --edit's path resolves through (#2765): none here, where CargoShip
// can't tell who can (the #2791 review, round 3, finding 1).
func sharedEditDir(_ string) (file, dir string, link bool, why string) { return "", "", false, "" }
