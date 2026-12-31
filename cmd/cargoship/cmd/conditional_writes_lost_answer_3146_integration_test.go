//go:build integration

package cmd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// answerLost is a step that sends the first request match picks on to the
// emulator, which stores it, and answers it 500, as when the store's answer
// is lost: the SDK sends the request again.
func answerLost(match func(*http.Request) bool) *raceStep {
	return &raceStep{match: match, serve: func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		next.ServeHTTP(httptest.NewRecorder(), r)
		loseAnswer(w)
	}}
}

// loseAnswer answers a request the emulator stored 500, so the SDK sends it
// again.
func loseAnswer(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>InternalError</Code>`+
		`<Message>cargoship-test 3146</Message></Error>`)
}

// TestPrune_ACompactionAnEarlierAttemptStoredKeepsItsBackup pins the #3146
// review, round 2. The 501 a store answers is to the SDK's last attempt
// only. Here the first attempt of the compacted manifest's If-Match write is
// stored and its answer lost, and the retry is answered 501, as by another
// node of a mixed cluster. The compaction is stored, and prune removed its
// backup, which marks it. Now prune reads the manifest back, and keeps the
// backup unless the manifest is still the one it read: where it is the
// compaction sent, as an unchecked compaction's; where it is another
// command's, or can't be read, saying how to tell whether the backup marks a
// compaction. It exits 1 and deletes nothing.
//
// The review's round 4: a HEAD that finds no manifest, after a GET that
// read another command's, said the version was gone, and to delete the
// backup. Gone is said only when both reads find nothing.
func TestPrune_ACompactionAnEarlierAttemptStoredKeepsItsBackup(t *testing.T) {
	isManifestRead := func(id string, methods ...string) func(*http.Request) bool {
		return func(r *http.Request) bool {
			return slices.Contains(methods, r.Method) &&
				strings.HasSuffix(r.URL.Path, "/uploads/"+id+"/"+manifest.ManifestFileNameGZ)
		}
	}
	anotherCommandStores := func(t *testing.T, e *uploadEmulator, prefix, kept string) *raceStep {
		return &raceStep{match: isManifestWrite(kept), serve: func(w http.ResponseWriter, r *http.Request,
			next http.Handler) {
			next.ServeHTTP(httptest.NewRecorder(), r)
			m := e.manifestOf(t, prefix, kept)
			m.Hostname = "cargoship-test-3146-another-command"
			assert.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
			loseAnswer(w)
		}}
	}
	tests := []struct {
		name string
		// steps are the proxy's after the lost attempt and the 501: the
		// lost attempt's step, the 501's, and upload kept's ID.
		steps func(t *testing.T, e *uploadEmulator, prefix, kept string) []*raceStep
		want  []string
		not   []string
	}{
		{
			name: "the manifest is the compaction sent",
			want: []string{"is compacted, but whether another command, such as balance, changed a version it merges",
				"an earlier attempt of the compacted manifest's write, whose answer was lost, stored it"},
		},
		{
			name: "another command stored over it",
			steps: func(t *testing.T, e *uploadEmulator, prefix, kept string) []*raceStep {
				return []*raceStep{anotherCommandStores(t, e, prefix, kept)}
			},
			want: []string{"may be compacted", "an earlier one, whose answer was lost, may have stored it, or may yet",
				"is neither the manifest prune read", "it may be this prune's compaction"},
		},
		{
			name: "its GET reads another command's, and its HEAD then finds none",
			steps: func(t *testing.T, e *uploadEmulator, prefix, kept string) []*raceStep {
				other := anotherCommandStores(t, e, prefix, kept)
				refuse := notImplementedEvery(afterStep(other, isManifestWrite(kept)))
				none := &raceStep{match: afterStep(refuse, isManifestRead(kept, http.MethodHead)),
					status: http.StatusNotFound, every: true}
				return []*raceStep{other, refuse, none}
			},
			want: []string{"may be compacted", "found an object there that isn't the compaction it sent, and then none",
				"Whether the backup marks a compaction depends on the version's manifest",
				"it may be this prune's compaction"},
			not: []string{"is gone: another command", "No object is at", "the backup marks none: delete it",
				"is gone, so the backup marks no compaction: delete it", "still answers Not Found"},
		},
		{
			name: "its read-back is denied",
			steps: func(t *testing.T, e *uploadEmulator, prefix, kept string) []*raceStep {
				lost := answerLost(isManifestWrite(kept))
				refuse := notImplementedEvery(afterStep(lost, isManifestWrite(kept)))
				denied := &raceStep{match: afterStep(refuse, isManifestRead(kept, http.MethodHead, http.MethodGet)),
					status: http.StatusForbidden, every: true}
				return []*raceStep{lost, refuse, denied}
			},
			want: []string{"may be compacted", "again, to tell, failed", "so that no attempt the store hasn't answered",
				"it may be this prune's compaction"},
		},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("lost-compaction-answer-501-%d", i)
			want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
			pruned, kept := ids[0], ids[1]
			before := e.keys(t, prefix)
			steps := []*raceStep{answerLost(isManifestWrite(kept))}
			if tc.steps != nil {
				steps = tc.steps(t, e, prefix, kept)
			}
			if len(steps) == 1 {
				steps = append(steps, notImplementedEvery(afterStep(steps[0], isManifestWrite(kept))))
			}
			raceProxy(t, steps...)

			out, err := e.pruneKeeping(t, prefix, dataset, 1)
			require.True(t, steps[1].fired.Load(), "the retry is answered 501:\n%s", out)
			assert.Empty(t, e.manifestOf(t, prefix, kept).PreviousManifestID, "the first attempt stored the compaction")
			assert.Len(t, e.backups(t, prefix), 1, "so its backup, which marks it, is kept")
			after := e.keys(t, prefix)
			for _, k := range before {
				assert.Contains(t, after, k, "nothing is deleted")
			}
			assert.Contains(t, versionsUnder(t, e, prefix), pruned, "the version prune was to delete is kept")
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), conditionalWritesUnsupported)
			for _, w := range tc.want {
				assert.Contains(t, err.Error(), w)
			}
			for _, w := range tc.not {
				assert.NotContains(t, err.Error(), w)
			}
			for _, s := range steps {
				s.off.Store(true)
			}
			restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
		})
	}
}

// TestPrune_ABackupAnEarlierAttemptStoredGoesOnA501 pins the same for the
// backup's If-None-Match copy: its first attempt is stored and its answer
// lost, and the retry is answered 501. Prune said that nothing was stored,
// and left the backup, which marks no compaction, so the next prune took it
// for another prune's, and stopped. The backup is this prune's own, by the
// run it records, and goes. But a removal doesn't stop an attempt that
// hasn't landed yet from landing after it (the review, round 3), so the
// error names the backup and the run, says such a backup may still appear,
// and gives the command that deletes it only if it is this run's. Here one
// appears: the next prune names its run, the advice deletes it, and the
// prune after that compacts and prunes.
func TestPrune_ABackupAnEarlierAttemptStoredGoesOnA501(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "lost-backup-answer-501"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	current := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
	bakKey := current + preCompactBackupSuffix
	lost := answerLost(isBackupStore)
	refuse := notImplementedEvery(afterStep(lost, isBackupStore))
	raceProxy(t, lost, refuse)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.True(t, refuse.fired.Load(), "the retry is answered 501:\n%s", out)
	assert.Empty(t, e.backups(t, prefix), "the backup the first attempt stored is this prune's, and goes")
	assert.Equal(t, pruned, e.manifestOf(t, prefix, kept).PreviousManifestID, "the version isn't compacted")
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	msg := err.Error()
	assert.Contains(t, msg, conditionalWritesUnsupported)
	assert.NotContains(t, msg, "nothing was stored", "an earlier attempt may have stored it")
	assert.Contains(t, msg, "s3://"+e.bucket+"/"+bakKey)
	assert.Contains(t, msg, "may still appear")
	run := regexp.MustCompile(compactionRunMetaKey + `=([A-Za-z0-9]+)`).FindStringSubmatch(msg)
	require.Len(t, run, 2, "the error names this run's token: %s", msg)
	assert.Contains(t, msg, fmt.Sprintf("`aws s3api head-object --bucket %s --key %s`", shellArg(e.bucket),
		shellArg(bakKey)), "the command that reads the run the backup records")
	assert.Contains(t, msg, "in any letter case", "as a store may send the metadata's name")
	assert.Contains(t, msg, fmt.Sprintf("equal to %s, it is this prune's: delete it (`aws s3 rm %s`)", run[1],
		shellArg("s3://"+e.bucket+"/"+bakKey)), "and the one that deletes it, if it is this run's")

	// An attempt lands after the error: this run's backup appears.
	ctx := context.Background()
	_, cerr := e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(bakKey),
		CopySource: aws.String(e.bucket + "/" + current), MetadataDirective: types.MetadataDirectiveReplace,
		Metadata: map[string]string{compactionRunMetaKey: run[1]}, ContentType: aws.String("application/json"),
		ContentEncoding: aws.String("gzip")})
	require.NoError(t, cerr)
	refuse.off.Store(true)
	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	require.Error(t, err, "the backup stops the next prune:\n%s", out)
	assert.Contains(t, err.Error(), "another prune is compacting upload "+kept)
	assert.Contains(t, err.Error(), compactionRunMetaKey+"="+run[1], "which names the run that stored it")

	// The advice, followed: the backup records this run's token, so it goes.
	head, herr := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(bakKey)})
	require.NoError(t, herr)
	require.Equal(t, run[1], head.Metadata[compactionRunMetaKey])
	_, derr := e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(bakKey)})
	require.NoError(t, derr)
	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, "no backup is left to stop the next prune:\n%s", out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestPrune_AVersionDeletedBeforeThe501KeepsItsBackup pins the review's
// round 3 for a version another command deleted while prune ran: its
// manifest is gone when the store answers the compacted write 501. The read
// back found nothing, and prune said that reading it failed, and gave advice
// whose check of a manifest that isn't there never completes. It now says the
// version is gone, as compactionNotRestored and undoFailed do, keeps the
// backup, and says to delete it once the key is still gone.
func TestPrune_AVersionDeletedBeforeThe501KeepsItsBackup(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "deleted-before-501"
	_, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	kept := ids[1]
	current := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
	deleted := &raceStep{match: isManifestWrite(kept), serve: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
		_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(current)})
		assert.NoError(t, err)
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NotImplemented</Code>`+
			`<Message>cargoship-test 3146</Message></Error>`)
	}}
	raceProxy(t, deleted)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.True(t, deleted.fired.Load(), "the store answered the compacted write 501:\n%s", out)
	assert.Len(t, e.backups(t, prefix), 1, "the backup is kept: an attempt of the write can still land")
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), conditionalWritesUnsupported)
	assert.Contains(t, err.Error(), "is gone: another command, such as delete, removed the version while prune ran")
	assert.Contains(t, err.Error(), "still answers Not Found")
	assert.Contains(t, err.Error(), "is gone, so the backup marks no compaction: delete it")
	assert.NotContains(t, err.Error(), "to tell, failed")
}
