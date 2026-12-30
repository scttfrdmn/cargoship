package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// A delete's stamps (#3053), the rest of #3005. A read by date (restore
// --as-of, browse --as-of, dataset diff with a date) counts a version from
// the newest time of it and the versions it continues
// (manifest.EffectiveTimes): a full version counts from no earlier than the
// version it records it replaced (#2886), while that version is a member of
// its dataset. Once a delete removed a version such a full version counted
// from, the full version counted from its own time, which a writer whose
// clock was behind recorded, and a date before the deleted version took it
// again. So a delete stores such a version again, recording the time it
// counted from (manifest.Manifest.NotBefore), after every re-check and
// before it deletes anything, as dataset prune stores a kept version whose
// version it continues the prune removes (manifest.PrunePlan.StampIDs).

// allowUndatedReplacementFlag deletes a version though delete can't store a
// full version that counts from its time again with that time (#3053, the
// #3076 review, round 1, finding 2).
const allowUndatedReplacementFlag = "allow-undated-replacement"

// allowUndatedReplacementUsage is the usage of allowUndatedReplacementFlag.
const allowUndatedReplacementUsage = "Delete the upload even though delete can't store again, with the time --as-of " +
	"counts it from, a full version (sync --force) that counts from the upload's time: one whose manifest is " +
	"encrypted (--encrypt-manifest), at a key a release before v0.44.0 wrote, changed since delete read it, or whose " +
	"write S3 refuses. --as-of, and dataset diff with a date, then count that version from its own time, which may " +
	"be behind, so a date before the upload can take it, or a version built on it (#3053)"

// deleteStamp is a full version, m, that a delete stores again recording at,
// the time a read by date counts it from while the upload deleted is there,
// which is later than from, the time it counts from once the upload is
// gone.
type deleteStamp struct {
	m        *manifest.Manifest
	at, from time.Time
}

// deleteStamps returns the stamps of a delete of upload uploadID, from
// finals, the versions under the prefix (deleteGuard.finals): each full
// version, one that builds on no version, of uploadID's dataset whose time,
// as EffectiveTimes counts it over the dataset's versions, is later with
// uploadID there than once the delete removes it and stores the stamps
// before it. They are taken nearest uploadID first along the versions each
// continues (manifest.ContinuesID), so a full version that continues one
// stamped counts from that one's stamp, and needs none. That is dataset
// prune's rule for a kept version whose version it continues is removed
// (#3035), for a full version that records it replaced uploadID; and, with
// --allow-dependents, for one that replaced a version built on it (the #3076
// review, round 1, finding 3). A version that builds on uploadID is a
// dependent, which the delete leaves unrestorable, and isn't stamped.
func deleteStamps(ctx context.Context, finals []*manifest.Manifest, uploadID string) []deleteStamp {
	return planStamps(ctx, finals, uploadID, nil)
}

