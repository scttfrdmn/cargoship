//go:build integration

package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// dedupChain2745 is a dataset under dedup//data whose root, u, is a direct
// upload with --enable-dedup as a v0.51.x resume of a v0.44.0 to v0.50.x run
// wrote one: it stored
// a.txt under the prefix as path.Join cleaned it, at stored, and b.txt, a
// duplicate of it, records that key and the SHA-256 of their bytes, body.
// Its version v2 changed a.txt, or deleted it, so its merged view holds
// the duplicate alone of u's files.
type dedupChain2745 struct {
	u, v2, stored string
	body, changed []byte // a.txt's bytes in u, and in v2 when it changed them
}

// url is the s3:// URL of upload id of the chain.
func (c dedupChain2745) url(e *uploadEmulator, id string) string {
	return "s3://" + e.bucket + "/dedup//data/uploads/" + id
}

// dedupChain2745 stores a dedupChain2745 whose v2 deleted a.txt, when
// deleted, or changed it. With unchecked, u has c.txt too, a duplicate of
// a.txt that records its key and no checksum.
func (e *uploadEmulator) dedupChain2745(t *testing.T, deleted, unchecked bool) dedupChain2745 {
	t.Helper()
	const prefix = "dedup//data"
	now := time.Now()
	c := dedupChain2745{u: fmt.Sprintf("20261222-%016x", now.UnixNano()), v2: fmt.Sprintf("20261222-%016x", now.UnixNano()+1),
		body: []byte(strings.Repeat("cargoship-test 2745 a.txt, which b.txt duplicates. ", 2)), changed: []byte("v2's a.txt")}
	c.stored = "dedup/data/uploads/" + c.u + "/files/a.txt"
	sum := sha256.Sum256(c.body)
	hexSum := hex.EncodeToString(sum[:])

	b, err := manifest.NewBuilder(c.u, "/src", e.bucket, prefix, testRegion)
	require.NoError(t, err)
	b.SetShardCount(1)
	size := int64(len(c.body))
	for _, p := range []string{"/src/a.txt", "/src/b.txt"} {
		b.AddFile(manifest.FileEntry{Path: p, Size: size, ModTime: now})
		b.RecordDirect(p, manifest.DirectFileRecord{S3Key: c.stored, Size: size, ModTime: now, Mode: 0o600, Checksum: hexSum})
	}
	if unchecked {
		b.AddFile(manifest.FileEntry{Path: "/src/c.txt", Size: size, ModTime: now})
		b.RecordDirect("/src/c.txt", manifest.DirectFileRecord{S3Key: c.stored, Size: size, ModTime: now, Mode: 0o600})
	}
	root := b.Finalize()
	root.Version = "2.3" // a v0.51.x resume's; v0.50.x wrote 2.2
	root.DatasetID, root.VersionOrdinal, root.SyncType = c.u, 1, manifest.SyncTypeFull
	for i := range root.Files {
		if f := &root.Files[i]; f.Path == "/src/b.txt" { // Builder.PatchDuplicateLocations
			f.IsDuplicate, f.DuplicateOfHash, f.OriginalS3Key = true, hexSum, c.stored
		} else if f.Path == "/src/c.txt" {
			f.IsDuplicate, f.OriginalS3Key = true, c.stored
		}
	}
	require.NoError(t, root.UploadToS3(context.Background(), e.s3, true))
	e.putObject(t, c.stored, string(c.body))

	b, err = manifest.NewBuilder(c.v2, "/src", e.bucket, prefix, testRegion)
	require.NoError(t, err)
	b.SetShardCount(1)
	p, body := "/src/a.txt", c.changed
	if deleted {
		p, body, c.changed = "/src/c.txt", []byte("v2's c.txt"), nil
		b.SetDeletedPaths([]string{"/src/a.txt"})
	}
	key := "dedup/data/uploads/" + c.v2 + "/files/" + filepath.Base(p)
	sum = sha256.Sum256(body)
	b.AddFile(manifest.FileEntry{Path: p, Size: int64(len(body)), ModTime: now})
	b.RecordDirect(p, manifest.DirectFileRecord{S3Key: key, Size: int64(len(body)), ModTime: now, Mode: 0o600,
		Checksum: hex.EncodeToString(sum[:])})
	v2 := b.Finalize()
	v2.Version = "2.3"
	v2.DatasetID, v2.PreviousManifestID, v2.VersionOrdinal, v2.SyncType = c.u, c.u, 2, manifest.SyncTypeIncremental
	require.NoError(t, v2.UploadToS3(context.Background(), e.s3, true))
	e.putObject(t, key, string(body))
	return c
}

