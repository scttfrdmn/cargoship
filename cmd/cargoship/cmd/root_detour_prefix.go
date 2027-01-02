package cmd

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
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
// A prefix that cleans to another one (x//y, x/../y) is canonicalPrefix's.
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

// canonicalPrefix refuses typed, the prefix of a command that writes under
// it, as typed, when it isn't its canonical spelling (manifest.CanonicalPrefix,
// #3167): x//y, /p, x/./y, x/../y, p//. what and given say how the command
// was given it, and spell how it takes the canonical spelling c. Such a
// prefix was stored as typed, or trimmed without a word, so one prefix had
// up to six spellings, each with its own keys. Run it after rootDetourPrefix,
// which refuses a prefix that cleans to the bucket root or above it with its
// own reason.
func canonicalPrefix(what, given, typed string, spell func(c string) string) error {
	if err := nonCanonicalPrefix(what, given, typed, spell); err != nil {
		return fmt.Errorf("%w: %w", ErrUsage, err)
	}
	return nil
}

// nonCanonicalPrefix is canonicalPrefix's refusal, without ErrUsage.
func nonCanonicalPrefix(what, given, typed string, spell func(c string) string) error {
	c, ok := manifest.CanonicalPrefix(typed)
	if ok {
		return nil
	}
	return fmt.Errorf("%s %q is not a canonical prefix: a prefix has no leading \"/\", no empty, \".\" or \"..\" "+
		"segment, and at most one trailing \"/\", so that it has one spelling; its canonical spelling is %s (#3167)",
		what, given, spell(c))
}

// urlPrefixAsTyped returns the prefix of url, s3://BUCKET/PREFIX, as typed:
// what follows the bucket's "/", "" when there is none.
func urlPrefixAsTyped(url string) string {
	_, typed, _ := strings.Cut(strings.TrimPrefix(url, "s3://"), "/")
	return typed
}

// canonicalURLPrefix is canonicalPrefix of url, s3://BUCKET/PREFIX, given as
// what: it names the canonical spelling as s3://BUCKET/PREFIX.
func canonicalURLPrefix(what, url, bucket string) error {
	return canonicalPrefix(what, url, urlPrefixAsTyped(url), func(c string) string { return bucketURL(bucket, c) })
}

// writtenURLPrefix refuses key, the prefix of url, s3://BUCKET/PREFIX, that a
// command writes under, when it cleans to the bucket root or above it
// (rootDetourPrefix, #2095 item 4), or isn't canonical (canonicalURLPrefix,
// #3167).
func writtenURLPrefix(what, url, bucket, key string) error {
	if err := rootDetourPrefix(what, url, key, "s3://"+bucket); err != nil {
		return err
	}
	return canonicalURLPrefix(what, url, bucket)
}

// refuseCreatePrefix refuses create upload's --prefix when it cleans to the
// bucket root or above it (rootDetourPrefix, #2095 item 4), or isn't
// canonical (#3167): "--prefix /p" and "--prefix x//y" are refused.
func refuseCreatePrefix(prefix string) error {
	if err := rootDetourPrefix("--prefix", prefix, prefix, "no --prefix"); err != nil {
		return err
	}
	return canonicalPrefix("--prefix", prefix, prefix, func(c string) string {
		if c == "" {
			return "no --prefix"
		}
		return "--prefix " + c
	})
}

// bucketURL returns s3://bucket/prefix, s3://bucket for the bucket root.
func bucketURL(bucket, prefix string) string {
	if prefix == "" {
		return "s3://" + bucket
	}
	return "s3://" + bucket + "/" + prefix
}

// writerBasePrefix refuses prefix, the prefix of upload's DESTINATION
// destination in bucket, when writer id writerID is to be folded into it and
// it has a "." or ".." segment (#2107 review). pipeline.WriterPrefix
// path.Join-s the writer's segment to it, which resolves those segments, so
// s3://b/x/../y stored under y/writers/<id>/, another prefix than the one
// typed. sync --writer-id refuses such a URL, as a fleet base
// (fleet.CleanBase, #1611), and upload now does too, by the same rule. The
// error names where the upload would have gone, and the destination that
// names it. A prefix that cleans to the bucket root, or above it, is
// rootDetourPrefix's.
func writerBasePrefix(destination, bucket, prefix, writerID string) error {
	if _, err := fleet.CleanBase(prefix); err == nil {
		return nil
	}
	seg := "."
	if slices.Contains(strings.Split(prefix, "/"), "..") {
		seg = ".."
	}
	return fmt.Errorf("%w: DESTINATION %q has a %q segment, which a writer id's prefix can't take: the upload's prefix "+
		"joins writers/<id>/ to it with path.Join, which resolves the segment, so the upload would be stored under %s/, "+
		"not under the prefix as typed (#2095). Give the destination without it: s3://%s/%s",
		ErrUsage, destination, seg, pipeline.WriterPrefix(prefix, writerID), bucket, path.Clean(prefix))
}