// planStamps is deleteStamps for a delete that leaves the versions undated
// names, by upload ID, without their stamps (--allow-undated-replacement):
// each is still a stamp of the plan, but a version after it counts from it
// as it is stored, without the stamp, so it may need its own (the #3076
// review, round 3). A stamp's from is the time its version counts from once
// the upload is gone, with the stamps stored before it, and none of the
// undated.
func planStamps(ctx context.Context, finals []*manifest.Manifest, uploadID string,
	undated map[string]bool) []deleteStamp {
	var target *manifest.Manifest
	for _, m := range finals {
		if m.UploadID == uploadID {
			target = m
		}
	}
	if target == nil {
		return nil
	}
	fetch := inMemoryFetch(finals)
	datasetOf := func(m *manifest.Manifest) string {
		id, err := manifest.DatasetIDOf(ctx, m, fetch)
		if err != nil {
			return m.UploadID // as selectDatasetVersion takes it
		}
		return id
	}
	dataset := datasetOf(target)
	var members, kept []*manifest.Manifest
	for _, m := range finals {
		if datasetOf(m) == dataset {
			members = append(members, m)
			if m != target {
				kept = append(kept, m)
			}
		}
	}
	with := manifest.EffectiveTimes(members)
	byID := make(map[string]*manifest.Manifest, len(members))
	for _, m := range members {
		byID[m.UploadID] = m
	}
	// steps is how many versions k continues before uploadID, or -1 when its
	// line doesn't reach it.
	steps := func(k *manifest.Manifest) int {
		seen := map[string]bool{}
		for n, cur := 0, k; cur != nil && !seen[cur.UploadID]; n, cur = n+1, byID[manifest.ContinuesID(cur)] {
			if cur.UploadID == uploadID {
				return n
			}
			seen[cur.UploadID] = true
		}
		return -1
	}
	type candidate struct {
		m     *manifest.Manifest
		steps int
	}
	var candidates []candidate
	for _, k := range kept {
		if k.PreviousManifestID != "" {
			continue
		}
		if n := steps(k); n > 0 {
			candidates = append(candidates, candidate{m: k, steps: n})
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].steps < candidates[j].steps })
	var stamps []deleteStamp
	stamped := map[string]time.Time{}
	for _, c := range candidates {
		after := manifest.EffectiveTimes(withNotBefore(kept, stamped))
		if at, from := with(c.m), after(c.m); at.After(from) {
			stamps = append(stamps, deleteStamp{m: c.m, at: at, from: from})
			if !undated[c.m.UploadID] {
				stamped[c.m.UploadID] = at
			}
		}
	}
	return stamps
}

// withNotBefore returns ms, with a copy of each in at, by upload ID, that
// records not_before at that time, as a stamp stores it.
func withNotBefore(ms []*manifest.Manifest, at map[string]time.Time) []*manifest.Manifest {
	out := make([]*manifest.Manifest, len(ms))
	for i, m := range ms {
		out[i] = m
		if t, ok := at[m.UploadID]; ok {
			c := *m
			c.NotBefore = t
			out[i] = &c
		}
	}
	return out
}

// how says how stamp s's version counts from the time of upload uploadID:
// as the version it records it replaced, or through the version it does.
func (s deleteStamp) how(uploadID string) string {
	if via := manifest.ContinuesID(s.m); via != uploadID {
		return "which it continues through upload " + termsafe.Line(via)
	}
	return "which it records it replaced"
}

// undatedStamp is a stamp a delete can't store, and why.
type undatedStamp struct {
	deleteStamp
	why error
}

// stampPlan is what a delete stores again before it deletes, as the summary
// shows it: the stamps it can store, and those it can't (undated), which
// --allow-undated-replacement leaves the version without.
type stampPlan struct {
	store   []deleteStamp
	undated []undatedStamp
}

// checkDeleteStamps returns the plan of stamps of a delete of upload
// uploadID under prefix in bucket, whose guard is g: which it can store
// again (unsealedStamp, stampable), before it writes anything, in a dry run
// too, and which it can't (undated). A version it can't store is planned
// without its stamp, so the plan is made again until no version it needs
// is one it hasn't checked (the #3076 review, round 3): a version after one
// left undated may need a stamp the first plan didn't.
func checkDeleteStamps(ctx context.Context, s3Client *s3.Client, bucket, prefix, uploadID string,
	g *deleteGuard) stampPlan {
	why := map[string]error{}
	checked := map[string]bool{}
	for {
		stamps := planStamps(ctx, g.finals, uploadID, undatedSet(why))
		again := false
		for _, s := range stamps {
			id := s.m.UploadID
			if checked[id] {
				continue
			}
			checked[id] = true
			err := unsealedStamp(bucket, prefix, s, g.sources)
			if err == nil {
				_, err = stampable(ctx, "delete", s3Client, bucket, prefix, id, g.sources[id])
			}
			if err != nil {
				why[id], again = err, true
			}
		}
		if !again {
			return splitPlan(stamps, why)
		}
	}
}

// undatedSet is the upload IDs of why, the versions left undated.
func undatedSet(why map[string]error) map[string]bool {
	set := make(map[string]bool, len(why))
	for id := range why {
		set[id] = true
	}
	return set
}

