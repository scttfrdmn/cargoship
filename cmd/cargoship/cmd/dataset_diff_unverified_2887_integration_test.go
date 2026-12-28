//go:build integration

package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDatasetDiff_ASameSizeReStoreWithoutChecksums pins #2887 end to end:
// two syncs with --no-file-checksums, the second after a.txt changed at the
// same size, store a.txt again, and dataset diff said nothing changed. It
// lists a.txt as modified, unverified, in its text and in --json, and b.txt,
// which the second sync didn't store, as unchanged.
func TestDatasetDiff_ASameSizeReStoreWithoutChecksums(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := fmt.Sprintf("diff2887-%d", time.Now().UnixNano())
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2887 a, one\n", "b.txt": "cargoship-test 2887 b\n"})
	require.NoError(t, e.sync(t, src, prefix, "--no-file-checksums"))
	touchFile(t, src, "a.txt", "cargoship-test 2887 a, two\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--no-file-checksums"))
	vs := e.versions2662(t, prefix)
	require.Len(t, vs, 2)

	diff := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		c := newDatasetDiffCmd()
		c.SetArgs(append([]string{"s3://" + e.bucket + "/" + prefix, "--dataset-id", vs[0].DatasetID,
			"--from", "1", "--to", "2", "--region", testRegion}, args...))
		c.SetOut(&out)
		c.SetErr(&out)
		c.SilenceUsage = true
		require.NoError(t, c.Execute(), out.String())
		return out.String()
	}
	text := diff()
	t.Log(text)
	assert.Contains(t, text, "~1 modified (1 unverified)  =1 unchanged")
	assert.Regexp(t, `~ .*/a\.txt \(unverified: stored again at the same size`, text)

	var doc struct {
		Modified   []string `json:"modified"`
		Unverified []string `json:"modified_unverified"`
		Unchanged  int      `json:"unchanged"`
	}
	require.NoError(t, json.Unmarshal([]byte(diff("--json")), &doc))
	require.Len(t, doc.Modified, 1)
	assert.Regexp(t, `/a\.txt$`, doc.Modified[0])
	assert.Equal(t, doc.Modified, doc.Unverified)
	assert.Equal(t, 1, doc.Unchanged)
}
