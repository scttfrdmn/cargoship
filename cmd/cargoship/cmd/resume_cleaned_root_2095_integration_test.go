//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResume_AModelessStateOfADirectUploadStoredUnderThePrefixCleaned pins
// #2095 item 3 through `create upload --resume` and `upload --resume`. A
// direct run before #2052 under x//j stored its files under the prefix
// path.Join cleaned, x/j/uploads/<id>/files/, and one stopped before its
// first partial-manifest save left nothing at x//j/uploads/<id>/. With a
// local state that records no mode, as v0.46.0 and earlier saved it, only the
// objects say how it stores its files (#2022), and the listing of the
// upload's root found none: each command took a chunk flag, and resumed into
// chunks, leaving the direct object named by no manifest, and billed. The
// files/ root under the prefix cleaned is listed too now, so the flag is
// refused, exit 2, and nothing is stored or deleted.
func TestResume_AModelessStateOfADirectUploadStoredUnderThePrefixCleaned(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t) // automatic mode would go direct
	data, err := os.ReadFile(filepath.Join(src, "a.txt"))
	require.NoError(t, err)
	for i, rc := range modelessResumes {
		t.Run(rc.name, func(t *testing.T) {
			parent := fmt.Sprintf("resume-cleaned-2095-%c", 'a'+i)
			prefix := parent + "//j"
			id := fmt.Sprintf("20261208-cleaned2095%c", 'a'+i)
			e.saveInterruptedState(t, src, prefix, id, "")
			_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
				Key:  aws.String(parent + "/j/uploads/" + id + "/files/a.txt"), // as the run before #2052 keyed it
				Body: bytes.NewReader(data)})
			require.NoError(t, err)
			before := e.keys(t, parent)

			out, err := rc.run(t, e, src, prefix, id)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, " stores each file as its own object, in no chunk, and ")
			assert.ErrorContains(t, err, rc.flag, "names the flag")
			assert.NotContains(t, out, chunkFlagNotice, "a refused resume says nothing of packing into chunks")
			assert.ElementsMatch(t, before, e.keys(t, parent), "nothing is uploaded or deleted")
		})
	}
}