// splitPlan returns stamps as a plan: those why holds no reason for, which
// are stored, and those it does, left undated.
func splitPlan(stamps []deleteStamp, why map[string]error) stampPlan {
	var plan stampPlan
	for _, s := range stamps {
		if err, ok := why[s.m.UploadID]; ok {
			plan.undated = append(plan.undated, undatedStamp{deleteStamp: s, why: err})
			continue
		}
		plan.store = append(plan.store, s)
	}
	return plan
}

// print prints, to w, a line of the delete's summary of upload uploadID for
// each stamp of p, in a dry run too.
func (p stampPlan) print(w io.Writer, uploadID string) {
	for _, s := range p.store {
		_, _ = fmt.Fprintf(w, "   Stamp:            upload %s is stored again recording that --as-of counts it from %s, "+
			"the time of upload %s, %s, and which this delete removes\n",
			termsafe.LineFor(w, s.m.UploadID), s.at.UTC().Format(time.RFC3339), termsafe.LineFor(w, uploadID),
			termsafe.LineFor(w, s.how(uploadID)))
	}
	for _, u := range p.undated {
		_, _ = fmt.Fprintf(w, "   Undated:          upload %s can't be stored again recording that --as-of counts it "+
			"from %s (%s), so once this delete removes upload %s it counts from %s\n",
			termsafe.LineFor(w, u.m.UploadID), u.at.UTC().Format(time.RFC3339), termsafe.LineFor(w, u.why.Error()),
			termsafe.LineFor(w, uploadID), u.fromText())
	}
}

// fromText says when s's version counts from once the upload is gone.
func (s deleteStamp) fromText() string {
	if s.from.Equal(s.m.NewestCreatedAt()) {
		return "its own time, " + s.from.UTC().Format(time.RFC3339)
	}
	return s.from.UTC().Format(time.RFC3339) + ", the time of the versions it continues that stay"
}

// refusal returns the error that stops a delete of upload uploadID, with
// finals its versions, when it can't store a stamp of p and allow
// (--allow-undated-replacement) isn't set, or nil.
func (p stampPlan) refusal(uploadID string, finals []*manifest.Manifest, allow bool) error {
	if allow || len(p.undated) == 0 {
		return nil
	}
	err := deleteStampRefusal(uploadID, p.undated[0].deleteStamp, finals, nil, p.undated[0].why)
	if len(p.undated) == 1 {
		return err
	}
	var more []string
	for _, u := range p.undated[1:] {
		more = append(more, fmt.Sprintf("version %d (upload %s), which counts from %s while upload %s is there, "+
			"and with --%s from %s (%v)", u.m.VersionOrdinal, u.m.UploadID, u.at.UTC().Format(time.RFC3339), uploadID,
			allowUndatedReplacementFlag, u.fromText(), u.why))
	}
	return fmt.Errorf("%w Nor can it store %s", err, termsafe.Line(strings.Join(more, "; ")))
}

// warn says on w, with --allow-undated-replacement, which versions a delete
// of upload uploadID leaves counted from an earlier time, in a dry run too.
func (p stampPlan) warn(w io.Writer, uploadID string) {
	for _, u := range p.undated {
		warnUndated(w, uploadID, u)
	}
}

