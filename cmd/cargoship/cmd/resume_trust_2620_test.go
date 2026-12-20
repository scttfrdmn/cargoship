package cmd

import (
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
