//go:build compat

package compat

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// The format floor's cases (#3166). v0.58.0, the alpha reset, writes a
// marker in its data, state and config, and refuses whatever lacks it with
// one message (floor.Message). Since then this lane's question for the
// upload format is no longer whether a release and this build read each
// other's uploads, but whether each refuses the other's loudly:
//
//   - this build refuses every upload, chain and config file a release
//     wrote, with the one message and exit code 1, and changes nothing
//     (TestThisBuildRefusesWhatAReleaseWrote);
//   - a release refuses every upload this build writes, naming the floor's
//     format feature as one it doesn't know, and restores nothing, while
//     this build reads its own, an encrypted manifest and a compaction
//     included (TestReleaseRefusesWhatThisBuildWrites).
//
// The budget store isn't under the floor (its redesign is v0.60.0's, #3109),
// so the store cases stand as they were.

// floorUpload uploads files with bin to s3://<s.data>/<prefix>, with args,
// and returns the upload's URL.
func (s *budgetStore) floorUpload(t *testing.T, bin, prefix string, files map[string][]byte, args ...string) string {
	t.Helper()
	src := s.floorSource(t, prefix, files)
	s.run(t, bin, append([]string{"upload", src, "s3://" + s.data + "/" + prefix, "--region", "us-east-1"}, args...)...)
	ids := s.uploadIDs(t, prefix)
	require.Len(t, ids, 1, "one upload under %s", prefix)
	return "s3://" + s.data + "/" + prefix + "/uploads/" + ids[0]
}

// floorSource writes files into a directory of s's working directory named
// for prefix, and returns it.
func (s *budgetStore) floorSource(t *testing.T, prefix string, files map[string][]byte) string {
	t.Helper()
	src := filepath.Join(s.work, prefix+"-src")
	for rel, body := range files {
		p := filepath.Join(src, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, body, 0o600))
	}
	return src
}

