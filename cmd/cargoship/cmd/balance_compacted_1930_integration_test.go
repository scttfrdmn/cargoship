//go:build integration

package cmd

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_ACompactedVersionRestoresByteIdentical pins #1930. A version
// that dataset prune compacted holds the chunks of every version it merged,
// and each upload numbers its chunks from 0, so two of them are chunk 0 of
// shard 0 (#1451). Balance found the chunk a file it moved is in by that ID,
// read the file from the first chunk with it, and stored those bytes as the
// file: a file of v2 with v1's bytes where v1's chunk holds the file at the
// same size, or a balance that failed where it doesn't. A chunk is the object
// its key names, as restore and verify --deep find it, so balance reads each
// file from the chunk its own key names. Of four files, v2 changes three, so
// the compaction names three in v2's chunk and one in v1's, and balance
// moves v2's three: by ID, it reads them from the first chunk 0 of shard 0.
//
// #2659: a balance moves only the version's own files, so v1's f003.dat
// stays in v1's chunk. v2 changed the two larger, and balance moved three
// files, from both chunks. Now the by-ID read misreads v2's files only when
// v1's chunk is the first (its upload ID sorts first, as it does about half
// the time); TestExecuteRebalancing_ReadsEachFileFromTheChunkItsKeyNames
// pins it every time.
func TestBalance_ACompactedVersionRestoresByteIdentical(t *testing.T) {
	for _, tc := range []struct {
		name string
		sync []string
	}{
		{"with a checksum per file", nil},
		// Without one, nothing but the chunk's digest vouches for a file,
		// and balance writes the digest of the chunk it builds.
		{"without one", []string{"--no-file-checksums"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "balance-compacted-1930"
			body := func(tag string, size int) string {
				b := make([]byte, size)
				_, err := rand.Read(b)
				require.NoError(t, err)
				return tag + string(b)
			}
			want := map[string]string{}
			for i := range 4 {
				// #2629: the smaller two of 4 KiB, so that moving one of the larger,
				// from v2's chunk, still lowers the imbalance.
				want[fmt.Sprintf("f%03d.dat", i)] = body("v1", []int{16, 16, 4, 4}[i]*1024)
			}
			src := writeSourceTree(t, want)
			args := append([]string{"--shard-count", "4"}, tc.sync...)
			require.NoError(t, e.sync(t, src, prefix, args...))
			for _, name := range []string{"f000.dat", "f001.dat", "f002.dat"} {
				want[name] = body("v2", 16*1024)
				p := filepath.Join(src, name)
				require.NoError(t, os.WriteFile(p, []byte(want[name]), 0o600))
				mt := time.Now().Add(10 * time.Minute)
				require.NoError(t, os.Chtimes(p, mt, mt))
			}
			require.NoError(t, e.sync(t, src, prefix, args...))
			vs := deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 2)
			kept := vs[1].UploadID
			require.Equal(t, vs[0].UploadID, vs[1].PreviousManifestID)
			dataset, err := manifest.DatasetIDOf(t.Context(), vs[0], nil)
			require.NoError(t, err)
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + kept

			out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", dataset,
				"--keep-last", "1", "--force", "--region", testRegion)
			require.NoError(t, err, out)
			require.Contains(t, out, "Compacted upload "+kept)
			compacted, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, kept)
			require.NoError(t, err)
			ids := map[[2]int][]string{}
			for _, c := range compacted.Chunks {
				ids[[2]int{c.ShardID, c.ID}] = append(ids[[2]int{c.ShardID, c.ID}], c.S3Key)
			}
			require.Len(t, ids[[2]int{0, 0}], 2, "the compaction names two chunks 0 of shard 0: %v", ids)
			restoresAll(t, url, want)

			out, err = runOut(t, NewBalanceCmd(), url, "--execute", "--yes", "--region", testRegion)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Files moved:       3")

			restoresAll(t, url, want)
			out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Deep verification PASS")
		})
	}
}
