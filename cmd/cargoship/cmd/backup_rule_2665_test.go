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
// one rule (backupRule): the branch of the manifest as prune read it, with
// the check that it still is, or both where it couldn't tell.
func TestBackupAdvice_NamesTheBranchOfTheVersionsManifest(t *testing.T) {
	const bucket, key = "bk", "p/uploads/u1/manifest.json.gz"
	bak := key + preCompactBackupSuffix
	sent := &manifest.SentObject{ETag: `"etag-1"`}
	cause := errors.New("cause")
	branches := map[manifestSeen]string{
		seenCompaction: "was a compaction when prune read it",
		seenParent:     "built on the version before it when prune read it",
		seenUnknown:    "Whether the backup marks a compaction depends on the version's manifest",
		seenGone:       "is gone, so the backup marks no compaction",
	}
	keep := "the backup marks the compaction: record on the backup that its compaction is checked"
	drop := "the backup marks no compaction: delete it (`aws s3api delete-object --bucket bk --key " + bak + "`)"
	// Round 8: the check prints a word for each answer, and its silence is
	// no answer.
	check := "`(set -o pipefail; aws s3 cp s3://bk/" + key + " - | gunzip | jq -er '" + backupCheckJQ + "')`"
	noAnswer := "No output, an error or a non-zero exit (S3 refuses the GET, the key is gone, or the object isn't a " +
		"gzipped manifest) means it couldn't be checked: then neither mark the backup nor delete it"
	for _, tc := range []struct {
		name string
		msg  string
		seen manifestSeen
		// first is which of keep and drop the message gives first: the
		// branch of the manifest as prune read it.
		first string
	}{
		{"an interrupted compaction's", interruptedCompactionAdvice(bucket, backupPin{of: "u1", key: bak, manifestKey: key}),
			seenCompaction, keep},
		{"a backup that can't be read", unreadableBackupError(bucket, bak, key, cause).Error(), seenCompaction, keep},
		{"an archived backup", archivedBackupError(bucket, bak, key, "the GLACIER storage class", cause).Error(),
			seenCompaction, "the backup marks the compaction: restore it (S3 RestoreObject), and once it is restored, record on " +
				"the backup that its compaction is checked"},
		{"a backup left beside a version that builds on its parent",
			leftoverBackupError("u1", bucket, key, bak, "run-1", time.Now(), cause).Error(), seenParent, drop},
		{"a backup this prune can't tell is its own", ownBackupUnknownWarning(bucket, bak, "run-1", cause), seenUnknown, drop},
		{"a compaction that can't be checked", compactionUnchecked("u1", "run-1", bucket, bak, sent, cause).Error(), seenCompaction, keep},
		{"a compaction another command's manifest replaced",
			compactionNotRestored("u1", bucket, key, bak, manifest.ErrManifestChanged).Error(), seenUnknown, drop},
		{"a compaction stored again that can't be told",
			compactionNotRestored("u1", bucket, key, bak, cause).Error(), seenUnknown, drop},
		{"an undo another command's manifest stopped", undoFailed("u1", "run-1", "u0", bucket, bak, sent, cause, cause, true).Error(),
			seenUnknown, drop},
		{"an undo of a version removed meanwhile",
			undoFailed("u1", "run-1", "u0", bucket, bak, sent, cause, &s3types.NoSuchKey{}, false).Error(), seenGone, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Contains(t, tc.msg, branches[tc.seen])
			for seen, other := range branches {
				if seen != tc.seen {
					assert.NotContains(t, tc.msg, other)
				}
			}
			assert.NotContains(t, strings.ToLower(tc.msg), "copy the backup elsewhere and delete it")
			if tc.seen == seenGone {
				assert.Contains(t, tc.msg, "delete it (`aws s3api delete-object --bucket bk --key "+bak+"`)")
				return
			}
			assert.Contains(t, tc.msg, check, "how to tell the manifest's state when acting")
			assert.Contains(t, tc.msg, noAnswer, "and that its silence is no answer")
			assert.NotContains(t, tc.msg, "grep -o", "the check that printed nothing for a compaction")
			assert.NotContains(t, tc.msg, "prints nothing", "no branch is taken on silence")
			for _, word := range []string{"If it prints COMPACTION, ", "If it prints BUILDS-ON, "} {
				assert.Contains(t, tc.msg, word, "each branch is taken on a word the check prints")
			}
			k, d := strings.Index(tc.msg, tc.first), strings.Index(tc.msg, map[bool]string{true: drop, false: keep}[tc.first != drop])
			if assert.GreaterOrEqual(t, k, 0, "the branch of the manifest as prune read it") && assert.GreaterOrEqual(t, d, 0, "and the other, for a manifest changed since") {
				assert.Less(t, k, d, "the branch of the manifest as prune read it comes first")
			}
		})
	}

	// An undo that can be stored over the compaction leaves the backup's
	// copy as the manifest, which builds on the version before it.
	msg := undoFailed("u1", "run-1", "u0", bucket, bak, sent, cause, cause, false).Error()
	assert.Contains(t, msg, "which builds on the version before it, so the backup marks no compaction: delete it")
	assert.NotContains(t, strings.ToLower(msg), "copy the backup elsewhere")
}
