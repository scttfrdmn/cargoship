package cmd

import (
	"errors"
	"strings"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBackupAdvice_NamesTheBranchOfTheVersionsManifest pins the review of
// #2665, round 7. Prune's messages said to mark a .pre-compact.bak checked
// and keep it, or to copy it elsewhere and delete it, whatever the
// version's manifest was. A backup beside a manifest that still builds on
// the version before it, as a prune leaves that stopped after its backup
// and before its compaction, marks nothing, and kept, it stops every later
// prune from compacting the version (If-None-Match), while a writer that
// can't read its manifests takes the version for compacted. One beside a
// compaction marks it, and balance reads it. Every message now gives the
// one rule (backupRule): the branch of the manifest as prune read it, or
// sent it, with the check that it is still that object (#3162), or, where
// it couldn't tell, neither.
func TestBackupAdvice_NamesTheBranchOfTheVersionsManifest(t *testing.T) {
	const bucket, key = "bk", "p/uploads/u1/manifest.json.gz"
	bak := key + preCompactBackupSuffix
	sent := &manifest.SentObject{ETag: `"etag-1"`}
	read := manifest.ManifestSource{Bucket: bucket, Key: key, ETag: `"etag-0"`}
	cause := errors.New("cause")
	const unknown manifestSeen = -1 // no object prune can tell the manifest by
	branches := map[manifestSeen]string{
		seenCompaction: "was a compaction when prune read it",
		seenSent:       "may be the compaction this prune sent",
		seenParent:     "built on the version before it when prune read it",
		seenGone:       "is gone, so the backup marks no compaction",
	}
	keep := "If it matches, the backup marks the compaction: record on the backup that its compaction is checked"
	drop := "If it matches, the backup marks no compaction: delete it (`aws s3api delete-object --bucket bk --key " + bak +
		"`)"
	for _, tc := range []struct {
		name string
		msg  string
		seen manifestSeen
		// branch is what the message says to do with the backup once the
		// manifest is checked to be the object prune read or sent; ""
		// where it can't tell.
		branch string
	}{
		{"an interrupted compaction's", interruptedCompactionAdvice(bucket, backupPin{of: "u1", key: bak, manifestKey: key,
			manifestETag: read.ETag}), seenCompaction, keep},
		{"a backup that can't be read", unreadableBackupError(bucket, bak, read, cause).Error(), seenCompaction, keep},
		{"an archived backup", archivedBackupError(bucket, bak, read, "the GLACIER storage class", cause).Error(),
			seenCompaction, "If it matches, the backup marks the compaction: restore it (S3 RestoreObject), and once it is " +
				"restored, record on the backup that its compaction is checked"},
		{"a backup left beside a version that builds on its parent",
			leftoverBackupError("u1", bucket, key, bak, "run-1", read.ETag, time.Now(), cause).Error(), seenParent, drop},
		{"a backup this prune can't tell is its own", ownBackupUnknownWarning(bucket, bak, "run-1", cause), unknown, ""},
		{"a compaction that can't be checked", compactionUnchecked("u1", "run-1", bucket, bak, sent, cause).Error(),
			seenSent, keep},
		{"a compaction another command's manifest replaced",
			compactionNotRestored("u1", bucket, key, bak, manifest.ErrManifestChanged).Error(), unknown, ""},
		{"a compaction stored again that can't be told",
			compactionNotRestored("u1", bucket, key, bak, cause).Error(), unknown, ""},
		{"an undo another command's manifest stopped", undoFailed("u1", "run-1", "u0", bucket, bak, sent, cause, cause, true).Error(),
			unknown, ""},
		{"an undo of a version removed meanwhile",
			undoFailed("u1", "run-1", "u0", bucket, bak, sent, cause, &s3types.NoSuchKey{}, false).Error(), seenGone, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if want, ok := branches[tc.seen]; ok {
				assert.Contains(t, tc.msg, want)
			}
			for seen, other := range branches {
				if seen != tc.seen {
					assert.NotContains(t, tc.msg, other)
				}
			}
			assert.NotContains(t, strings.ToLower(tc.msg), "copy the backup elsewhere and delete it")
			assert.NotContains(t, tc.msg, "jq", "the check that read the manifest's content (#3162)")
			switch {
			case tc.seen == seenGone:
				assert.Contains(t, tc.msg, "delete it (`aws s3api delete-object --bucket bk --key "+bak+"`)")
			case tc.branch == "":
				assert.Contains(t, tc.msg, "Whether the backup marks a compaction depends on the version's manifest, "+
					"s3://bk/"+key+", which prune can't tell: neither mark the backup nor delete it, and run prune again "+
					"once the manifest can be read, which reads the manifest again, and, once it has made its plan, "+
					"names the backup, with what to do with it where the backup stops what that prune does")
				assert.NotContains(t, tc.msg, keep)
				assert.NotContains(t, tc.msg, drop)
			default:
				assert.Contains(t, tc.msg, "Check whether it is still that object: read its ETag (`aws s3api "+
					"head-object --bucket bk --key "+key+" --query ETag --output text`), and compare it to \"etag-")
				assert.Contains(t, tc.msg, tc.branch)
				assert.Contains(t, tc.msg, "If it doesn't match, the manifest changed since: neither mark the "+
					"backup nor delete it, and run prune again, which reads the manifest again, and, once it has made "+
					"its plan, names the backup, with what to do with it where the backup stops what that prune does")
				other := map[bool]string{true: drop, false: keep}[tc.branch != drop]
				assert.NotContains(t, tc.msg, other, "only the branch of the object prune read or sent")
			}
		})
	}

	// An undo that can be stored over the compaction leaves the backup's
	// copy as the manifest, which builds on the version before it.
	msg := undoFailed("u1", "run-1", "u0", bucket, bak, sent, cause, cause, false).Error()
	assert.Contains(t, msg, "which builds on the version before it, so the backup marks no compaction: delete it")
	assert.NotContains(t, strings.ToLower(msg), "copy the backup elsewhere")
}
