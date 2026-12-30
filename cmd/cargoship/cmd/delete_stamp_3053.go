package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// A delete's stamps (#3053), the rest of #3005. A read by date (restore
// --as-of, browse --as-of, dataset diff with a date) counts a full version
// from no earlier than the version it records it replaced (#2886,
// manifest.EffectiveTimes), while that version is a member of its dataset.
// Once a delete removed that version, the full version counted from its own
// time, which a writer whose clock was behind recorded, and a date before
// the deleted version took it again. So a delete stores such a version again,
// recording the time it counted from (manifest.Manifest.NotBefore), after
// every re-check and before it deletes anything, as dataset prune stores a
// kept version whose version it continues the prune removes
// (manifest.PrunePlan.StampIDs).

// deleteStamp is a full version that a delete of the version it records it
// replaced stores again, and at, the time a read by date counts it from
// while that version is there.
type deleteStamp struct {
	m  *manifest.Manifest
	at time.Time
}

// deleteStamps returns the stamps of a delete of upload uploadID, from
// finals, the versions under the prefix (deleteGuard.finals): each full
// version, one that builds on no version, that records it replaced
// uploadID (manifest.ContinuesID), and whose time, as EffectiveTimes counts
// it over the versions of its dataset with uploadID there, is later than the
// one it records (manifest.Manifest.NewestCreatedAt). That is dataset
// prune's rule for a kept version whose version it continues is removed
// (#3035). A version that builds on uploadID is a dependent, which the
// delete leaves unrestorable (--allow-dependents), and isn't stamped.
func deleteStamps(ctx context.Context, finals []*manifest.Manifest, uploadID string) []deleteStamp {
	var replacing []*manifest.Manifest
	for _, m := range finals {
		if m.UploadID != uploadID && m.PreviousManifestID == "" && manifest.ContinuesID(m) == uploadID {
			replacing = append(replacing, m)
		}
	}
	if len(replacing) == 0 {
		return nil
	}
	fetch := inMemoryFetch(finals)
	dataset := make(map[*manifest.Manifest]string, len(finals))
	for _, m := range finals {
		id, err := manifest.DatasetIDOf(ctx, m, fetch)
		if err != nil {
			id = m.UploadID // as selectDatasetVersion takes it
		}
		dataset[m] = id
	}
	var stamps []deleteStamp
	for _, k := range replacing {
		var members []*manifest.Manifest
		for _, m := range finals {
			if dataset[m] == dataset[k] {
				members = append(members, m)
			}
		}
		if at := manifest.EffectiveTimes(members)(k); at.After(k.NewestCreatedAt()) {
			stamps = append(stamps, deleteStamp{m: k, at: at})
		}
	}
	return stamps
}

// printDeleteStamps prints, to w, a line of the delete's summary for each of
// the stamps of a delete of uploadID, in a dry run too.
func printDeleteStamps(w io.Writer, uploadID string, stamps []deleteStamp) {
	for _, s := range stamps {
		_, _ = fmt.Fprintf(w, "   Stamp:            upload %s is stored again recording that --as-of counts it from %s, "+
			"the time of upload %s, which it records it replaced, and which this delete removes\n",
			termsafe.LineFor(w, s.m.UploadID), s.at.UTC().Format(time.RFC3339), termsafe.LineFor(w, uploadID))
	}
}

// unsealedStamp returns why delete can't store the manifest of stamp s's
// version again without reading it, as sources, by upload ID, say it was
// read, or nil. A manifest that is encrypted (--encrypt-manifest) can't be:
// a stamp is the JSON as stored with not_before set (manifest.StoreNotBefore),
// which stores none sealed. Nor can one read where a release before v0.44.0
// stored it (#2141), which deleteGuard.sources holds no source for: the
// stamp would be stored at its normalized key, beside it.
func unsealedStamp(bucket, prefix string, s deleteStamp, sources map[string]manifest.ManifestSource) error {
	if manifestSealed(s.m, sources) {
		return &unstampable{why: "its manifest is encrypted (--encrypt-manifest), and delete stores no encrypted " +
			"manifest again"}
	}
	if _, ok := sources[s.m.UploadID]; !ok {
		return &unstampable{why: fmt.Sprintf("its manifest wasn't read from s3://%s/%s, where delete stores a "+
			"manifest, and a stamp stored there would leave the one read beside it", bucket,
			manifest.UploadKey(prefix, s.m.UploadID, manifest.ManifestFileNameGZ))}
	}
	return nil
}

