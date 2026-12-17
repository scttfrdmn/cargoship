package cmd

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
	"github.com/stretchr/testify/assert"
)

// TestRetryCheckHint_SaidOnce pins the #2404 review's round 5, nit 5. A
// read's ManifestUncheckedError ended "run the command again", and the
// hint each command appends to it, retryCheckHint, ends so too: it was said
// twice. A download's hint (jobTrustHint) took the hint for one that names
// a flag, and went on "…, and run it again as before: this job's restore
// left out …", for an error that names none. Now the hint alone says it,
// once, and a download's names the restore, as before, only for a flag.
func TestRetryCheckHint_SaidOnce(t *testing.T) {
	unchecked := &manifest.ManifestUncheckedError{UploadID: "v1", Location: "s3://b/p/uploads/v1/manifest.json.gz",
		Err: errors.New("HEAD s3://b/p/uploads/v1/shard-0/chunk-0.tar.zst: api error SlowDown")}
	leftOut := &restore.Job{RefusedChunkKeys: []string{"p/a"}}

	for name, msg := range map[string]string{
		"restore":                  fmt.Sprintf("restore refused: %v; %s", unchecked, manifestTrustHint(unchecked)),
		"restore jobs download":    fmt.Sprintf("restore refused: %v; %s", unchecked, jobTrustHint(unchecked, &restore.Job{})),
		"a job that left some out": fmt.Sprintf("restore refused: %v; %s", unchecked, jobTrustHint(unchecked, leftOut)),
	} {
		assert.Equal(t, 1, strings.Count(msg, "run the command again"), "%s: %s", name, msg)
	}
	assert.Equal(t, retryCheckHint, jobTrustHint(unchecked, leftOut), "it names no flag, so nothing to pass the restore")

	// With a refusal, the flag is the restore's, and the retry comes last.
	plain := &manifest.UnauthenticatedManifestError{UploadID: "v2"}
	hint := jobTrustHint(errors.Join(plain, unchecked), leftOut)
	assert.Contains(t, hint, trustPlaintextHint+" to `cargoship restore`, and run it again as before: this job's restore left out 1 object(s)")
	assert.True(t, strings.HasSuffix(hint, "; "+retryCheckHint), "the retry last: %s", hint)
	assert.Equal(t, 1, strings.Count(hint, "run the command again"), hint)
}
