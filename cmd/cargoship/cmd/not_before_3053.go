package cmd

import (
	"context"
	"fmt"
	"time"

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