// reader2745 is a command that reads b.txt of a version at url: read
// returns what it printed, and its error. writes is whether it writes b.txt
// to dest, and prints whether it prints its bytes.
type reader2745 struct {
	name           string
	writes, prints bool
	read           func(t *testing.T, url, dest string) (string, error)
}

// readers2745 are restore, browse, download, restore jobs download, shell's
// get and cat, and verify --deep, and restore and download with
// --no-verify. shell reports a failed get or cat, and goes on: its error
// is the line that says so.
func readers2745() []reader2745 {
	run := func(newCmd func() *cobra.Command, toDest bool, args ...string) func(*testing.T, string, string) (string, error) {
		return func(t *testing.T, url, dest string) (string, error) {
			t.Helper()
			a := []string{url}
			if toDest {
				a = append(a, dest)
			}
			return runOut(t, newCmd(), append(append(a, args...), "--region", testRegion)...)
		}
	}
	shell := func(line string) func(*testing.T, string, string) (string, error) {
		return func(t *testing.T, url, dest string) (string, error) {
			t.Helper()
			verb, _, _ := strings.Cut(line, " ")
			out, err := runShellWith(t, strings.ReplaceAll(line, "DEST", shellArg(dest))+"\nexit\n", url)
			for l := range strings.SplitSeq(out, "\n") {
				if err == nil && strings.Contains(l, verb+": ") {
					err = errors.New(l)
				}
			}
			return out, err
		}
	}
	jobs := func(t *testing.T, url, dest string) (string, error) {
		t.Helper()
		store, err := restore.NewDefaultStore()
		require.NoError(t, err)
		at, id, ok := strings.Cut(strings.TrimPrefix(url, "s3://"), "/uploads/")
		require.True(t, ok)
		bucket, prefix, _ := strings.Cut(at, "/")
		job := &restore.Job{ID: fmt.Sprintf("%016x", time.Now().UnixNano()), Status: restore.JobStatusReady, S3URL: url,
			OutputDir: dest, Prefix: prefix, UploadID: id, Region: testRegion, Bucket: bucket, Tier: "Standard",
			RestoreDays: 1, Selection: restore.SelectionCriteria{FilePaths: []string{"/src/b.txt"}}, CreatedAt: time.Now()}
		require.NoError(t, store.Save(job))
		return runOut(t, newRestoreJobsDownloadCmd(), job.ID)
	}
	return []reader2745{
		{name: "restore", writes: true, read: run(NewRestoreCmd, true, "--all")},
		{name: "restore --no-verify", writes: true, read: run(NewRestoreCmd, true, "--all", "--no-verify")},
		{name: "browse", writes: true, read: run(func() *cobra.Command { return newBrowseCmd(selectAllFiles) }, true)},
		{name: "download", writes: true, read: run(NewDownloadCmd, true)},
		{name: "download --no-verify", writes: true, read: run(NewDownloadCmd, true, "--no-verify")},
		{name: "restore jobs download", writes: true, read: jobs},
		{name: "shell get", writes: true, read: shell("get b.txt DEST")},
		{name: "shell cat", prints: true, read: shell("cat b.txt")},
		{name: "verify --deep", read: run(NewVerifyCmd, false, "--deep")},
	}
}

