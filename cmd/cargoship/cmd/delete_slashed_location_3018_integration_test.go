//go:build integration

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestDeleteDryRun_FindsASlashedPrefixUploadAtItsRecordedLocation pins the
// #3018 review, round 2: a reservation records its upload's location as
// cost.UploadLocation gives it, its slashes trimmed, so the advice's dry run
// of an upload a sync before v0.44.0 stored for s3://b/p/, under
// p//uploads/<id>/ (manifest.LegacySlashedKey), is of s3://b/p. When
// nothing of it is under p/uploads/<id>/, a dry run there that said nothing
// else is stored would release a reservation whose data is still stored,
// counted by nothing. It finds what is under p//uploads/<id>/, an object or
// an open multipart upload, and doesn't say that.
func TestDeleteDryRun_FindsASlashedPrefixUploadAtItsRecordedLocation(t *testing.T) {
	for name, store := range map[string]func(e *uploadEmulator, t *testing.T, key string){
		"an object":                func(e *uploadEmulator, t *testing.T, key string) { e.putObject(t, key, "chunk 3018") },
		"an open multipart upload": func(e *uploadEmulator, t *testing.T, key string) { e.openMultipart(t, key) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix, id = "slashed3018", "20250101-0000000000003018"
			key := prefix + "//uploads/" + id + "/shard-0/chunk-000000.tar.zst"
			store(e, t, key)
			staleListing(t, nil) // each written long ago

			location := cost.UploadLocation(e.bucket, prefix+"/")
			assert.Equal(t, "s3://"+e.bucket+"/"+prefix, location, "the location a gate records for s3://b/p/")
			out, err := runOut(t, NewDeleteCmd(), location+"/uploads/"+id, "--region", testRegion, "--dry-run")
			t.Log(out)
			text := out
			if err != nil {
				text += "\n" + err.Error()
			}
			assert.NotContains(t, text, "nothing else is stored under its uploads/"+id+"/; check the upload ID and the prefix",
				"the release rule takes that to release the reservation")
			assert.Contains(t, text, "Will delete upload with no manifest: "+id)
			assert.Contains(t, text, "s3://"+e.bucket+"/"+key, "it names what is stored")
		})
	}
}
