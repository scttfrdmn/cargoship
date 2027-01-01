package cmd

import (
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// lockedVersions is, by upload ID, what a prune by plan does to each version
// whose manifest it removes or stores again, as its refusals name it: each
// version it prunes, and each it keeps whose manifest it stores again, one
// it compacts (CompactIDs) or one it stores recording the time a read by
// date counts it from (StampIDs, #3005). It takes the lock of each one's
// runs (#3186).
//
// #3202 review, round 2: of the versions it keeps, round 1 took none. A
// resume of one under this state directory writes that version's manifest, which
// names the objects of the versions it continues: a run that wrote it
// after the prune compacted the version named the pruned versions'
// objects, which the prune then deleted.
func lockedVersions(plan *manifest.PrunePlan) map[string]string {
	versions := map[string]string{}
	for _, id := range plan.StampIDs {
		versions[id] = "a version it keeps, which it stores again"
	}
	for _, id := range plan.CompactIDs {
		versions[id] = "a version it keeps, which it compacts"
	}
	for _, m := range plan.Prune {
		if m != nil {
			versions[m.UploadID] = "a version it prunes"
		}
	}
	return versions
}

// pruneScope is the scope of the locks of runs a prune of dataset datasetID
// takes (#3186): of each of versions (lockedVersions), and with
// --allow-nested-uploads of each upload stored in a root nested in a pruned
// version's, which it deletes with them. changed is what its refusal says
// it left as it was.
func pruneScope(datasetID, changed string, versions map[string]string) lockScope {
	return lockScope{verb: "prune", subject: "prune of dataset " + datasetID,
		refusing: fmt.Sprintf("refusing to prune dataset %s, so %s", datasetID, changed),
		rewrites: ", or it stores again the manifest that run writes",
		name: func(id string, _ bool) string {
			if v, ok := versions[id]; ok {
				return "upload " + id + ", " + v + ","
			}
			return "upload " + id + ", stored in a root nested in a version it prunes, which it deletes with them,"
		}}
}

// lock is the prune's refusal over p.touched (refusal), changed saying what
// it left as it was, or else that of the locks of runs it takes (#3186), as
// delete takes them (#3137): of each version whose manifest it removes or
// stores again (lockedVersions), and with --allow-nested-uploads of each
// upload nested in a pruned version's roots that what it deletes touches.
// Every delete under an upload's uploads/<id>/ holds the lock of that
// upload's runs, and a run writes its upload's manifest holding it, so a
// run under this state directory that holds one, as a resume that a final manifest
// landed under late, or a resume of a kept version, refuses the prune,
// naming it, and so does a lock it can't take. It takes them in one order,
// by upload ID (deleteLocks.take), and holds them until release. Called
// again, just before the deletes, it takes the lock of each nested upload
// touched since. A dry run takes each without making the state directory,
// saying on out where it finds none, and releases it at once, so it
// reaches the prune's verdict.
func (p *prunedNested) lock(out io.Writer, changed string) error {
	if err := p.refusal(changed); err != nil {
		return err
	}
	s := pruneScope(p.datasetID, changed, p.versions)
	ids := slices.Concat(slices.Collect(maps.Keys(p.versions)), nestedLocks(p.allow, p.touched))
	if p.dryRun {
		return dryRunLocked(out, s, ids...)
	}
	if p.locks == nil {
		p.locks = &deleteLocks{warn: p.errW}
	}
	p.locks.scope = s
	return p.locks.take(ids...)
}

// release releases the locks lock took. It is safe on a nil p.
func (p *prunedNested) release() {
	if p != nil {
		p.locks.release()
	}
}

// printTaken says on out, with --allow-nested-uploads, the nested roots
// what the prune deletes touches (nestedTouched.printTaken).
func (p *prunedNested) printTaken(out io.Writer) {
	if p.allow {
		p.touched.printTaken(out, p.bucket, "  ")
	}
}