// TestRestore_ADedupDuplicateInItsOwnRootReads pins #2745. A direct upload
// from v0.31.0 to v0.51.1 with --enable-dedup gave a duplicate the key of
// the file whose content it has, stored under the prefix as path.Join
// cleaned it, and #2088 review H1's binding read such a key only for the
// entry whose own path it is. Once a later version changed or deleted the
// original, the version's merged view held the duplicate alone, which was
// read under the prefix as typed, where nothing was stored: every reader
// got a 404, and verify failed. A duplicate that records its SHA-256 is
// read where its bytes are now, the original and the duplicate restore
// byte for byte, and every reader checks the duplicate against its SHA-256,
// with --no-verify too: other bytes of its size are refused. A prune of the
// root, which refused, saying objects the version names had gone missing,
// refuses as it does for the original's key (#2088 review Q3), saying why,
// and changes nothing.
func TestRestore_ADedupDuplicateInItsOwnRootReads(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		name := map[bool]string{false: "a later version changed the original", true: "a later version deleted the original"}[deleted]
		t.Run(name, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", t.TempDir()) // restore jobs' store
			e := newUploadEmulator(t)
			c := e.dedupChain2745(t, deleted, false)
			assert.Equal(t, map[string]string{"a.txt": string(c.body), "b.txt": string(c.body)},
				restoredTree(t, e, "dedup//data", c.u), "the upload alone")
			want := map[string]string{"b.txt": string(c.body), "c.txt": "v2's c.txt"}
			if !deleted {
				want = map[string]string{"a.txt": string(c.changed), "b.txt": string(c.body)}
			}
			out, err := runOut(t, NewVerifyCmd(), c.url(e, c.v2), "--region", testRegion)
			require.NoError(t, err, out)

			for _, r := range readers2745() {
				t.Run(r.name, func(t *testing.T) {
					dest := filepath.Join(t.TempDir(), "dest")
					require.NoError(t, os.Mkdir(dest, 0o700))
					out, err := r.read(t, c.url(e, c.v2), dest)
					require.NoError(t, err, out)
					if r.name == "restore" || r.name == "restore --no-verify" {
						assert.Equal(t, want, snapshotTree(t, dest))
					}
					if r.writes {
						got, err := os.ReadFile(filepath.Join(dest, "b.txt"))
						require.NoError(t, err, out)
						assert.Equal(t, string(c.body), string(got))
					}
					if r.prints {
						assert.Contains(t, out, string(c.body))
					}
				})
			}

			other := []byte(strings.Repeat("O", len(c.body)))
			e.putObject(t, c.stored, string(other))
			t.Run("other bytes of the same size", func(t *testing.T) {
				for _, r := range readers2745() {
					t.Run(r.name, func(t *testing.T) {
						dest := filepath.Join(t.TempDir(), "dest")
						require.NoError(t, os.Mkdir(dest, 0o700))
						out, err := r.read(t, c.url(e, c.v2), dest)
						require.Error(t, err, "%s read other bytes:\n%s", r.name, out)
						assert.NoFileExists(t, filepath.Join(dest, "b.txt"))
						assert.NotContains(t, out, string(other[:32]), "%s printed the other bytes", r.name)
						want := "checksum mismatch for /src/b.txt: stored object does not match manifest"
						if r.name == "verify --deep" {
							want = "/src/b.txt CORRUPTED: duplicate: no file in " + c.stored + " holds its content"
						}
						assert.Contains(t, out+err.Error(), want)
					})
				}
			})

			e.putObject(t, c.stored, string(c.body))
			before := e.keys(t, "dedup")
			t.Run("a prune of the root", func(t *testing.T) {
				out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/dedup//data", "--dataset-id", c.u,
					"--keep-last", "1", "--force", "--region", testRegion)
				require.Error(t, err, out)
				assert.Contains(t, out+err.Error(), "compaction of "+c.v2+": 1 file(s) an older version stored before "+
					"v0.52.0 under the prefix with its // or . or .. collapsed, such as /src/b.txt")
				assert.Equal(t, before, e.keys(t, "dedup"), "the prune changed something")
				assert.Equal(t, want, restoredTree(t, e, "dedup//data", c.v2))
			})
		})
	}
}

