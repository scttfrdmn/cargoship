package cmd

import (
	"errors"
	"io"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_TrustFlagsNeedAVersion: `cargoship resume` takes
// --trust-plaintext-manifest and --trust-manifest-key for the version an
// incremental upload builds on (#2620), and refuses either, as a usage error,
// for an upload that builds on none, where it would be taken and do nothing.
func TestResume_TrustFlagsNeedAVersion(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags []string
		want  string
	}{
		{"--trust-manifest-key", []string{"--trust-manifest-key", "arn:aws:kms:us-east-1:111122223333:key/k1"},
			"--trust-manifest-key applies only for an upload that builds on a version"},
		{"--trust-plaintext-manifest", []string{"--trust-plaintext-manifest"},
			"--trust-plaintext-manifest applies only for an upload that builds on a version"},
		{"both", []string{"--trust-plaintext-manifest", "--trust-manifest-key", "arn:aws:kms:us-east-1:111122223333:key/k1"},
			"--trust-plaintext-manifest, --trust-manifest-key apply only for an upload that builds on a version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := saveUnencryptedState(t)
			_, err := runRoot(t, append([]string{"resume", id, "--ignore-budget"}, tc.flags...)...)
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, tc.want)
			assert.ErrorContains(t, err, "upload "+id+" builds on none")
		})
	}

}

// TestSyncInterrupted_NamesTheTrustToResumeWith: a sync that builds on a
// version and was told to trust it says to resume with the same trust
// (#2620); `cargoship resume <id>` alone refused that version.
func TestSyncInterrupted_NamesTheTrustToResumeWith(t *testing.T) {
	stop := &InterruptedError{Signal: syscall.SIGINT, UploadID: "u2"}
	for _, tc := range []struct {
		name     string
		prev     string
		plain    bool
		keys     []string
		want     string
		wantNone bool
	}{
		{"a trusted key", "u1", false, []string{"alias/k1"}, "run `cargoship resume u2 --trust-manifest-key alias/k1` to", false},
		{"two keys", "u1", false, []string{"alias/k1", "arn:aws:kms:us-east-1:1:key/k 2"},
			"run `cargoship resume u2 --trust-manifest-key alias/k1 --trust-manifest-key 'arn:aws:kms:us-east-1:1:key/k 2'` to", false},
		{"a trusted plaintext version", "u1", true, nil, "run `cargoship resume u2 --trust-plaintext-manifest` to", false},
		{"no trust given", "u1", false, nil, "run `cargoship resume u2` to", true},
		{"no version to build on", "", true, []string{"alias/k1"}, "run `cargoship resume u2` to", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := &syncInterruptedError{InterruptedError: stop, partial: true, saved: true, started: true,
				trust: resumeTrustFlags(tc.prev, tc.plain, tc.keys)}
			assert.ErrorContains(t, err, tc.want)
			if tc.wantNone {
				assert.NotContains(t, err.Error(), "--trust-")
			}
		})
	}
}

// TestResume_NamesItselfWithItsTrust pins #2620 review finding 2: each
// `cargoship resume` command a resume names, to run again after a refusal,
// a failure or an interrupt, repeats the trust flags it was given. Without
// them that command refuses the version they trust; and a refusal of a key
// deeper in the chain named the new key alone, whose run then refused the
// first.
func TestResume_NamesItselfWithItsTrust(t *testing.T) {
	const k1, k0 = "arn:aws:kms:us-east-1:111122223333:key/k1", "arn:aws:kms:us-east-1:111122223333:key/k0"
	on := &resume.UploadState{UploadID: "U", Settings: &resume.UploadSettings{PreviousUploadID: "P"}}
	flags := resumeTrust(on, prevFile{trustKeys: []string{k1}})
	assert.Equal(t, " --trust-manifest-key "+k1, flags)
	assert.Equal(t, " --trust-plaintext-manifest", resumeTrust(on, prevFile{trust: true}))
	assert.Empty(t, resumeTrust(&resume.UploadState{UploadID: "U"}, prevFile{trustKeys: []string{k1}}),
		"an upload that builds on no version takes none")
	assert.Empty(t, resumeTrust(on, prevFile{}))

	way := incrementalWay{resumed: "U", by: resumeByCommand, flags: flags}
	assert.Equal(t, "`cargoship resume U --trust-manifest-key "+k1+"`", way.again("U"))
	assert.Contains(t, way.trustKey(k0), "run `cargoship resume U --trust-manifest-key "+k1+" --trust-manifest-key "+k0+"`")
	assert.Contains(t, way.trust(), "run `cargoship resume U --trust-manifest-key "+k1+" --trust-plaintext-manifest`")
	assert.Equal(t, "`cargoship resume U`", incrementalWay{resumed: "U", by: resumeByCommand}.again("U"))

	err := resumeFailure(io.Discard, "U", flags, &pipeline.Result{Errors: []error{errors.New("boom")}})
	assert.ErrorContains(t, err, "run `cargoship resume U --trust-manifest-key "+k1+"` again")
	err = &resumeInterruptedError{InterruptedError: &InterruptedError{Signal: syscall.SIGTERM, UploadID: "U"}, flags: flags}
	assert.ErrorContains(t, err, "run `cargoship resume U --trust-manifest-key "+k1+"` to continue it")
	assert.Equal(t, ExitTerminated, ExitCode(err))
}

// TestSyncInterrupted_StoredNothingNamesTheTrust pins the merge of #2620 and
// #2627: a sync that saved its resume state but stored nothing names
// `cargoship resume U`, which starts the upload over (#2627). For a sync run
// with --trust-manifest-key, that command refuses the version the sync was
// told to trust, so it names the flags too, as the other cases do (#2620).
func TestSyncInterrupted_StoredNothingNamesTheTrust(t *testing.T) {
	const k1 = "arn:aws:kms:us-east-1:111122223333:key/k1"
	err := &syncInterruptedError{InterruptedError: &InterruptedError{Signal: syscall.SIGINT, UploadID: "u2"},
		partial: true, saved: true, trust: resumeTrustFlags("u1", false, []string{k1})}
	assert.ErrorContains(t, err, "so `cargoship resume u2 --trust-manifest-key "+k1+"` starts the upload over")
	assert.ErrorContains(t, err, "`cargoship resume clean u2` removes the state", "the clean takes no trust")

	err.trust = ""
	assert.ErrorContains(t, err, "so `cargoship resume u2` starts the upload over")
}