// warnUndated says on w that a delete of upload uploadID leaves u's version
// counted from an earlier time, as --allow-undated-replacement lets it.
func warnUndated(w io.Writer, uploadID string, u undatedStamp) {
	_, _ = fmt.Fprintf(w, "⚠️  --%s: this delete leaves upload %s (version %d) counted from %s, not from %s, the time "+
		"of upload %s, %s, because delete can't store it again with that time: %s. restore --as-of, browse --as-of "+
		"and dataset diff with a date before upload %s's time can take it, or a version built on it (#3053).\n",
		allowUndatedReplacementFlag, termsafe.LineFor(w, u.m.UploadID), u.m.VersionOrdinal, u.fromText(),
		u.at.UTC().Format(time.RFC3339), termsafe.LineFor(w, uploadID), termsafe.LineFor(w, u.how(uploadID)),
		termsafe.LineFor(w, u.why.Error()), termsafe.LineFor(w, uploadID))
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

// storeDeleteStamps stores again each version of the stamps of a delete of
// upload uploadID under prefix in bucket, as the re-check just before the
// delete found them (again), recording the time a read by date counts it
// from, printing each to out, and warnings to warn. shown is the plan the
// summary showed: a stamp it didn't show, or showed at another time, stops
// the delete before anything is written, naming each (the #3076 review,
// round 1, finding 1), as one it can't store does unless allow
// (--allow-undated-replacement), which leaves the version without it, and
// warns. The versions after one left undated are then planned again
// without its stamp (the #3076 review, round 3). One that needs a stamp
// the summary didn't show, or one at another time, is left undated too, as
// the flag consents to, and named with the time it counts from: delete
// stores nothing the summary didn't show (rounds 4 and 5). A stamp stored
// before one that stops the delete stands: it records the time the version
// counts from while uploadID is there.
func storeDeleteStamps(ctx context.Context, out, warn io.Writer, s3Client *s3.Client, bucket, prefix,
	uploadID string, shown stampPlan, again *deleteGuard, allow bool) error {
	was := map[string]time.Time{}
	why := map[string]error{}
	for _, s := range shown.store {
		was[s.m.UploadID] = s.at
	}
	for _, u := range shown.undated {
		was[u.m.UploadID], why[u.m.UploadID] = u.at, u.why
	}
	now := planStamps(ctx, again.finals, uploadID, undatedSet(why))
	if err := unshownStamps(uploadID, now, was); err != nil {
		return err
	}
	var done []string
	stored := map[string]bool{}
	for {
		replan := false
		for _, s := range now {
			id := s.m.UploadID
			if stored[id] || why[id] != nil {
				continue // stored, or left undated: warned of before the prompt, or below
			}
			err := unsealedStamp(bucket, prefix, s, again.sources)
			stamped := false
			if err == nil {
				stamped, err = stampVersion(ctx, "delete", warn, s3Client, bucket, prefix, id, s.at, again.sources)
			}
			if err != nil {
				if !allow {
					return deleteStampRefusal(uploadID, s, again.finals, done, err)
				}
				warnUndated(warn, uploadID, undatedStamp{deleteStamp: s, why: err})
				why[id], replan = err, true
				break
			}
			stored[id] = true
			done = append(done, id)
			if !stamped {
				_, _ = fmt.Fprintf(out, "✅ Upload %s records the time --as-of counts it from already (another "+
					"command stored it meanwhile).\n", termsafe.LineFor(out, id))
				continue
			}
			_, _ = fmt.Fprintf(out, "✅ Stored upload %s again, recording that --as-of counts it from %s.\n",
				termsafe.LineFor(out, id), s.at.UTC().Format(time.RFC3339))
		}
		if !replan {
			return nil
		}
		// The #3076 review, rounds 4 and 5: a version planned again after
		// one is left undated (only with the flag: without it, a stamp that
		// can't be stored stops the delete) may need a stamp the summary
		// didn't show, or one at another time. Delete stores nothing the
		// summary didn't show, so it leaves that version undated too, which
		// the flag consents to, names it, and plans again.
		now = planStamps(ctx, again.finals, uploadID, undatedSet(why))
		for left := unshownOf(now, was, why); len(left) > 0; left = unshownOf(now, was, why) {
			for _, u := range left {
				warnUndated(warn, uploadID, u)
				why[u.m.UploadID] = u.why
			}
			now = planStamps(ctx, again.finals, uploadID, undatedSet(why))
		}
	}
}

// unshownOf returns the stamps of now, planned after the prompt, that the
// summary didn't show, or showed at another time (was), and that aren't
// left undated (why) already, each with why delete stores nothing for it
// (the #3076 review, round 5).
func unshownOf(now []deleteStamp, was map[string]time.Time, why map[string]error) []undatedStamp {
	var left []undatedStamp
	for _, s := range now {
		if why[s.m.UploadID] != nil {
			continue
		}
		at, ok := was[s.m.UploadID]
		switch {
		case !ok:
			left = append(left, undatedStamp{deleteStamp: s,
				why: errors.New("the summary didn't show this stamp, so delete stores nothing for it")})
		case !at.Equal(s.at):
			left = append(left, undatedStamp{deleteStamp: s, why: fmt.Errorf("the summary showed this stamp at %s, "+
				"so delete stores nothing for it", at.UTC().Format(time.RFC3339))})
		}
	}
	return left
}

// unshownStamps refuses the delete of upload uploadID, before anything is
// written, when now, the stamps planned from the re-checked versions, holds
// one the summary didn't show, or showed at another time: was holds the
// time the summary showed each at (the #3076 review, round 1).
func unshownStamps(uploadID string, now []deleteStamp, was map[string]time.Time) error {
	var unshown []string
	for _, s := range now {
		at, ok := was[s.m.UploadID]
		switch {
		case !ok:
			unshown = append(unshown, fmt.Sprintf("upload %s, stored again recording that --as-of counts it from "+
				"%s, which the summary didn't show", s.m.UploadID, s.at.UTC().Format(time.RFC3339)))
		case !at.Equal(s.at):
			unshown = append(unshown, fmt.Sprintf("upload %s, stored again recording that --as-of counts it from "+
				"%s, where the summary showed %s", s.m.UploadID, s.at.UTC().Format(time.RFC3339),
				at.UTC().Format(time.RFC3339)))
		}
	}
	if len(unshown) == 0 {
		return nil
	}
	return fmt.Errorf("refusing to delete %s, so nothing was deleted: found re-checking just before the delete: "+
		"the uploads here changed while it waited for confirmation, and it would store again, recording the time "+
		"--as-of counts them from (#3053), versions the summary didn't show so: %s. To delete it, %s, and shows "+
		"them", termsafe.Line(uploadID), termsafe.Line(strings.Join(unshown, "; ")), runAgain("delete"))
}

// deleteStampRefusal is the error of a delete of upload uploadID that can't
// store stamp s (cause), naming the versions among finals. done are the
// uploads it stored again before it, which stand. It names
// --allow-undated-replacement, and what it costs.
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
	advice := fmt.Sprintf(" Re-run with --%s to delete it without storing that time: --as-of then counts version %d "+
		"(upload %s) from %s, which may be behind, so a date before upload %s's time can take it, or a version built "+
		"on it.", allowUndatedReplacementFlag, s.m.VersionOrdinal, s.m.UploadID, s.fromText(), uploadID)
	var u *unstampable
	if errors.As(cause, &u) && u.then != "" {
		advice = " To delete it with that time stored, " + u.then + "." + advice
	}
	return fmt.Errorf("refusing to delete %s, so nothing was deleted: restore --as-of, browse --as-of and dataset "+
		"diff with a date count version %d (upload %s) from %s, the time of %s, %s, and which this delete removes. "+
		"So delete stores its manifest again recording that time (not_before): without it, they would count the "+
		"version from %s, and take it for a date before that one (#3005, #3053). Delete can't store it: %w.%s%s",
		termsafe.Line(uploadID), s.m.VersionOrdinal, termsafe.Line(s.m.UploadID), s.at.UTC().Format(time.RFC3339),
		termsafe.Line(what), termsafe.Line(s.how(uploadID)), s.fromText(), lineError{cause}, termsafe.Line(stood),
		termsafe.Line(advice))
}

// lineError is err with its text made safe to show as one line
// (termsafe.Line), as a refusal quotes it: it may quote a key or an ETag a
// listing or a read gave verbatim (the #3076 review, round 6). It unwraps
// to err, so errors.As still finds what err holds.
type lineError struct{ err error }

// Error implements error.
func (e lineError) Error() string { return termsafe.Line(e.err.Error()) }

// Unwrap returns err.
func (e lineError) Unwrap() error { return e.err }