// TestRestore_ADuplicatesKeyAnUncheckedEntrySharesIsntReadInItsRoot pins
// the #2775 review: once v2 changed a.txt, the key u's duplicate b.txt
// records, with its SHA-256, was read in u's root for every entry that
// records it, c.txt, a duplicate with no checksum, too, which no reader
// checks with --no-verify. Such a key is read as typed for each of them,
// where nothing is stored: every reader, with --no-verify too, refuses
// c.txt and b.txt, and writes and prints none of a.txt's bytes, and
// verify --deep fails b.txt as MISSING there.
func TestRestore_ADuplicatesKeyAnUncheckedEntrySharesIsntReadInItsRoot(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // restore jobs' store
	e := newUploadEmulator(t)
	c := e.dedupChain2745(t, false, true)
	for _, r := range readers2745() {
		if r.name == "verify --deep" {
			continue
		}
		t.Run(r.name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "dest")
			require.NoError(t, os.Mkdir(dest, 0o700))
			read := r.read
			if r.prints {
				read = func(t *testing.T, url, dest string) (string, error) {
					t.Helper()
					out, err := runShellWith(t, "cat c.txt\nexit\n", url)
					if err == nil && strings.Contains(out, "cat: ") {
						err = errors.New(out)
					}
					return out, err
				}
			}
			out, err := read(t, c.url(e, c.v2), dest)
			require.Error(t, err, "%s read the duplicates:\n%s", r.name, out)
			assert.NoFileExists(t, filepath.Join(dest, "c.txt"))
			assert.NoFileExists(t, filepath.Join(dest, "b.txt"))
			assert.NotContains(t, out, string(c.body[:32]), "%s printed a.txt's bytes", r.name)
		})
	}
	out, err := runOut(t, NewVerifyCmd(), c.url(e, c.v2), "--deep", "--region", testRegion)
	require.Error(t, err, out)
	assert.Contains(t, out, "/src/b.txt MISSING: duplicate: object "+c.stored+" could not be fetched")
	assert.Contains(t, out, "/src/c.txt UNVERIFIABLE: duplicate records no content hash")
}

// TestRestore_ABoundDuplicateIsCheckedByItsSHA256WhateverTheViewRecords pins
// the #2775 review, round 5, 3. With --no-verify, a duplicate read in its
// upload's root (FileEntry.dupKey) was checked as the merged view's
// checksum algorithm allowed, the newest version's, while what binds it is
// the SHA-256 the version that recorded it records. v2 records another
// algorithm, or none: the duplicate is checked against its SHA-256 all the
// same, so its bytes restore, and other bytes of its size at its key are
// refused.
func TestRestore_ABoundDuplicateIsCheckedByItsSHA256WhateverTheViewRecords(t *testing.T) {
	for name, algorithm := range map[string]string{"another algorithm": "md5", "no algorithm": ""} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			e := newUploadEmulator(t)
			c := e.dedupChain2745(t, false, false)
			v2, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, "dedup//data", c.v2)
			require.NoError(t, err)
			v2.ChecksumAlgorithm = algorithm
			require.NoError(t, v2.UploadToS3(ctx, e.s3, true))

			for _, r := range readers2745() {
				if !strings.HasSuffix(r.name, "--no-verify") {
					continue
				}
				t.Run(r.name, func(t *testing.T) {
					e.putObject(t, c.stored, string(c.body))
					dest := filepath.Join(t.TempDir(), "dest")
					require.NoError(t, os.Mkdir(dest, 0o700))
					out, err := r.read(t, c.url(e, c.v2), dest)
					require.NoError(t, err, "%s refused the duplicate's own bytes:\n%s", r.name, out)
					got, err := os.ReadFile(filepath.Join(dest, "b.txt"))
					require.NoError(t, err, out)
					assert.Equal(t, string(c.body), string(got))

					other := []byte(strings.Repeat("O", len(c.body)))
					e.putObject(t, c.stored, string(other))
					dest = filepath.Join(t.TempDir(), "dest")
					require.NoError(t, os.Mkdir(dest, 0o700))
					out, err = r.read(t, c.url(e, c.v2), dest)
					require.Error(t, err, "%s read other bytes:\n%s", r.name, out)
					assert.NoFileExists(t, filepath.Join(dest, "b.txt"))
					assert.Contains(t, out+err.Error(), "checksum mismatch for /src/b.txt: stored object does not match manifest")
				})
			}
		})
	}
}

