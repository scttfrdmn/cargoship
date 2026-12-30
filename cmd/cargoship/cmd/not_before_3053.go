package cmd

import (
	"context"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// replacedTime is the time a read by date (`restore --as-of`) counts
// replaced, the version a fleet cycle's full version replaces, from, which
// the full version records as not_before when it is later than its own
// (#3053): as EffectiveTimes counts it over listed, every manifest the cycle
// listed, when it listed them, and none when they don't hold it, as a read
// reaches nothing past a version that isn't stored (the #3089 review, round
// 1); else as rec, the manifest cache entry of replaced, records it; else
// replaced's own time, a lower bound, which note says, for the heartbeat.
func replacedTime(replaced *manifest.Manifest, listed []*manifest.Manifest,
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
		i := slices.IndexFunc(listed, func(l *manifest.Manifest) bool { return l.UploadID == replaced.UploadID })
		if i < 0 {
			return time.Time{}, "" // not stored: the full version counts from its own time
		}
		return later(manifest.EffectiveTimes(listed)(listed[i])), ""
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

// lineTimeWarning says that a full version in place of upload replaced
// records at, the time of the versions of replaced's line read, as the
// earliest time a read by date counts it from, a lower bound, because err
// stopped the read of the rest (#3053, manifest.LineTime).
func lineTimeWarning(replaced string, at time.Time, err error) string {
	return fmt.Sprintf("This full version records %s as the earliest time a read by date (--as-of) counts it from, "+
		"a lower bound: a read counts it from the latest time of upload %s and the versions it continues while they "+
		"are stored, and not all of them could be read (%v) (#3053)", at.UTC().Format(time.RFC3339), replaced, err)
}

// storedLineTime is the time a read by date counts upload id from, which a
// full version of absPath in place of it records as not_before (#3053): read
// through store, the store's own reads, as id and the versions it continues
// are stored, which a prune may have stamped since a local copy, as
// --prev-manifest's, was taken (the #3089 review, round 1). It is zero when
// id isn't stored, as a read counts nothing from it then. When a version
// further along the line can't be read, at is a lower bound, which it says
// on w (lineTimeWarning). Any other failure to read id itself is the
// upload's refusal.
func storedLineTime(ctx context.Context, w io.Writer, store manifest.ChainFetcher, absPath, id string) (time.Time,
	error) {
	stored, err := store(ctx, id)
	switch {
	case err != nil && manifest.IsNotFound(err):
		return time.Time{}, nil
	case err != nil:
		return time.Time{}, fmt.Errorf("refusing to upload a full version of %s in place of upload %s: the time a "+
			"read counts that version from, which the full version records (#3053), can't be read: read its "+
			"stored manifest: %w", absPath, id, err)
	}
	at, err := manifest.LineTime(ctx, stored, store)
	if err != nil {
		_, _ = fmt.Fprintf(w, "⚠️  %s\n", termsafe.LineFor(w, lineTimeWarning(id, at, err)))
	}
	return at, nil
}
