package pipeline

import (
	"fmt"
	"path"
	"slices"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// StrayPrefix reports whether prefix, an upload's S3 prefix as a run of it
// is given, keys the upload's objects where no reader looks for them
// (#2132). The pipeline keys each object with the prefix as given
// (objectKeyFor), and the readers look for an upload's objects only under
// the current and the legacy spelling of the normalized prefix's uploads/
// (manifest.UploadsPrefixes). A prefix that starts with "/" or ends in "//"
// is neither. Releases before v0.44.0 saved one for an upload to
// s3://BUCKET//PREFIX or s3://BUCKET/PREFIX///, and create upload before
// v0.45.0 saved its --prefix as typed. A resume of such an upload stored its
// manifest under the normalized prefix and its chunks where no reader found
// them, and reported it complete, though it couldn't be restored. Since
// #2139 the readers find the objects of one whose prefix is "/x"
// (manifest.IsRootedPrefix) under /x/uploads/<id>/, and since #2141 delete
// deletes one stored there with its manifest, but the listers don't look
// there, and a resume would store its manifest apart from its objects, so a
// resume of one is still refused (StrayPrefixError).
func StrayPrefix(prefix string) bool {
	return !slices.Contains(manifest.UploadsPrefixes(prefix), objectKeyFor(prefix, "uploads/"))
}

// StrayPrefixError refuses a resume of an upload whose prefix, as saved, is
// a StrayPrefix (#2132).
type StrayPrefixError struct {
	UploadID, Bucket string
	// Prefix is the prefix as saved, and Record what saved it: "its local
	// resume state" or "its partial manifest".
	Prefix, Record string
	// Source is the directory the upload is of; "" when none is recorded.
	Source string
}

// StrayPrefixRemovalGuide is the guide section that says how to remove what
// a stopped run stored under a StrayPrefix, key by key (#2132).
const StrayPrefixRemovalGuide = "https://cargoship.app/guides/resuming#removing-what-a-stopped-run-stored-under-a-stray-prefix"

// Error says where the stopped run's objects are, why the upload isn't
// resumed, and how to start it again and remove what it stored.
func (e *StrayPrefixError) Error() string {
	stored := objectKeyFor(e.Prefix, "uploads/"+e.UploadID+"/")
	where := fmt.Sprintf("in bucket %s, under the key prefix %s", e.Bucket, stored)
	// #2132 review round 2: releases before v0.52.0 keyed a direct upload's
	// files with path.Join, which collapses "//", so under x// they are under
	// x/uploads/<id>/, not the chunks' x///uploads/<id>/.
	if direct := path.Join(e.Prefix, "uploads", e.UploadID) + "/"; direct != stored {
		where += ", or, for a direct upload, under " + direct
	}
	dest := "s3://" + e.Bucket
	if p := manifest.NormalizePrefix(e.Prefix); p != "" {
		dest += "/" + p
	}
	source := "SOURCE"
	if e.Source != "" {
		source = shellarg.Quote(e.Source)
	}
	manifestAt := manifest.UploadsPrefix(e.Prefix) + e.UploadID + "/"
	why := "which starts with \"/\" or ends in \"//\", so the upload's objects are keyed where no reader looks for " +
		"them (#2132). Releases before v0.44.0 saved such a prefix for an upload to s3://BUCKET//PREFIX or " +
		"s3://BUCKET/PREFIX///, and `create upload` before v0.45.0 saved its --prefix as typed."
	resumed := fmt.Sprintf("A resume would store the upload's manifest under %s, where no reader looks for chunks "+
		"stored under %s, so a chunked upload couldn't be restored.", manifestAt, stored)
	if manifest.IsRootedPrefix(e.Prefix) {
		// The #2139 review's Q3: since #2139 the readers find what a release
		// stored under /x/uploads/<id>/ for such a prefix, and the listers
		// don't look (#2141). #2553 review, N4: delete deletes an upload
		// stored there with its manifest (#2141), and refuses one with none
		// (#2472); a resume's would leave it held rooted.
		why = fmt.Sprintf("which starts with \"/\" (#2132). A release before v0.44.0 saved such a prefix for an upload "+
			"to s3://BUCKET//PREFIX, and `create upload` before v0.45.0 saved its --prefix as typed. The readers find "+
			"what such a release stored under %s, and `cargoship delete` deletes an upload stored there with its "+
			"manifest, but refuses one with no manifest whose objects are there; the commands that list uploads don't "+
			"look there (#2141).", stored)
		resumed = fmt.Sprintf("A resume would store the upload's manifest under %s, apart from the objects the stopped "+
			"run stored under %s, so the upload would be held rooted (#2141): a version built on it stores a full "+
			"version, and `cargoship dataset prune` refuses its dataset, until it is moved to the prefix or deleted.",
			manifestAt, stored)
	}
	return fmt.Sprintf("refusing to resume upload %[1]s: %[2]s records the prefix %[3]q, %[4]s The stopped run's "+
		"objects are %[5]s, and, if a release since v0.44.0 saved its progress, its partial manifest is at %[6]s, or "+
		"%[7]s with --encrypt-manifest. %[8]s Nothing was written, and any local resume state of it is kept. Start "+
		"the upload again with `cargoship upload %[9]s %[10]s`, then remove its local resume state with "+
		"`cargoship resume clean %[12]s`. The stopped run's objects stay billed until you remove them, by exactly "+
		"those keys: see %[11]s",
		e.UploadID, e.Record, e.Prefix, why, where,
		manifest.UploadKey(e.Prefix, e.UploadID, manifest.PartialManifestFileNameGZ),
		manifest.UploadKey(e.Prefix, e.UploadID, manifest.PartialEncryptedManifestFileNameGZ),
		resumed, source, shellarg.Quote(dest), StrayPrefixRemovalGuide, shellarg.Quote(e.UploadID))
}

// RefuseStrayPrefix returns the StrayPrefixError of a resume, to bucket, of
// the upload m records, when its prefix is a StrayPrefix, and nil otherwise.
// record says what m was read from: "its local resume state" or "its partial
// manifest". Every route to a resume checks what it resumes from with it
// before it writes anything, beside ResumeTargetMismatch, which compares
// normalized prefixes and so takes "/x" for x.
func RefuseStrayPrefix(m *manifest.Manifest, bucket, record string) error {
	if !StrayPrefix(m.Prefix) {
		return nil
	}
	return &StrayPrefixError{UploadID: m.UploadID, Bucket: bucket, Prefix: m.Prefix, Record: record, Source: m.SourcePath}
}