// TestRestore_ADuplicateOfARootLayoutFileNamedLikeAStoredObjectReads pins
// #2830, from the #2775 review, round 5. A direct upload from v0.31.0 to
// v0.43.x under a prefix path.Join changes stored its files directly in its
// root under the prefix cleaned, with no files/: a file of the source's
// named manifest.yaml, or shard-notes, at dedup/data/uploads/<u>/<name>.
// With --enable-dedup, b.txt, a duplicate of it, records that key. The rule
// that bound such a duplicate to its upload's root refused any name that
// starts "manifest." or "shard-" there, as delete's and prune's guard does
// (ownObjectShaped), so once a later version deleted the original, the
// duplicate was read under the prefix as typed, where nothing is stored:
// every reader got a 404. Only the names an upload stores are refused now,
// so it is read where it is stored, and checked against its SHA-256.
func TestRestore_ADuplicateOfARootLayoutFileNamedLikeAStoredObjectReads(t *testing.T) {
	const prefix = "dedup//data"
	for i, name := range []string{"manifest.yaml", "shard-notes"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", t.TempDir()) // restore jobs' store
			e := newUploadEmulator(t)
			now := time.Now()
			u := fmt.Sprintf("20261223-%016x", now.UnixNano()+int64(2*i))
			v2 := fmt.Sprintf("20261223-%016x", now.UnixNano()+int64(2*i+1))
			body := []byte(strings.Repeat("cargoship-test 2830 "+name+", which b.txt duplicates. ", 2))
			stored := "dedup/data/uploads/" + u + "/" + name // the v0.31.0 to v0.43.x layout: no files/
			sum := sha256.Sum256(body)
			hexSum := hex.EncodeToString(sum[:])

			b, err := manifest.NewBuilder(u, "/src", e.bucket, prefix, testRegion)
			require.NoError(t, err)
			b.SetShardCount(1)
			size := int64(len(body))
			for _, p := range []string{"/src/" + name, "/src/b.txt"} {
				b.AddFile(manifest.FileEntry{Path: p, Size: size, ModTime: now})
				b.RecordDirect(p, manifest.DirectFileRecord{S3Key: stored, Size: size, ModTime: now, Mode: 0o600, Checksum: hexSum})
			}
			root := b.Finalize()
			root.Version = "2.2" // v0.31.0 to v0.43.x
			root.DatasetID, root.VersionOrdinal, root.SyncType = u, 1, manifest.SyncTypeFull
			for i := range root.Files {
				if f := &root.Files[i]; f.Path == "/src/b.txt" {
					f.IsDuplicate, f.DuplicateOfHash, f.OriginalS3Key = true, hexSum, stored
				}
			}
			require.NoError(t, root.UploadToS3(context.Background(), e.s3, true))
			e.putObject(t, stored, string(body))

			b, err = manifest.NewBuilder(v2, "/src", e.bucket, prefix, testRegion)
			require.NoError(t, err)
			b.SetShardCount(1)
			b.SetDeletedPaths([]string{"/src/" + name})
			cBody := []byte("v2's c.txt")
			cKey := "dedup/data/uploads/" + v2 + "/c.txt"
			cSum := sha256.Sum256(cBody)
			b.AddFile(manifest.FileEntry{Path: "/src/c.txt", Size: int64(len(cBody)), ModTime: now})
			b.RecordDirect("/src/c.txt", manifest.DirectFileRecord{S3Key: cKey, Size: int64(len(cBody)), ModTime: now,
				Mode: 0o600, Checksum: hex.EncodeToString(cSum[:])})
			later := b.Finalize()
			later.Version = "2.2"
			later.DatasetID, later.PreviousManifestID, later.VersionOrdinal, later.SyncType = u, u, 2, manifest.SyncTypeIncremental
			require.NoError(t, later.UploadToS3(context.Background(), e.s3, true))
			e.putObject(t, cKey, string(cBody))

			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2
			for _, r := range readers2745() {
				t.Run(r.name, func(t *testing.T) {
					dest := filepath.Join(t.TempDir(), "dest")
					require.NoError(t, os.Mkdir(dest, 0o700))
					out, err := r.read(t, url, dest)
					require.NoError(t, err, out)
					if r.name == "restore" || r.name == "restore --no-verify" {
						assert.Equal(t, map[string]string{"b.txt": string(body), "c.txt": string(cBody)}, snapshotTree(t, dest))
					}
					if r.writes {
						got, err := os.ReadFile(filepath.Join(dest, "b.txt"))
						require.NoError(t, err, out)
						assert.Equal(t, string(body), string(got))
					}
					if r.prints {
						assert.Contains(t, out, string(body))
					}
				})
			}

			other := []byte(strings.Repeat("O", len(body)))
			e.putObject(t, stored, string(other))
			dest := filepath.Join(t.TempDir(), "dest")
			require.NoError(t, os.Mkdir(dest, 0o700))
			out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--no-verify", "--region", testRegion)
			require.Error(t, err, "other bytes of its size restored:\n%s", out)
			assert.Contains(t, out+err.Error(), "checksum mismatch for /src/b.txt: stored object does not match manifest")
		})
	}
}
