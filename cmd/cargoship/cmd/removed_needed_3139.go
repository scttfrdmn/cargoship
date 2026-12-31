package cmd

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// removal is what a delete or a dataset prune removed, for the check it makes
// once its deletes are done (#3139, checkRemovedUnneeded).
type removal struct {
	// what names the run in its error: "the delete of upload X", "the prune
	// of dataset D". by names it in a line: "this delete", "this prune".
	what, by string
	// ids are the versions whose objects it deleted, and keys every object
	// S3 confirmed it deleted.
	ids, keys []string
	// stranded are the versions the run was let strand (delete
	// --allow-dependents), and unread the manifests it was let go past
	// unread (--allow-unreadable). The check names neither again.
	stranded []string
	unread   []unreadableManifest
}

// neededVersion is a version, listed once the deletes are done, that needs
// what they removed: one whose chain runs through a removed version (on), one
// whose own entries name removed objects (named of them), or one whose
// manifest can't be read (err), so it may.
type neededVersion struct {
	id    string
	on    string
	named int
	err   error
}

// checkRemovedUnneeded lists the final manifests under prefix again once a
// delete or a prune has deleted r.keys, and returns the error that names each
// version that needs what it removed, or nil when none does (#3139).
//
// Both re-check just before their deletes, but a version stored after that
// check isn't seen by it: a cron sync that builds on the newest version checks
// it once, just before its manifest PUT, and an `upload --incremental` or a
// fork can build on one a prune removes. Nothing fences the two, as S3 has no
// lock across objects (#1621), so the version stored then is left without
// what it builds on, and its sync exits 0. This check doesn't prevent that;
// it names each such version, exit 1, with what still restores and how to
// back its files up again. A listing that fails is an error too: whether one
// needs what was removed is then unknown.
func checkRemovedUnneeded(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix string,
	r removal) error {
	if len(r.keys) == 0 {
		return nil
	}
	all, unreadable, _, err := listUploadManifestSources(ctx, s3Client, kmsClient, bucket, prefix)
	if err != nil {
		return fmt.Errorf("%s deleted %d object(s), but couldn't list the versions under %s again to check that none "+
			"stored while it ran needs what it removed: %w. Check the newest version of each dataset there with "+
			"`cargoship verify`", r.what, len(r.keys), termsafe.LineFor(termsafe.Stderr(), prefixURL(bucket, prefix)), err)
	}
	return r.refusal(bucket, prefix, r.needing(all, unreadable, prefix))
}

// needing returns the versions among all, read from prefix, and the uploads
// whose manifests are unreadable, that need what r removed, in list order:
// each whose chain runs through a version r removed (manifest.DependentUploads),
// or whose own entries name an object r deleted, at any key a read of it may
// find one at (namesAny's rule), and each unreadable one. It leaves out the
// versions r removed, stranded and unread.
func (r removal) needing(all []*manifest.Manifest, unreadable []unreadableManifest, prefix string) []neededVersion {
	skip := make(map[string]bool, len(r.ids)+len(r.stranded)+len(r.unread))
	for _, id := range slices.Concat(r.ids, r.stranded) {
		skip[id] = true
	}
	for _, u := range r.unread {
		skip[u.UploadID] = true
	}
	on := map[string]string{}
	for _, id := range r.ids {
		for _, d := range manifest.DependentUploads(id, all) {
			if on[d] == "" {
				on[d] = id
			}
		}
	}
	removed := make(map[string]bool, len(r.keys))
	for _, k := range r.keys {
		removed[k] = true
	}
	var out []neededVersion
	for _, m := range all {
		v := neededVersion{id: m.UploadID, on: on[m.UploadID], named: namedAmong(m, prefix, removed)}
		if !skip[v.id] && (v.on != "" || v.named > 0) {
			out = append(out, v)
		}
	}
	for _, u := range unreadable {
		if !skip[u.UploadID] {
			out = append(out, neededVersion{id: u.UploadID, err: u.Err})
		}
	}
	return out
}

// namedAmong counts the objects m's own entries name, read from prefix, that
// are in keys, at their key or at another a read of m may find one at
// (manifest.ObjectKeys).
func namedAmong(m *manifest.Manifest, prefix string, keys map[string]bool) int {
	at := manifest.NewObjectKeys(m, prefix)
	n := 0
	for _, k := range manifest.OwnObjectKeys(m, prefix) {
		if keys[k] || slices.ContainsFunc(at.Alternates(k), func(a string) bool { return keys[a] }) {
			n++
		}
	}
	return n
}

// refusal returns the error that names needs, the versions that need what r
// removed, with what still restores and how to back their files up again, or
// nil when there are none. Each ID and URL is as termsafe.LineFor writes it to
// stderr (#3054).
func (r removal) refusal(bucket, prefix string, needs []neededVersion) error {
	if len(needs) == 0 {
		return nil
	}
	w := termsafe.Stderr()
	var b strings.Builder
	for _, v := range needs {
		_, _ = fmt.Fprintf(&b, "\n  - %s (%s) %s", termsafe.LineFor(w, v.id),
			termsafe.LineFor(w, uploadURL(bucket, prefix, v.id)), r.why(v))
	}
	except := ""
	if len(r.stranded) > 0 {
		except = fmt.Sprintf(", but %s, which --allow-dependents let it strand", linesFor(w, r.stranded))
	}
	return fmt.Errorf("%s deleted %d object(s), but %d version(s) stored under %s while it ran may not restore now:%s\n"+
		"Every other version there restores as before%s. Nothing keeps a version from being stored while a delete or "+
		"a prune runs (#3139). To back up again what a version named here holds, run `cargoship sync --force` from "+
		"its source, with the sync's usual flags, which uploads every file as a full version (for one an `upload "+
		"--incremental` stored, run that upload without --incremental). Then remove the version, which doesn't "+
		"restore: `cargoship delete` of its URL", r.what, len(r.keys), len(needs),
		termsafe.LineFor(w, prefixURL(bucket, prefix)), b.String(), except)
}

// why says how v needs what r removed.
func (r removal) why(v neededVersion) string {
	w := termsafe.Stderr()
	switch {
	case v.err != nil:
		return fmt.Sprintf("can't be read (%s), so whether it needs what %s removed is unknown",
			termsafe.LineFor(w, fmt.Sprint(v.err)), r.by)
	case v.on != "" && v.named > 0:
		return fmt.Sprintf("builds on upload %s, whose objects %s removed, and names %d object(s) it removed",
			termsafe.LineFor(w, v.on), r.by, v.named)
	case v.on != "":
		return fmt.Sprintf("builds on upload %s, whose objects %s removed", termsafe.LineFor(w, v.on), r.by)
	}
	return fmt.Sprintf("names %d object(s) %s removed", v.named, r.by)
}

// uploadIDsOf returns the upload ID of each of ms, in order.
func uploadIDsOf(ms []*manifest.Manifest) []string {
	ids := make([]string, len(ms))
	for i, m := range ms {
		ids[i] = m.UploadID
	}
	return ids
}