// uploadIDs is the IDs of the uploads stored under prefix in s's data
// bucket, sorted.
func (s *budgetStore) uploadIDs(t *testing.T, prefix string) []string {
	t.Helper()
	var ids []string
	for _, k := range s.dataKeys(t) {
		if rest, ok := strings.CutPrefix(k, prefix+"/uploads/"); ok {
			if id, _, _ := strings.Cut(rest, "/"); !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	slices.Sort(ids)
	return ids
}

// floorFiles is a small source: two files, one in a directory, of random
// bytes.
func floorFiles(t *testing.T) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	for _, rel := range []string{"a.dat", "d/b.dat"} {
		b := make([]byte, 16<<10)
		_, err := rand.Read(b)
		require.NoError(t, err)
		files[rel] = b
	}
	return files
}

// assertFloorRefusal checks that what, run by this build, exited 1 with the
// format floor's message.
func assertFloorRefusal(t *testing.T, what, out string, err error) {
	t.Helper()
	var exit *exec.ExitError
	if assert.True(t, errors.As(err, &exit), "%s: %v, want exit 1 and the format floor's refusal:\n%s", what, err, out) {
		assert.Equal(t, 1, exit.ExitCode(), "%s:\n%s", what, out)
	}
	assert.Contains(t, out, floor.Message, "%s doesn't give the format floor's message", what)
}

// assertNothingRestored checks that dir, a refused restore's destination,
// doesn't exist or holds nothing.
func assertNothingRestored(t *testing.T, what, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	require.NoError(t, err)
	assert.Empty(t, entries, "%s wrote into %s", what, dir)
}

// TestThisBuildRefusesWhatAReleaseWrote: each release before the floor
// (floorReleases) writes a direct upload, a chunked one and a sync's
// version, and a config file. This build refuses each with the one
// message and exit code 1: info, list, verify, verify --deep and restore of
// every upload; balance of the chunked one and delete of the direct one; a
// sync onto the release's, which finds its manifest cache entry and its
// manifest, and a prune of its dataset; and, once a config file the release
// reads is in place, any command at all. A refused restore writes nothing, and the
// data bucket is left as the release left it.
func TestThisBuildRefusesWhatAReleaseWrote(t *testing.T) {
	for _, version := range floorReleases {
		t.Run(version, func(t *testing.T) {
			old := releasedBinary(t, version)
			s := newBudgetStore(t, "local")
			direct := s.floorUpload(t, old, "old-direct", floorFiles(t))
			chunked := s.floorUpload(t, old, "old-chunked", floorFiles(t), "--direct-upload=false", "--shard-count", "2")
			syncSrc := s.floorSource(t, "old-sync", floorFiles(t))
			syncDest := "s3://" + s.data + "/old-sync"
			s.run(t, old, "sync", syncSrc, syncDest, "--region", "us-east-1")
			ids := s.uploadIDs(t, "old-sync")
			require.Len(t, ids, 1, "the release's sync stored one version")
			synced := syncDest + "/uploads/" + ids[0]
			stored := s.dataKeys(t)

			for _, url := range []string{direct, chunked, synced} {
				for _, cmd := range [][]string{{"info"}, {"list"}, {"verify"}, {"verify", "--deep"}} {
					out, _, _, err := s.try(currentBin, append(cmd, url, "--region", "us-east-1")...)
					assertFloorRefusal(t, strings.Join(cmd, " ")+" "+url, out, err)
				}
				to := filepath.Join(s.work, "restored-"+filepath.Base(url))
				out, _, _, err := s.try(currentBin, "restore", url, to, "--all", "--region", "us-east-1")
				assertFloorRefusal(t, "restore "+url, out, err)
				assertNothingRestored(t, "restore "+url, to)
			}
			out, _, _, err := s.try(currentBin, "balance", chunked, "--region", "us-east-1", "--execute", "--yes", "--threshold", "1.01")
			assertFloorRefusal(t, "balance "+chunked, out, err)
			out, _, _, err = s.try(currentBin, "delete", direct, "--region", "us-east-1", "--yes")
			assertFloorRefusal(t, "delete "+direct, out, err)
			require.NoError(t, os.WriteFile(filepath.Join(syncSrc, "c.dat"), []byte("added by this build\n"), 0o600))
			out, _, _, err = s.try(currentBin, "sync", syncSrc, syncDest, "--region", "us-east-1")
			assertFloorRefusal(t, "sync onto the release's version", out, err)
			out, _, _, err = s.try(currentBin, "dataset", "prune", syncDest, "--dataset-id", ids[0], "--keep-last", "1",
				"--force", "--region", "us-east-1")
			assertFloorRefusal(t, "prune of the release's dataset", out, err)
			assert.Equal(t, stored, s.dataKeys(t), "this build's refused commands left the bucket as the release left it")

			// A config file the release reads, at the home's config file. The
			// release's own example (`config --generate`) sets no key, all of
			// it comments, and a file that sets none needs no floor.
			require.NoError(t, os.WriteFile(filepath.Join(s.home, ".cargoship.yaml"),
				[]byte("aws:\n  region: us-east-1\n"), 0o600))
			s.run(t, old, "config", "--validate")
			out, _, _, err = s.try(currentBin, "config", "--validate")
			assertFloorRefusal(t, "config --validate of the release's config file", out, err)
			out, _, _, err = s.try(currentBin, "info", direct, "--region", "us-east-1")
			assertFloorRefusal(t, "a command under the release's config file", out, err)
		})
	}
}

// TestReleaseRefusesWhatThisBuildWrites: this build writes a direct upload,
// a chunked one, one under an encrypted manifest, and a chain of two sync
// versions its prune compacts into one. It reads each of them, verify
// --deep and a restore of every file byte for byte. Each release before the
// floor (floorReleases) refuses each, by verify and restore, as needing a
// newer cargoship, naming the floor's format feature, and restores nothing:
// those releases read required_features (#1504), and the floor's is one they
// don't know.
func TestReleaseRefusesWhatThisBuildWrites(t *testing.T) {
	s := newBudgetStore(t, "local")
	key, err := kms.NewFromConfig(awsConfig()).CreateKey(context.Background(), &kms.CreateKeyInput{
		Description: aws.String("cargoship compat lane, format floor"),
	})
	require.NoError(t, err, "create a KMS key")

	written := map[string]map[string][]byte{} // URL → the files it holds
	for prefix, args := range map[string][]string{
		"new-direct":    nil,
		"new-chunked":   {"--direct-upload=false", "--shard-count", "2"},
		"new-encrypted": {"--kms-key-id", aws.ToString(key.KeyMetadata.Arn), "--encrypt-manifest"},
	} {
		files := floorFiles(t)
		written[s.floorUpload(t, currentBin, prefix, files, args...)] = files
	}
	files := floorFiles(t)
	src := s.floorSource(t, "new-compacted", files)
	dest := "s3://" + s.data + "/new-compacted"
	s.run(t, currentBin, "sync", src, dest, "--region", "us-east-1", "--shard-count", "2")
	time.Sleep(1100 * time.Millisecond) // a later mtime, and a later upload ID
	files["a.dat"] = append(slices.Clone(files["a.dat"]), "changed\n"...)
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.dat"), files["a.dat"], 0o600))
	s.run(t, currentBin, "sync", src, dest, "--region", "us-east-1", "--shard-count", "2")
	ids := s.uploadIDs(t, "new-compacted")
	require.Len(t, ids, 2, "two versions: %q", s.dataKeys(t))
	var newest, dataset string
	for _, id := range ids {
		m := manifestJSON(t, s.data, "new-compacted/uploads/"+id+"/manifest.json.gz")
		if p, _ := m["previous_manifest_id"].(string); p != "" {
			newest = id
		}
		if d, _ := m["dataset_id"].(string); d != "" {
			dataset = d
		}
	}
	require.NotEmpty(t, newest, "the second version builds on the first")
	require.NotEmpty(t, dataset)
	s.run(t, currentBin, "dataset", "prune", dest, "--dataset-id", dataset, "--keep-last", "1", "--force", "--region", "us-east-1")
	compacted := manifestJSON(t, s.data, "new-compacted/uploads/"+newest+"/manifest.json.gz")
	require.Contains(t, compacted, "compaction", "this build's prune compacted the newest version")
	written[dest+"/uploads/"+newest] = files

	for url, files := range written {
		if !strings.Contains(url, "new-encrypted") {
			m := manifestJSON(t, s.data, strings.TrimPrefix(url, "s3://"+s.data+"/")+"/manifest.json.gz")
			assert.Contains(t, m["required_features"], manifest.FormatFeatureFloor, "the manifest of %s requires the floor", url)
		}
		out := s.run(t, currentBin, "verify", url, "--deep", "--region", "us-east-1")
		assert.NotContains(t, out, "CORRUPTED", "this build's verify --deep of %s", url)
		to := filepath.Join(s.work, "restored-current-"+filepath.Base(url))
		s.run(t, currentBin, "restore", url, to, "--all", "--region", "us-east-1")
		for rel, body := range files {
			got, err := os.ReadFile(findBase(t, to, filepath.Base(rel)))
			if assert.NoError(t, err, "this build's restore of %s: %s", url, rel) {
				assert.True(t, bytes.Equal(body, got), "this build's restore of %s: %s", url, rel)
			}
		}
	}

	for _, version := range floorReleases {
		t.Run(version, func(t *testing.T) {
			old := releasedBinary(t, version)
			for url := range written {
				for _, args := range [][]string{
					{"verify", url, "--region", "us-east-1"},
					{"restore", url, filepath.Join(s.work, version+"-restored-"+filepath.Base(url)), "--all", "--region", "us-east-1"},
				} {
					out, _, _, err := s.try(old, args...)
					what := fmt.Sprintf("%s's %s of %s", version, args[0], url)
					assert.Error(t, err, "%s exited 0:\n%s", what, out)
					assert.Contains(t, out, "needs a newer cargoship", what)
					assert.Contains(t, out, manifest.FormatFeatureFloor, "%s doesn't name the floor's feature", what)
					if args[0] == "restore" {
						assertNothingRestored(t, what, args[2])
					}
				}
			}
		})
	}
}

// findBase returns the path of the one file named base under dir, failing
// t unless there is exactly one.
func findBase(t *testing.T, dir, base string) string {
	t.Helper()
	var found []string
	require.NoError(t, filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && info.Name() == base {
			found = append(found, p)
		}
		return err
	}))
	require.Len(t, found, 1, "one %s under %s", base, dir)
	return found[0]
}

// manifestJSON is the manifest stored at key in bucket, decoded as JSON.
func manifestJSON(t *testing.T, bucket, key string) map[string]any {
	t.Helper()
	got, err := s3Client().GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	require.NoError(t, err, "get %s", key)
	defer func() { _ = got.Body.Close() }()
	zr, err := gzip.NewReader(got.Body)
	require.NoError(t, err, "%s is gzipped", key)
	data, err := io.ReadAll(zr)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(data, &m))
	return m
}
