package cmd

import (
	"fmt"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// emptyFullVersion checks a cycle of an empty source, local, whose version
// would be a full version that continues its dataset (#1454): previous, the
// version it would build on, is nil, and prev.identity is the dataset, which
// holds files. A full version of no files records nothing, so the dataset
// kept every file, and the cycle reported no changes, while its heartbeat
// said nothing, or, for a version of another root or a gone cached version,
// that the cycle "uploads every file again" (#1894).
//
// With track_deletes, which asks for the files to be recorded deleted, it
// refuses the cycle, dry run included, as `cargoship sync` refuses
// (refuseEmptyForce). Without it, as when a drop folder is emptied, the
// dataset keeping its files is what's meant, and a refusal would fail every
// cycle after an expiry: it returns the warning the cycle reports with no
// changes, in place of warning, which on these paths says only why the
// version is a full one, as an upload the cycle doesn't make. Otherwise it
// returns warning. otherRoot reports that prev.identity records another root
// than this cycle's (otherRootWarning). A chain of two roots never gets here
// with an empty source: refuseEmptyOnMixedRoots refuses it first.
//
// #1929 review: a full version that starts a new dataset, as drop_encryption
// asks (prev.dropped), records nothing of an empty source either, while the
// heartbeat said the cycle started one. It is checked the same way.
//
// #1929 review round 3: an entry at an older schema names the dataset alone
// (#1586), with no upload and no files, so whether the dataset holds files
// isn't known. It is checked as one that does: with track_deletes, the
// dataset would still hold every file it holds now, whatever those are.
//
// #1929 review round 4: for a dataset of no files the cycle writes nothing
// and changes nothing, so it returns "". warning said it uploads a full
// version, of a new dataset or of every file again.
func emptyFullVersion(p syncRunParams, prev previousManifestResolution, expiry expiredCheck, otherRoot bool,
	previous *manifest.Manifest, local []manifest.FileInfo, warning string) (string, error) {
	if previous != nil || len(local) > 0 {
		return warning, nil
	}
	if m := prev.dropped; m != nil {
		return emptyDroppedVersion(p, m)
	}
	dataset := prev.identity
	if dataset == nil {
		return warning, nil
	}
	if len(dataset.Files) == 0 && !identityOnly(dataset) {
		return "", nil
	}
	why, deleteWay := emptyFullCause(p, prev, expiry, otherRoot)
	if p.trackDeletes {
		of := "in place of upload " + dataset.UploadID
		if identityOnly(dataset) {
			of = "that continues " + datasetOf(dataset)
		}
		// #1929 review round 3: a cause that names its own fix, as a listing
		// S3 denied does, isn't steered to a delete.
		way := ""
		if deleteWay {
			way = " If the files are really gone and the backup shouldn't hold them, delete the dataset's versions " +
				"with `cargoship delete`"
		}
		return "", fmt.Errorf("refusing to upload a full version of %s %s: the source holds no files, and a full "+
			"version of none records nothing, so track_deletes can't record the dataset's files deleted, and the "+
			"dataset would still hold every file it holds now. The cycle would upload a full version since %s. Check "+
			"that the source is mounted.%s", p.sourcePath, of, why, way)
	}
	return fmt.Sprintf("this cycle would upload a full version of the dataset since %s, but the source holds no "+
		"files, and a full version of none records nothing, so the cycle writes nothing, and the dataset still holds "+
		"every file it holds now", why), nil
}

// emptyDroppedVersion is emptyFullVersion of a cycle whose full version would
// start a new dataset, as drop_encryption asks, with weaker encryption than
// m, the newest version of the dataset it leaves as it is
// (droppedEncryptionWarning, #1641). For a dataset of no files the cycle
// writes nothing, and starts no dataset, so it returns "" (#1929 review
// round 4).
func emptyDroppedVersion(p syncRunParams, m *manifest.Manifest) (string, error) {
	if len(m.Files) == 0 {
		return "", nil
	}
	if p.trackDeletes {
		return "", fmt.Errorf("refusing to start a new dataset of %s with a full version, as drop_encryption on this "+
			"watch path asks, with weaker encryption than upload %s, the newest version of %s: the source holds no "+
			"files, and a full version of none records nothing, so track_deletes can't record the files deleted, and "+
			"%s, which drop_encryption leaves as it is, would still hold every file it holds now. Check that the "+
			"source is mounted. If the files are really gone and the backup shouldn't hold them, delete the "+
			"dataset's versions with `cargoship delete`", p.sourcePath, m.UploadID, datasetOf(m), datasetOf(m))
	}
	return fmt.Sprintf("drop_encryption is set on this watch path, so this cycle would start a new dataset with a "+
		"full version, with weaker encryption than upload %s, the newest version of %s, but the source holds no "+
		"files, and a full version of none records nothing, so the cycle writes nothing, and %s, which "+
		"drop_encryption leaves as it is, still holds every file it holds now", m.UploadID, datasetOf(m),
		datasetOf(m)), nil
}

// identityOnly reports that m is the dataset identity an entry at an older
// schema gives (#1586), which names no upload and no files
// (manifestcache.Store.LoadIdentity).
func identityOnly(m *manifest.Manifest) bool { return m.UploadID == "" }

// emptyFullCause says why a cycle's version is a full version that continues
// its dataset, prev.identity, for emptyFullVersion, and whether deleting the
// dataset's versions is the way to have the files gone from it: it isn't
// when the cause names what lets a later cycle build on the dataset and
// record them deleted.
func emptyFullCause(p syncRunParams, prev previousManifestResolution, expiry expiredCheck,
	otherRoot bool) (string, bool) {
	dataset := prev.identity
	switch {
	case otherRoot:
		return fmt.Sprintf("upload %s, the version it would build on, records its source root as %s, and this cycle "+
			"records %s, so a version built on it would record two roots, which restore and `cargoship dataset prune` "+
			"refuse (#1803)", dataset.UploadID, dataset.SourcePath, recordedRoot(p.sourcePath)), true
	case prev.legacy:
		clause := prev.legacyClause
		if clause == "" {
			clause = legacyChunksClause
		}
		return fmt.Sprintf("the version chain of upload %s %s, which a cycle doesn't build on (#1642)", dataset.UploadID,
			clause), true
	case prev.gone != "":
		// #1929 review: checkCachedParent's own cause, which names the
		// versions deleted or the objects lost, or says that the record it
		// checks them against can't be used.
		return prev.gone, true
	case expiry.entry != nil:
		// #1929 review round 3: why the entry couldn't be re-validated, as
		// the warning of a cycle that uploads the full version says it. A
		// listing S3 denied names the policy that lets the writer list its
		// prefix, after which a cycle can check the entry and build on it.
		why, _ := expiry.why(p)
		if why == "" {
			why = "couldn't be re-validated"
		}
		return fmt.Sprintf("the manifest cache entry for this source, as of upload %s, had expired, and %s",
			dataset.UploadID, why), expiry.denied == nil
	case identityOnly(dataset):
		return fmt.Sprintf("this source's manifest cache entry is at an older schema, so it names only %s, and not "+
			"its files (%s)", datasetOf(dataset), prev.note), true
	}
	// Reached only by an expired entry read for its identity and not then for
	// its re-validation, as when it changes between the two reads.
	return fmt.Sprintf("this source's manifest cache entry, as of upload %s, couldn't be used (%s)", dataset.UploadID,
		prev.note), true
}
