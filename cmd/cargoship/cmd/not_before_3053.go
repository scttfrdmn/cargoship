package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// replacedTime is the time a read by date (`restore --as-of`) of dataset
// datasetID counts replaced, the version a fleet cycle's full version of
// that dataset replaces, from, which the full version records as not_before
// when it is later than its own (#3053): as a read counts it over listed,
// every manifest the cycle listed, when it listed them (readCountedTime),
// and none when they don't hold it as a version of the dataset, as a read
// reaches nothing past a version that isn't stored (the #3089 review, rounds
// 1 and 7); else as rec, the manifest cache entry of replaced, records it;
// else replaced's own time, a lower bound, which note says, for the
// heartbeat.
func replacedTime(ctx context.Context, replaced *manifest.Manifest, datasetID string, listed []*manifest.Manifest,
	rec manifestcache.Recorded) (at time.Time, note string) {
	at = replaced.NewestCreatedAt()
	later := func(t time.Time) time.Time {
		if t.After(at) {
			return t
		}
		return at
	}
	switch {
	case listed != nil:
		// Over the members of the dataset, as a read counts it (the #3089
		// review, round 7); none when the listing doesn't hold it as one, as
		// when it isn't stored: a read counts the full version from its own
		// time.
		if t := readCountedTime(ctx, listed, replaced.UploadID, datasetID); !t.IsZero() {
			return later(t), ""
		}
		return time.Time{}, ""
	case !rec.EffectiveAt.IsZero():
		return later(rec.EffectiveAt), ""
	}
	recorded := "no time of upload " + replaced.UploadID
	if !at.IsZero() {
		recorded = "upload " + replaced.UploadID + "'s own time, " + at.UTC().Format(time.RFC3339) + ", a lower bound,"
	}
	return at, fmt.Sprintf("the full version records %s as the earliest time a read by date (--as-of) counts it "+
		"from: the manifest cache entry, written before v0.57.0, doesn't record the time of the versions upload %s "+
		"continues, which this writer can't read, and a read counts the full version from the latest of them while "+
		"they are stored (#3053)", recorded, replaced.UploadID)
}

// manifestListing lists the manifests under a destination and reads each
// final one, as a read by date lists and reads them
// (listUploadManifestSources): the manifests read, those that couldn't be,
// and the object each was read from, by upload ID.
type manifestListing func(context.Context) ([]*manifest.Manifest, []unreadableManifest,
	map[string]manifest.ManifestSource, error)