// checkDeleteStamps returns the refusal of a delete of upload uploadID under
// prefix, whose guard is g, when it can't store a version of stamps again
// (unsealedStamp, stampable), before it writes anything, in a dry run too.
func checkDeleteStamps(ctx context.Context, s3Client *s3.Client, bucket, prefix, uploadID string, stamps []deleteStamp,
	g *deleteGuard) error {
	for _, s := range stamps {
		err := unsealedStamp(bucket, prefix, s, g.sources)
		if err == nil {
			_, err = stampable(ctx, "delete", s3Client, bucket, prefix, s.m.UploadID, g.sources[s.m.UploadID])
		}
		if err != nil {
			return deleteStampRefusal(uploadID, s, g.finals, nil, err)
		}
	}
	return nil
}

// storeDeleteStamps stores again each version of the stamps of a delete of
// upload uploadID under prefix in bucket, as the re-check just before the
// delete found them (again), recording the time a read by date counts it
// from, printing each to out, and warnings to warn. A stamp it can't store
// stops the delete before anything is deleted. One it stored before stands:
// it records the time the version counts from while uploadID is there.
func storeDeleteStamps(ctx context.Context, out, warn io.Writer, s3Client *s3.Client, bucket, prefix, uploadID string,
	again *deleteGuard) error {
	var done []string
	for _, s := range deleteStamps(ctx, again.finals, uploadID) {
		id := s.m.UploadID
		err := unsealedStamp(bucket, prefix, s, again.sources)
		stamped := false
		if err == nil {
			stamped, err = stampVersion(ctx, "delete", warn, s3Client, bucket, prefix, id, s.at, again.sources)
		}
		if err != nil {
			return deleteStampRefusal(uploadID, s, again.finals, done, err)
		}
		done = append(done, id)
		if !stamped {
			_, _ = fmt.Fprintf(out, "✅ Upload %s records the time --as-of counts it from already (another command "+
				"stored it meanwhile).\n", termsafe.LineFor(out, id))
			continue
		}
		_, _ = fmt.Fprintf(out, "✅ Stored upload %s again, recording that --as-of counts it from %s.\n",
			termsafe.LineFor(out, id), s.at.UTC().Format(time.RFC3339))
	}
	return nil
}

// deleteStampRefusal is the error of a delete of upload uploadID that can't
// store stamp s (cause), naming the versions among finals. done are the
// uploads it stored again before it, which stand.
func deleteStampRefusal(uploadID string, s deleteStamp, finals []*manifest.Manifest, done []string,
	cause error) error {
	what := "upload " + uploadID
	for _, m := range finals {
		if m.UploadID == uploadID {
			what = fmt.Sprintf("version %d (upload %s)", m.VersionOrdinal, uploadID)
		}
	}
	var stood string
	if len(done) > 0 {
		stood = fmt.Sprintf(" What delete stored before it stands: %s, each recording the time it counts from while "+
			"upload %s is there.", strings.Join(done, ", "), uploadID)
	}
	advice := ""
	var u *unstampable
	if errors.As(cause, &u) && u.then != "" {
		advice = " To delete it, " + u.then + "."
	}
	return fmt.Errorf("refusing to delete %s, so nothing was deleted: restore --as-of, browse --as-of and dataset "+
		"diff with a date count version %d (upload %s) from %s, the time of %s, which it records it replaced, and "+
		"which this delete removes. So delete stores its manifest again recording that time (not_before): without "+
		"it, they would count the version from its own time, %s, and take it for a date before that one (#3005, "+
		"#3053). Delete can't store it: %w.%s%s", termsafe.Line(uploadID), s.m.VersionOrdinal,
		termsafe.Line(s.m.UploadID), s.at.UTC().Format(time.RFC3339), termsafe.Line(what),
		s.m.CreatedAt.UTC().Format(time.RFC3339), cause, termsafe.Line(stood), advice)
}
