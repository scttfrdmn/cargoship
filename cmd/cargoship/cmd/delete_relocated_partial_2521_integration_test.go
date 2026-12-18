//go:build integration

package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDelete_NamesTheCopyOfAnInterruptedUploadItDeletes pins #2521. A copy of
// an interrupted upload under another upload ID has a partial manifest that
// records the original's ID, which --allow-relocated doesn't re-key, as it
// re-keys a final manifest. Delete of the copy, with --allow-relocated,
// deletes only the copy's own objects, but its summary said "Will delete
// interrupted upload: <the original's ID>", where the user checks what is
// deleted. It names the copy, and the upload its partial manifest records,
// which the delete doesn't touch.
func TestDelete_NamesTheCopyOfAnInterruptedUploadItDeletes(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "delete-relocated-partial-2521"
	const copyID = "20261217-2521000000c0ffee"
	m, _ := e.uploadChunked(t, prefix)
	e.interruptUpload(t, prefix, m.UploadID)
	orig, copied := prefix+"/uploads/"+m.UploadID, prefix+"/uploads/"+copyID
	for _, k := range e.keys(t, orig) {
		e.put2141(t, copied+strings.TrimPrefix(k, orig), e.objectBody(t, k))
	}
	require.NotEmpty(t, e.keys(t, copied))
	staleListing(t, nil)
	before := e.keys(t, orig)

	url := "s3://" + e.bucket + "/" + copied
	want := "\n⚠️  Will delete interrupted upload: " + copyID + " (its partial manifest was copied or moved from upload " +
		m.UploadID + ", which is not touched)\n"
	for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
		out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion, "--allow-relocated"}, args...)...)
		require.NoError(t, err, "%v:\n%s", args, out)
		assert.Contains(t, out, want, "%v", args)
		assert.NotContains(t, out, "Will delete interrupted upload: "+m.UploadID, "%v", args)
	}
	assert.Empty(t, e.keys(t, copied), "the copy's objects are deleted")
	assert.Equal(t, before, e.keys(t, orig), "the original's are left")
}
