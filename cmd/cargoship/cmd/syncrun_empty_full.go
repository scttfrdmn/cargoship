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
func emptyFullVersion(p syncRunParams, prev previousManifestResolution, expiry expiredCheck, otherRoot bool,
	previous *manifest.Manifest, local []manifest.FileInfo, warning string) (string, error) {
	if previous != nil || len(local) > 0 {
		return warning, nil
	}
	if m := prev.dropped; m != nil {
		return emptyDroppedVersion(p, m)
	}
	dataset := prev.identity
	if dataset == nil || len(dataset.Files) == 0 {
		return warning, nil
	}
	why := emptyFullCause(p, prev, expiry, otherRoot)
	if p.trackDeletes {
		return "", fmt.Errorf("refusing to upload a full version of %s in place of upload %s: the source holds no "+
			"files, and a full version of none records nothing, so track_deletes can't record the dataset's files "+
			"deleted, and the dataset would still hold every file it holds now. The cycle would upload a full version "+
			"since %s. Check that the source is mounted. If the files are really gone and the backup shouldn't hold "+
			"them, delete the dataset's versions with `cargoship delete`", p.sourcePath, dataset.UploadID, why)
	}
	return fmt.Sprintf("this cycle would upload a full version of the dataset since %s, but the source holds no "+
		"files, and a full version of none records nothing, so the cycle writes nothing, and the dataset still holds "+
		"every file it holds now", why), nil
}

// emptyDroppedVersion is emptyFullVersion of a cycle whose full version would
// start a new dataset, as drop_encryption asks, with weaker encryption than
// m, the newest version of the dataset it leaves as it is
// (droppedEncryptionWarning, #1641).
func emptyDroppedVersion(p syncRunParams, m *manifest.Manifest) (string, error) {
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

// emptyFullCause says why a cycle's version is a full version that continues
// its dataset, prev.identity, for emptyFullVersion.
func emptyFullCause(p syncRunParams, prev previousManifestResolution, expiry expiredCheck, otherRoot bool) string {
	dataset := prev.identity
	switch {
	case otherRoot:
		return fmt.Sprintf("upload %s, the version it would build on, records its source root as %s, and this cycle "+
			"records %s, so a version built on it would record two roots, which restore and `cargoship dataset prune` "+
			"refuse (#1803)", dataset.UploadID, dataset.SourcePath, recordedRoot(p.sourcePath))
	case prev.legacy:
		return fmt.Sprintf("the version chain of upload %s has chunks at the \"//\" keys cargoship wrote before #1012, "+
			"which a cycle doesn't build on (#1642)", dataset.UploadID)
	case prev.gone != "":
		// #1929 review: checkCachedParent's own cause, which names the
		// versions deleted or the objects lost, or says that the record it
		// checks them against can't be used.
		return prev.gone
	case expiry.entry != nil:
		return fmt.Sprintf("the manifest cache entry for this source, as of upload %s, had expired, and couldn't be "+
			"re-validated (#1757)", dataset.UploadID)
	}
	return fmt.Sprintf("this source's manifest cache entry, as of upload %s, couldn't be used (%s)", dataset.UploadID,
		prev.note)
}
