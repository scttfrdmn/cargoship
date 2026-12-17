//go:build !windows

package manifest

import (
	"io"
	"os"
)

// makesShortNames reports whether the volume under destDir, which root
// holds, gives a file it creates an 8.3 short name (#2071): false, as only a
// restore on Windows looks for them, and nothing is assumed.
func makesShortNames(_ *os.Root, _ string, _ io.Writer) (makes bool, assumed error) {
	return false, nil
}

// aliasedAtWrite is the refusal of a write of rel, as its file is
// published, through a name another file's 8.3 short name opens (#2105
// item 4): nil, as only a restore on Windows looks for them. A FAT volume
// mounted on Linux or macOS finds a file by its short name too, which no
// restore there checks (#2105 item 1, unverified).
func aliasedAtWrite(_ *os.Root, _ string) error {
	return nil
}
