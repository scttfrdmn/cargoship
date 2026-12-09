package cmd

import (
	"fmt"
	"path"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// rootDetourPrefix refuses prefix, the destination prefix of a command that
// writes an upload, when it names the bucket root by a detour: it isn't
// empty, and path.Join cleans it to the root, as it does ".", "x/.." and
// "x/y/../.." (#2095 item 4). what and given say how the command was given
// it (DESTINATION and its URL, or --prefix and its value), and root how the
// command takes the bucket root itself.
//
// A direct upload before #2052 path.Join-ed the prefix into each file's key,
// so under such a prefix it stored the files at the bucket root's keys,
// uploads/<id>/files/…, apart from its manifest under x/../uploads/<id>/.
// Nothing tells such a file from a bucket-root upload's, so it can't be read
// back (manifest.cleanedPrefix). Such a prefix is almost certainly a
// mistake. A prefix that cleans to another one (x//y, x/../y), or above the
// root (.., x/../..), is still taken as typed, as S3 keys it.
func rootDetourPrefix(what, given, prefix, root string) error {
	p := manifest.NormalizePrefix(prefix)
	if p == "" || path.Clean(p) != "." {
		return nil
	}
	return fmt.Errorf("%w: %s %q names the bucket root by a detour: its prefix %q cleans to the root (#2095). "+
		"For the bucket root, use %s; otherwise, give the prefix you meant", ErrUsage, what, given, p, root)
}
