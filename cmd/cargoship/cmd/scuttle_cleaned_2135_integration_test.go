//go:build integration

package cmd

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestScuttle_SaysWhatItLeavesUnderTheCleanedPrefixAndKeepsItsEntryOpen pins
// #2135 end to end. A direct upload before #2052 to s3://b/x//y stored its
// manifest at x//y/uploads/<id>/ and its files at x/y/uploads/<id>/files/…,
// under the prefix path.Join cleaned. A scuttle of x//y deleted the
// manifest, said nothing of the files, which it doesn't delete and are billed
// still, and closed the upload's entry whole. It names them now, in a dry
// run, before it asks to confirm and in its summary ("Left stored"), and the
// entry stays open on them.
//
// The emulator before v0.136.0 kept an object's body at one path for x//y/k
// and x/y/k (#2142): the upload here holds no key under both, as
// asBeforeTheFix2052 lays it out, so none shared a body there either.
func TestScuttle_SaysWhatItLeavesUnderTheCleanedPrefixAndKeepsItsEntryOpen(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	top := fmt.Sprintf("scuttle-2135-%d", time.Now().UnixNano())
	prefix := top + "//y"
	id := e.uploadedIDWith(t, writeSourceTree(t, files2052), prefix, "--force-direct-upload", "--project", "p")
	e.asBeforeTheFix2052(t, prefix, id)
	cleaned := manifest.UploadKey(top+"/y", id, "")
	files := e.keys(t, strings.TrimSuffix(cleaned, "/"))
	require.Len(t, files, len(files2052), "the files are under the prefix cleaned")
	open := openEntriesOf(t, id)
	require.NotEmpty(t, open, "the upload is billed")
	advice := "cargoship scuttle --bucket " + e.bucket + " --prefix " + cleaned

	out, err := runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", prefix, "--dry-run", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Stored outside the prefix, so scuttle doesn't delete them", "a dry run says so")
	assert.Contains(t, out, fmt.Sprintf("2 objects (%s) under s3://%s/%s", bytesOf2052(), e.bucket, cleaned))
	assert.Contains(t, out, advice)

	out, err = runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", prefix, "--force", "--region", testRegion)
	require.NoError(t, err, out)
	t.Log(out)
	assert.Contains(t, out, "✅ Scuttle complete!")
	assert.Contains(t, out, advice, "it says so before it deletes")
	assert.Contains(t, out, "Left stored:      2 objects ("+bytesOf2052()+") of 1 upload, under the prefix with its // or . or .. collapsed")
	assert.Empty(t, e.keys(t, prefix), "everything under the prefix is deleted")
	assert.Equal(t, files, e.keys(t, strings.TrimSuffix(cleaned, "/")), "nothing under the prefix cleaned is")
	assert.Equal(t, open, openEntriesOf(t, id), "the entry stays open on the files stored")
}

// bytesOf2052 is what files2052 hold, as scuttle shows it.
func bytesOf2052() string {
	n := 0
	for _, body := range files2052 {
		n += len(body)
	}
	return fmt.Sprintf("%d B", n)
}
