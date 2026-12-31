package cmd

import (
	"fmt"
	"io"
	"slices"
)

// pruneScope is the scope of the locks of runs a prune of dataset datasetID
// takes (#3186): of each version it prunes, pruned, and with
// --allow-nested-uploads of each upload stored in a root nested in one's,
// which it deletes with them. changed is what its refusal says it left as
// it was.
func pruneScope(datasetID, changed string, pruned []string) lockScope {
	return lockScope{verb: "prune", subject: "prune of dataset " + datasetID,
		refusing: fmt.Sprintf("refusing to prune dataset %s, so %s", datasetID, changed),
		name: func(id string, _ bool) string {
			if slices.Contains(pruned, id) {
				return "upload " + id + ", a version it prunes,"
			}
			return "upload " + id + ", stored in a root nested in a version it prunes, which it deletes with them,"
		}}
}

// lock is the prune's refusal over p.touched (refusal), changed saying what
// it left as it was, or else that of the locks of runs it takes (#3186), as
// delete takes them (#3137): of each version it prunes, and with
// --allow-nested-uploads of each upload nested in one's roots that what it
// deletes touches. Every delete under an upload's uploads/<id>/ holds the
// lock of that upload's runs, so a run of a version on this machine, as a
// resume that a final manifest landed under late, or of a nested upload,
// that holds one refuses the prune, naming it, and so does a lock it can't
// take. The prune holds them until release, and called again, just before
// the deletes, takes the lock of each nested upload touched since. A dry
// run takes each without making the state directory, saying on out where
// it finds none, and releases it at once, so it reaches the prune's
// verdict.
func (p *prunedNested) lock(out io.Writer, changed string) error {
	if err := p.refusal(changed); err != nil {
		return err
	}
	s := pruneScope(p.datasetID, changed, p.pruned)
	ids := slices.Concat(p.pruned, nestedLocks(p.allow, p.touched))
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