// listedReplacedTime is the time a read by date (`restore --as-of`) of
// dataset datasetID counts upload id, local's, from, which a full version of
// that dataset, of absPath, in place of it records as not_before when it is
// later than its own (#3053): as the read counts it, by EffectiveTimes over
// the dataset's members among the manifests list lists, read as the read
// reads them (readCountedTime: selectAsOf, resolveDatasetVersion), the same
// rule a fleet cycle records in its cache entry by (cacheEffective). The
// #3089 review, round 6: the time comes from the destination only, never
// from local, --prev-manifest's file, which nothing vouches for. Round 7:
// over the dataset's members only, as a read narrows to them.
//
// It is zero when the listing doesn't hold id as a version of the dataset,
// as one deleted or held rooted, which no lister walks, or a legacy one
// whose root is: a read counts nothing from it either. It
// is zero too when the destination can't be listed, or a manifest it lists
// can't be read, as by a write-only role, one without s3:ListBucket or
// kms:Decrypt, a disabled KMS key, a manifest that doesn't parse, or a 5xx:
// a read by date refuses then, and v0.56.0 recorded none. It says so on w:
// a read by date may count the full version from its own time, before the
// version it replaced, and what records the time.
//
// It refuses, as a read refuses the chain, a manifest of id's line, as the
// read walks it (ContinuesID), refused as a downgrade
// (manifest.ErrManifestDowngrade), or read from an encrypted manifest object
// but recording no manifest encryption (refuseUnclaimedSeal, #2363); and
// id's manifest plaintext where local records an encrypted one, which only
// this writer, with its copy, can tell (#1039).
func listedReplacedTime(ctx context.Context, w io.Writer, list manifestListing, local *manifest.Manifest,
	datasetID, absPath string) (time.Time, error) {
	id := local.UploadID
	refuse := func(err error) (time.Time, error) {
		return time.Time{}, fmt.Errorf("refusing to upload a full version of %s in place of upload %s: %w", absPath, id, err)
	}
	all, unreadable, sources, err := list(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(w, "⚠️  %s\n", termsafe.LineFor(w, noNotBefore(id, fmt.Sprintf("the destination's "+
			"manifests can't be listed (%v)", err), grantFor(err, "s3:ListBucket on the destination"))))
		return time.Time{}, nil
	}
	unread := make(map[string]error, len(unreadable))
	for _, u := range unreadable {
		unread[u.UploadID] = u.Err
	}
	byID := make(map[string]*manifest.Manifest, len(all))
	for _, m := range all {
		byID[m.UploadID] = m
	}
	var line []*manifest.Manifest
	seen := map[string]bool{}
	for next := id; next != "" && !seen[next]; {
		seen[next] = true
		if err := unread[next]; errors.Is(err, manifest.ErrManifestDowngrade) {
			return refuse(fmt.Errorf("read upload %s, of its line: %w", next, err))
		}
		m := byID[next]
		if m == nil {
			break // as EffectiveTimes stops
		}
		line = append(line, m)
		next = manifest.ContinuesID(m)
	}
	if len(unreadable) > 0 {
		grant := ""
		for _, u := range unreadable {
			if grant = grantFor(u.Err, ""); grant != "" {
				break
			}
		}
		_, _ = fmt.Fprintf(w, "⚠️  %s\n", termsafe.LineFor(w, noNotBefore(id, fmt.Sprintf("%d manifest(s) under the "+
			"destination can't be read: %s", len(unreadable), unreadableSummaryFor(w, unreadable)), grant)))
		return time.Time{}, nil
	}
	if len(line) == 0 {
		return time.Time{}, nil // not listed: a read counts the full version from its own time
	}
	if manifestSealed(local, nil) && !manifestSealed(line[0], sources) {
		return refuse(fmt.Errorf("%w: --prev-manifest records that upload %s's manifest is encrypted, and the one "+
			"stored for it is plaintext", manifest.ErrManifestDowngrade, id))
	}
	if err := refuseUnclaimedSeal(line, sources, chainRole{name: "upload " + id}); err != nil {
		return refuse(err)
	}
	return readCountedTime(ctx, all, id, datasetID), nil // over the dataset's members, as a read counts (round 7)
}

// noNotBefore says that a full version in place of upload replaced records
// no not_before, because of why, that a read by date may count it early,
// and what records it: grant, or, when "", the failure fixed (#3053, the
// #3089 review, round 6).
func noNotBefore(replaced, why, grant string) string {
	fix := "Fix that"
	if grant != "" {
		fix = "Grant " + grant
	}
	return fmt.Sprintf("This full version records no not_before, the time a read by date (--as-of) counts it from "+
		"once the version it replaces is gone: %s. A read by date may count it from its own time, before upload %s, "+
		"which it replaces, when its writer's clock was behind. %s so the next full version records it; `cargoship "+
		"dataset prune` and `cargoship delete` record it on this one when they remove upload %s (#3053)", why,
		replaced, fix, replaced)
}

// grantFor names the permission that err, a failure to list or read a
// destination's manifests, shows is missing: kms:Decrypt for an encrypted
// manifest KMS or S3 refused (manifest.ErrEncryptedManifest), listing for
// another refused listing, s3:GetObject for another refused read; "" for
// any other failure.
func grantFor(err error, listing string) string {
	switch {
	case errors.Is(err, manifest.ErrEncryptedManifest):
		return "kms:Decrypt on the manifests' key"
	case !manifest.IsAccessDenied(err):
		return ""
	case listing != "":
		return listing
	}
	return "s3:GetObject on the destination's manifests"
}
