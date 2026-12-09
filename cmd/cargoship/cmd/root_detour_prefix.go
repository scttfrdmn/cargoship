package cmd

import (
	"fmt"
	"path"
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// rootDetourPrefix refuses prefix, the destination prefix of a command that
// writes an upload, when path.Join cleans it to the bucket root or above it.
// what and given say how the command was given it (DESTINATION and its URL,
// or --prefix and its value), and root how the command takes the bucket root
// itself.
//
// A prefix that isn't empty and cleans to the root, as ".", "x/.." and
// "x/y/../.." do, names the root by a detour (#2095 item 4). A direct upload
// before #2052 path.Join-ed the prefix into each file's key, so under such a
// prefix it stored the files at the bucket root's keys, uploads/<id>/files/…,
// apart from its manifest under x/../uploads/<id>/. Nothing tells such a file
// from a bucket-root upload's, so it can't be read back
// (manifest.cleanedPrefix). Such a prefix is almost certainly a mistake.
//
// A prefix that cleans above the root, as "..", "../x" and "x/../.." do,
// gives each key of the upload ".." segments that outnumber the segments
// before them. AWS documents such a key as invalid for every request
// ("Naming Amazon S3 objects", the object key naming guidelines), so the
// upload would fail at its first write, after scanning and pricing the
// source (#2107 review).
//
// A prefix that cleans to another one (x//y, x/../y) is taken as typed, as S3
// keys it.
func rootDetourPrefix(what, given, prefix, root string) error {
	p := manifest.NormalizePrefix(prefix)
	if p == "" {
		return nil
	}
	switch c := path.Clean(p); {
	case c == ".":
		return fmt.Errorf("%w: %s %q names the bucket root by a detour: its prefix %q cleans to the root (#2095). "+
			"For the bucket root, use %s; otherwise, give the prefix you meant", ErrUsage, what, given, p, root)
	case c == ".." || strings.HasPrefix(c, "../"):
		return fmt.Errorf("%w: %s %q climbs above the bucket root: its prefix %q cleans to %q (#2095). "+
			"AWS documents a key whose \"..\" segments outnumber the segments before them as invalid, "+
			"so S3 would refuse every object of the upload; give the prefix you meant", ErrUsage, what, given, p, c)
	}
	return nil
}

// writerBasePrefix refuses prefix, upload's destination prefix, when a
// writer id is to be folded into it and it has a "." or ".." segment
// (#2107 review). pipeline.WriterPrefix path.Join-s the writer's segment to
// it, which resolves those segments, so s3://b/x/../y stored under
// y/writers/<id>/, another prefix than the one typed. sync --writer-id
// refuses such a URL as a fleet base (#1611), and upload now does too, for
// the same reason.
func writerBasePrefix(destination, prefix string) error {
	if _, err := fleet.CleanBase(prefix); err != nil {
		return fmt.Errorf("%w: DESTINATION %q, with a writer id: %w", ErrUsage, destination, err)
	}
	return nil
}
