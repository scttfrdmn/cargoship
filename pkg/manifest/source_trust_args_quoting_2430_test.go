package manifest

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
)

// TestManifestKeyError_TrustArgsQuoteEachKeyForTheShell pins #2430's merge
// of #2421's review 7, which quotes each value a key refusal's command gives
// a flag (shellarg.Quote). trustArgs and trustIt name the keys a refusal
// says to trust: a read's and a writer's --trust-manifest-key flags, which a
// user pastes, or, for a fleet agent, the config's list. The flag form named
// each key as it is, so with #2421's quoting merged in, the refusals that
// name a key through them lost it again. Each key is now quoted in the flag
// form. The config's list names them as they are: no shell reads it.
func TestManifestKeyError_TrustArgsQuoteEachKeyForTheShell(t *testing.T) {
	const (
		k  = "arn:aws:kms:us-west-2:111122223333:key/it's one"
		k2 = "arn:aws:kms:us-west-2:111122223333:key/$(id)"
	)
	flags := &ManifestKeyError{}
	assert.Equal(t, "pass --trust-manifest-key "+shellarg.Quote(k)+" --trust-manifest-key "+shellarg.Quote(k2),
		flags.trustArgs(k, k2))
	assert.Equal(t, "pass --trust-manifest-key "+shellarg.Quote(k)+" on each run", flags.trustIt(k))
	if runtime.GOOS != "windows" {
		assert.Equal(t, `pass --trust-manifest-key 'arn:aws:kms:us-west-2:111122223333:key/it'\''s one' `+
			`--trust-manifest-key 'arn:aws:kms:us-west-2:111122223333:key/$(id)'`, flags.trustArgs(k, k2))
	}

	const where = "the config's trust_manifest_keys"
	listed := &ManifestKeyError{TrustIn: where}
	assert.Equal(t, "list "+k+" and "+k2+" in "+where, listed.trustArgs(k, k2))
	assert.Equal(t, "list "+k+" in "+where+", for each cycle", listed.trustIt(k))

	// And in the refusals that name the flags through them, each key of each
	// is quoted, as each other value a command there names is.
	for _, e := range []*ManifestKeyError{
		{UploadID: "v1", Location: "s3://b/p/uploads/v1/m", Key: k, Want: k2, Over: "v2", Keyless: true},
		{UploadID: "v2", Location: "s3://b/p/uploads/v2/m", Key: k, Want: k2, Parent: "v1", Sealed: true},
		{UploadID: "v1", Location: "s3://b/p/uploads/v1/m", Key: k, Over: "v2", Alias: "alias/mine",
			OverLocation: "s3://b/p/uploads/v2/manifest.json.gz"},
		{UploadID: "v1", Location: "s3://b/p/uploads/v1/m", Writer: k2, Key: k, Want: k2, Over: "v2"},
	} {
		msg := e.Error()
		assert.NotContains(t, msg, "--trust-manifest-key "+k, msg)
		assert.NotContains(t, msg, "--trust-manifest-key "+k2, msg)
		assert.Contains(t, msg, "--trust-manifest-key "+shellarg.Quote(k), msg)
	}
}
