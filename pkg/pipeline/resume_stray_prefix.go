package pipeline

import (
	"fmt"
	"slices"
	"strings"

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
// manifest under the normalized prefix and its chunks where no reader finds
// them, and reported it complete, though it couldn't be restored.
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

// Error says where the stopped run's objects are, why the upload isn't
// resumed, and how to start it again and remove what it stored.
func (e *StrayPrefixError) Error() string {
	stored := objectKeyFor(e.Prefix, "uploads/"+e.UploadID+"/")
	partial := manifest.UploadKey(e.Prefix, e.UploadID, manifest.PartialManifestFileNameGZ)
	dest := "s3://" + e.Bucket
	if p := manifest.NormalizePrefix(e.Prefix); p != "" {
		dest += "/" + p
	}
	source := "SOURCE"
	if e.Source != "" {
		source = shellWord(e.Source)
	}
	return fmt.Sprintf("refusing to resume upload %[1]s: %[2]s records the prefix %[3]q, which starts with \"/\" or "+
		"ends in \"//\", so the upload's objects are keyed where no reader looks for them (#2132). Releases before "+
		"v0.44.0 saved such a prefix for an upload to s3://BUCKET//PREFIX or s3://BUCKET/PREFIX///, and `create upload` "+
		"before v0.45.0 saved its --prefix as typed. The stopped run stored its chunks under the key prefix %[4]s in "+
		"bucket %[5]s, and, if a release since v0.44.0 saved its progress, its partial manifest at %[6]s. A resume "+
		"would store the upload's manifest under %[7]s, where no reader would find those chunks, so the upload "+
		"couldn't be restored. Nothing was written, and any local resume state of it is kept. Start the upload again "+
		"with `cargoship upload %[8]s %[9]s`, then remove its local resume state with `cargoship resume clean %[1]s`. "+
		"The stopped run's objects are billed until you remove them, as the AWS CLI can: `aws s3 rm %[10]s "+
		"--recursive`, `aws s3 rm %[11]s`, and `aws s3api abort-multipart-upload` of each upload that "+
		"`aws s3api list-multipart-uploads --bucket %[12]s --prefix %[13]s` lists",
		e.UploadID, e.Record, e.Prefix, stored, e.Bucket, partial, manifest.UploadsPrefix(e.Prefix)+e.UploadID+"/",
		source, dest, shellWord("s3://"+e.Bucket+"/"+stored), shellWord("s3://"+e.Bucket+"/"+partial),
		shellWord(e.Bucket), shellWord(stored))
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

// shellWord is s as one single-quoted POSIX shell word.
func shellWord(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
