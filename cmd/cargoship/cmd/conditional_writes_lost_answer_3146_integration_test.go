//go:build integration

package cmd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
func TestPrune_ACompactionAnEarlierAttemptStoredKeepsItsBackup(t *testing.T) {
	isManifestRead := func(id string) func(*http.Request) bool {
		return func(r *http.Request) bool {
			return (r.Method == http.MethodHead || r.Method == http.MethodGet) &&
				strings.HasSuffix(r.URL.Path, "/uploads/"+id+"/"+manifest.ManifestFileNameGZ)
		}
	}
	tests := []struct {
		name string
		// steps are the proxy's after the lost attempt and the 501: the
		// lost attempt's step, the 501's, and upload kept's ID.
		steps func(t *testing.T, e *uploadEmulator, prefix, kept string) []*raceStep
		want  []string
	}{
		{
			name: "the manifest is the compaction sent",
			want: []string{"is compacted, but whether another command, such as balance, changed a version it merges",
				"an earlier attempt of the compacted manifest's write, whose answer was lost, stored it"},
		},
		{
			name: "another command stored over it",
			steps: func(t *testing.T, e *uploadEmulator, prefix, kept string) []*raceStep {
				return []*raceStep{{match: isManifestWrite(kept), serve: func(w http.ResponseWriter, r *http.Request,
					next http.Handler) {
					next.ServeHTTP(httptest.NewRecorder(), r)
					m := e.manifestOf(t, prefix, kept)
					m.Hostname = "cargoship-test-3146-another-command"
					assert.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
					loseAnswer(w)
				}}}
			},
			want: []string{"may be compacted", "an earlier one, whose answer was lost, may have stored it",
				"it may be this prune's compaction"},
		},
		{
			name: "its read-back is denied",
			steps: func(t *testing.T, e *uploadEmulator, prefix, kept string) []*raceStep {
				lost := answerLost(isManifestWrite(kept))
				refuse := notImplementedEvery(afterStep(lost, isManifestWrite(kept)))
				denied := &raceStep{match: afterStep(refuse, isManifestRead(kept)), status: http.StatusForbidden,
					every: true}
				return []*raceStep{lost, refuse, denied}
			},
			want: []string{"may be compacted", "again, to tell, failed", "it may be this prune's compaction"},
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
// run it records, and goes; the next prune compacts and prunes.
func TestPrune_ABackupAnEarlierAttemptStoredGoesOnA501(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "lost-backup-answer-501"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	lost := answerLost(isBackupStore)
	refuse := notImplementedEvery(afterStep(lost, isBackupStore))
	raceProxy(t, lost, refuse)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.True(t, refuse.fired.Load(), "the retry is answered 501:\n%s", out)
	assert.Empty(t, e.backups(t, prefix), "the backup the first attempt stored is this prune's, and goes")
	assert.Equal(t, pruned, e.manifestOf(t, prefix, kept).PreviousManifestID, "the version isn't compacted")
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), conditionalWritesUnsupported)
	assert.NotContains(t, err.Error(), "nothing was stored", "an earlier attempt may have stored it")

	refuse.off.Store(true)
	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, "no backup is left to stop the next prune:\n%s", out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}
