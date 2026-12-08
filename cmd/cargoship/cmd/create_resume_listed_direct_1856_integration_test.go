//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestCreateUploadResume_AListedDirectUploadRefusesChunkFlags pins #1856, a
// gap in #1798's refusal. A direct upload stored its first object and was
// interrupted before its first partial-manifest save, and is resumed where
// it has no local resume state (another host, or after `resume clean`). Only
// the object under files/ shows how it stores its files. `create upload
// --resume` with --shards or --chunk-size-mb said it packed every file into
// chunks, and the pipeline, finding the object, resumed it direct, so the
// flag was ignored. It exits 2 now, as with a state or a partial manifest
// that records the mode, and says nothing of chunks. An upload whose objects
// are chunks, or that stored none, still takes the flags.
func TestCreateUploadResume_AListedDirectUploadRefusesChunkFlags(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t) // automatic mode would go direct
	data, err := os.ReadFile(filepath.Join(src, "a.txt"))
	require.NoError(t, err)
	for i, tc := range []struct {
		name   string
		args   []string
		stored string // the key, under the upload, of the object the interrupted run stored; "" for none
		refuse bool
	}{
		{"direct, --shards", []string{"--shards", "4"}, "files/a.txt", true},
		{"direct, --chunk-size-mb", []string{"--chunk-size-mb", "5"}, "files/a.txt", true},
		{"chunked, --shards", []string{"--shards", "4"}, "shard-0/chunk-0.tar", false},
		{"nothing stored, --shards", []string{"--shards", "4"}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := "create-resume-listed-1856-" + string(rune('a'+i))
			id := "20261207-listed1856" + string(rune('a'+i))
			if tc.stored != "" {
				_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
					Key: aws.String(manifest.UploadKey(prefix, id, tc.stored)), Body: strings.NewReader(string(data))})
				require.NoError(t, err)
			}
			before := e.keys(t, prefix)

			out, err := e.createUploadLoud(t, append([]string{src, "--prefix", prefix, "--resume", "--upload-id", id}, tc.args...)...)
			if !tc.refuse {
				require.NoError(t, err, out)
				assert.Contains(t, out, tc.args[0]+" shapes "+chunkFlagNotice, "it says the flag packs into chunks")
				ms := e.manifestsUnder(t, prefix)
				require.Len(t, ms, 1)
				assert.Positive(t, ms[0].TotalChunks, "the upload is in chunks")
				return
			}
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.EqualError(t, err, "usage error: upload "+id+" stores each file as its own object, in no chunk, and "+
				tc.args[0]+" shapes chunks; resume it without them, or run without --resume to start a new upload")
			assert.NotContains(t, out, chunkFlagNotice, "a refused resume says nothing of packing into chunks")
			assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded or deleted")
		})
	}
}
