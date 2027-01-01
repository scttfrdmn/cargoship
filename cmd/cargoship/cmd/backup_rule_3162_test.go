package cmd

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/internal/testutil"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBackupAdvice_ChecksTheObjectPruneReadWithPlainCommands_3162 pins
// #3162. What to do with a .pre-compact.bak depends on the version's
// manifest, and every message said to check it with `(set -o pipefail; aws
// s3 cp … - | gunzip | jq -er …)`, a pipe PowerShell doesn't run, which
// needs gunzip and jq, and whose test skipped Windows. A message now names
// what prune read, or sent, of the manifest, and gives the check that the
// manifest is still that object: its ETag, which `aws s3api head-object`
// prints, or, for a compaction sent with none, its SHA-256. Each command is
// one plain command, quoted for the platform's shell, which each shell of
// the platform this runs on reads back as it is, Windows' too. A manifest
// that is another object changed since, and prune is run again. Where prune
// read none, or S3 gave no ETag for what it read, no branch is taken.
func TestBackupAdvice_ChecksTheObjectPruneReadWithPlainCommands_3162(t *testing.T) {
	const bucket, run, etag = "bk", "RUN0123456789", `"0123abcd"`
	key := "my data/it's 100%/uploads/u2/manifest.json.gz"
	bak := key + preCompactBackupSuffix
	cause := errors.New("cargoship-test 3162")
	read := manifest.ManifestSource{Bucket: bucket, Key: key, ETag: etag}
	unread := manifest.ManifestSource{Bucket: bucket, Key: key}
	sent := &manifest.SentObject{Bucket: bucket, Key: key, Body: []byte("cargoship-test 3162"), ETag: `"5678ef"`}
	plain := &manifest.SentObject{Bucket: bucket, Key: key, Body: sent.Body}
	pin := backupPin{of: "u2", key: bak, manifestKey: key, manifestETag: etag, stored: time.Unix(0, 0)}
	unreadPin := pin
	unreadPin.manifestETag = ""
	marks := "If it matches, the backup marks the compaction: "
	drops := "If it matches, the backup marks no compaction: delete it (`aws s3api delete-object --bucket " +
		shellArg(bucket) + " --key " + shellArg(bak) + "`)"
	changed := "If it doesn't match, the manifest changed since: neither mark the backup nor delete it, and run " +
		"prune again, which reads the manifest again, and, once it has made its plan, names the backup, with what " +
		"to do with it where the backup stops what that prune does"
	noETag := "but S3 gave no ETag for it, so nothing tells whether the manifest there now is that object. So neither " +
		"mark the backup nor delete it"
	unknown := "which prune can't tell: neither mark the backup nor delete it, and run prune again once the manifest " +
		"can be read"
	for _, tc := range []struct {
		name  string
		msg   string
		check string // the check that the manifest is the object prune read or sent; "" for none
		then  string // what the message says to do once the check holds, or, without one, instead
	}{
		{"an interrupted compaction's", interruptedCompactionAdvice(bucket, pin), etag, marks},
		{"an interrupted compaction's, read with no ETag", interruptedCompactionAdvice(bucket, unreadPin), "", noETag},
		{"a backup that can't be read", unreadableBackupError(bucket, bak, read, cause).Error(), etag, marks},
		{"an archived backup", archivedBackupError(bucket, bak, read, "the GLACIER storage class", cause).Error(), etag,
			marks + "restore it (S3 RestoreObject)"},
		{"an archived backup, read with no ETag",
			archivedBackupError(bucket, bak, unread, "the GLACIER storage class", cause).Error(), "", noETag},
		{"a backup left beside a version that builds on its parent",
			leftoverBackupError("u2", bucket, key, bak, "run-1", etag, time.Now(), cause).Error(), etag, drops},
		{"a backup left beside a version read with no ETag",
			leftoverBackupError("u2", bucket, key, bak, "run-1", "", time.Now(), cause).Error(), "", noETag},
		{"a compaction that can't be checked", compactionUnchecked("u2", run, bucket, bak, sent, cause).Error(),
			sent.ETag, marks},
		{"a compaction sent with no ETag that can't be checked",
			compactionUnchecked("u2", run, bucket, bak, plain, cause).Error(), "", marks},
		{"a backup this prune can't tell is its own", ownBackupUnknownWarning(bucket, bak, run, cause), "", unknown},
		{"a compaction another command's manifest replaced",
			compactionNotRestored("u2", bucket, key, bak, manifest.ErrManifestChanged).Error(), "", unknown},
		{"an undo another command's manifest stopped",
			undoFailed("u2", run, "u1", bucket, bak, sent, cause, cause, true).Error(), "", unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, c := range testutil.Backticked(tc.msg, "") {
				for _, l := range append(shellLogic, "jq", "gunzip") {
					if strings.Contains(c, l) {
						t.Fatalf("`%s` holds %q, in %s", c, l, tc.msg)
					}
				}
			}
			for _, s := range []string{"BUILDS-ON", "prints COMPACTION"} {
				if strings.Contains(tc.msg, s) {
					t.Errorf("%q, a word of the check by the manifest's content, is in %s", s, tc.msg)
				}
			}
			if !strings.Contains(tc.msg, tc.then) {
				t.Errorf("%q isn't in %s", tc.then, tc.msg)
			}
			switch {
			case tc.check != "":
				// The check names the ETag of the object prune read, or
				// sent, and its command reads back as it is.
				lead := "Check whether it is still that object: read its ETag (`"
				at := strings.Index(tc.msg, lead)
				if at < 0 {
					t.Fatalf("%q isn't in %s", lead, tc.msg)
				}
				rest := tc.msg[at+len(lead):]
				head := rest[:strings.Index(rest, "`")]
				plainCommandsReadBack(t, "`"+head+"`", [][]string{headETagCommand3201(bucket, key)})
				if got, want := comparedETag3201(t, rest), `"`+manifest.ETagValue(tc.check)+`"`; got != want {
					t.Errorf("the check compares the ETag to %s, not %s: %s", got, want, tc.msg)
				}
				if then := strings.Index(rest, ". "+tc.then); then < 0 || strings.Contains(rest[:then], ". If ") {
					t.Errorf("the check isn't followed by %q: %s", tc.then, rest)
				}
				if !strings.Contains(rest, changed) {
					t.Errorf("%q isn't in %s", changed, tc.msg)
				}
			case tc.then == marks:
				// A compaction sent with no ETag is checked by its SHA-256
				// (TestPruneAdvice_CommandsArePlainAndReadBack_3146).
				check := "Check whether it is still that object: " + compactionCheck(bucket, key, "u2", run, plain) +
					". " + marks
				if !strings.Contains(tc.msg, check) {
					t.Errorf("%q isn't in %s", check, tc.msg)
				}
			default:
				for _, branch := range []string{marks, drops, "the backup marks the compaction: "} {
					if strings.Contains(tc.msg, branch) {
						t.Errorf("no branch is taken, and %q is in %s", branch, tc.msg)
					}
				}
			}
		})
	}
}
