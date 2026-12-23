package migration

import "errors"

// errNoSize is what getAvailableDiskSpace returns for a filesystem that
// reports no size, as a FUSE mount whose filesystem doesn't answer statfs
// does: libfuse then reports 0 blocks, 0 of them free (#2800 review). Its
// free space isn't known, so migrate warns and extracts with no byte limit,
// as where the free space can't be read at all, rather than take it as full:
// v0.54.0 extracted there.
var errNoSize = errors.New("the filesystem reports no size, so its free space isn't known")
