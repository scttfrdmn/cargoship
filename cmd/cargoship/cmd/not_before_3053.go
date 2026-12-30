package cmd

import (
	"fmt"
	"slices"
	"time"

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
