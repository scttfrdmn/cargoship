//go:build integration

package cmd

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// chunkedOver2688 replaces the manifest of upload id under prefix with a
// chunked one, as anyone who may PutObject under the prefix can: that of a
// chunked upload of src to another prefix, under scratch, recording id, its
// chunks stored again in id's root under prefix. It returns the keys of the
// chunks it stored there.
func (e *uploadEmulator) chunkedOver2688(t *testing.T, src, prefix, id, scratch string) []string {
	t.Helper()
	out, err := runOut(t, NewUploadCmd(), src, "s3://"+e.bucket+"/"+scratch, "--region", testRegion, "--ignore-budget",
		"--direct-upload=false")
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, scratch)
	require.Len(t, ms, 1)
	m := ms[0]
	require.NotEmpty(t, m.Chunks)
	from := m.UploadID
	var stored []string
	for i := range m.Chunks {
		c := &m.Chunks[i]
		_, rest, ok := strings.Cut(c.S3Key, "uploads/"+from+"/")
		require.True(t, ok, "chunk key %q", c.S3Key)
		body := e.object(t, manifest.UploadKey(scratch, from, rest))
		to := manifest.UploadKey(prefix, id, rest)
		e.putObject(t, to, string(body))
		stored = append(stored, to)
		c.S3Key = strings.Replace(c.S3Key, from, id, 1)
		if strings.HasPrefix(c.S3Key, scratch+"/") {
			c.S3Key = prefix + strings.TrimPrefix(c.S3Key, scratch)
		}
	}
	for i := range m.Shards {
		m.Shards[i].Prefix = manifest.UploadKey(prefix, id, fmt.Sprintf("shard-%d", m.Shards[i].ID))
		for j, k := range m.Shards[i].ChunkKeys {
			m.Shards[i].ChunkKeys[j] = strings.Replace(k, from, id, 1)
		}
	}
	m.UploadID, m.DatasetID, m.Prefix = id, id, prefix
	require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
	return stored
}

// TestDelete_AChunkedManifestOverACleanedDirectUploadKeepsItsFilesBilled pins
// #2688. A direct upload V under x//y before #2052 stored its files under the
// prefix as path.Join cleaned it, at x/y/uploads/V/files/. Its manifest
// replaced with a chunked one that names a chunk it stores in V's root,
// delete looked under x/y/uploads/V/ only for the files a direct manifest
// records there (uploadCleanedCopies, cleanedFilesOf): it deleted the
// manifest and the chunk, said "Deletion complete!", and the budget store's
// record found nothing of V left, so it closed V's accrual entry whole,
// while V's files stay stored and billed, named by no manifest. delete
// lists that root whatever the manifest records now. It names what is there
// as not deleted, stored and billed, and the record counts it left, so the
// entry stays open as it is, nothing of what it measures deleted. Where S3
// denies listing that root, delete says what it can't tell, and the record
// leaves the entry open as it is.
func TestDelete_AChunkedManifestOverACleanedDirectUploadKeepsItsFilesBilled(t *testing.T) {
	for i, tc := range []struct {
		name, plant        string
		denied, flat, real bool
	}{
		{name: "the root listed"},
		// #2782 review, 1: v0.31.0 to v0.43.x stored a direct upload's
		// files in its root there, with no files/, which the record didn't
		// count, so it closed the entry whole.
		{name: "the root of the v0.31.0 to v0.43.x layout", flat: true},
		{name: "S3 denying the root's listing", denied: true},
		// One that holds the manifest of an upload at the prefix cleaned
		// is that upload's (uploadOwners.withCleaned): nothing is said of
		// it, and the record closes V's entry whole, as before.
		{name: "the root holding an upload's manifest at the prefix cleaned", real: true},
		// #2782 review, 2: an object named like one that is no manifest
		// of that upload is none: anyone who may PutObject there can
		// store one.
		{name: "the root holding an object named like a manifest", plant: "{}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			deletionStore(t)
			top := fmt.Sprintf("delete-2688-%d-%d", i, time.Now().UnixNano())
			prefix := top + "//y"
			src := writeSourceTree(t, files2052)
			id := e.uploadedIDWith(t, src, prefix, "--force-direct-upload", "--project", "p")
			e.asBeforeTheFix2052(t, prefix, id)
			root := manifest.UploadKey(top+"/y", id, "")
			files := e.keys(t, strings.TrimSuffix(root, "/"))
			require.NotEmpty(t, files)
			if tc.flat {
				for _, k := range files {
					e.putObject(t, root+strings.TrimPrefix(k, root+"files/"), string(e.object(t, k)))
					e.deleteKeys(t, k)
				}
				files = e.keys(t, strings.TrimSuffix(root, "/"))
				require.Len(t, files, len(files2052))
				require.NotContains(t, files[0], "/files/")
			}
			chunks := e.chunkedOver2688(t, src, prefix, id, top+"/scratch")
			if tc.real {
				held := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, DatasetID: id, Prefix: top + "/y",
					Bucket: e.bucket, CreatedAt: time.Now()}
				require.NoError(t, held.UploadToS3(context.Background(), e.s3, true))
				files = e.keys(t, strings.TrimSuffix(root, "/"))
			}
			if tc.plant != "" {
				e.putObject(t, root+manifest.ManifestFileName, tc.plant)
				files = e.keys(t, strings.TrimSuffix(root, "/"))
				require.Len(t, files, len(files2052)+1)
			}
			if tc.denied {
				listingProxy2126(t, root)
			}

			out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--yes")
			require.NoError(t, err, out)
			t.Log(out)
			for _, k := range chunks {
				assert.NotContains(t, e.keys(t, top), k, "the planted chunk is deleted")
			}
			assert.Equal(t, files, e.keys(t, strings.TrimSuffix(root, "/")), "V's files are left where they are")
			entries := accrualEntryOf(t, id)
			require.Len(t, entries, 1)
			if tc.real {
				assert.NotContains(t, out, "Not deleted:")
				require.Len(t, entries[0].Closes, 1)
				assert.True(t, entries[0].Closes[0].Whole, "what is there is the other upload's")
				return
			}
			if tc.denied {
				assert.Contains(t, out, "Not looked at:    s3://"+e.bucket+"/"+root+", where a direct upload")
				assert.Contains(t, out, "S3 denied listing it")
				assert.Contains(t, out, "The budget store doesn't record this deletion of upload \""+id+"\"")
				assert.Empty(t, entries[0].Closes, "the record leaves the entry open as it is")
				assert.Len(t, openEntriesOf(t, id), 1)
				return
			}
			assert.Contains(t, out, fmt.Sprintf("Not deleted:      %d object(s) under s3://%s/%s", len(files), e.bucket, root))
			for _, k := range files {
				assert.Contains(t, out, "     - s3://"+e.bucket+"/"+k+"\n")
			}
			// Nothing of what V's entry measures was deleted: what is left is
			// that, or more, so the entry stays open as it is.
			for _, c := range entries[0].Closes {
				assert.False(t, c.Whole, "V's files are still stored: %+v", c)
			}
			assert.Len(t, openEntriesOf(t, id), 1, "and accrue")
		})
	}
}
