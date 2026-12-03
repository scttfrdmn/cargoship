//go:build integration

package cmd

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// skipSymlinksOnWindows skips a test that creates symbolic links, which needs
// privilege on Windows.
func skipSymlinksOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
}

// canonicalTempDir is a temp directory with every link in its path resolved,
// so a link to it resolves to exactly this path (macOS's /var is a link).
func canonicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return dir
}

// writeTreeAt writes files (relative path -> content) under dir.
func writeTreeAt(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
	}
}

// pointLink makes link a symbolic link to target, replacing any link there.
func pointLink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
		require.NoError(t, err)
	}
	require.NoError(t, os.Symlink(target, link))
}

// linkedSource writes files into a fresh directory and returns a link to it,
// in another directory, and the directory.
func linkedSource(t *testing.T, files map[string]string) (link, target string) {
	t.Helper()
	skipSymlinksOnWindows(t)
	target = canonicalTempDir(t)
	writeTreeAt(t, target, files)
	link = filepath.Join(t.TempDir(), "latest")
	pointLink(t, target, link)
	return link, target
}

// relFiles is m's file paths relative to its source_path, sorted.
func relFiles(m *manifest.Manifest) []string {
	var out []string
	for _, f := range m.Files {
		out = append(out, manifest.RelativeToSource(m.SourcePath, f.Path))
	}
	sort.Strings(out)
	return out
}

// rawManifest is upload id's manifest under prefix as plain JSON, to see the
// fields as a reader that doesn't use CargoShip's types sees them.
func (e *uploadEmulator) rawManifest(t *testing.T, prefix, id string) map[string]any {
	t.Helper()
	obj, err := e.s3.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(prefix + "/uploads/" + id + "/" + manifest.ManifestFileNameGZ)})
	require.NoError(t, err)
	defer func() { _ = obj.Body.Close() }()
	zr, err := gzip.NewReader(obj.Body)
	require.NoError(t, err)
	var raw map[string]any
	require.NoError(t, json.NewDecoder(zr).Decode(&raw))
	return raw
}

// manifestByID returns the manifest with upload ID id among ms.
func manifestByID(t *testing.T, ms []*manifest.Manifest, id string) *manifest.Manifest {
	t.Helper()
	for _, m := range ms {
		if m.UploadID == id {
			return m
		}
	}
	require.Failf(t, "no such manifest", "upload %s is not among %d manifests", id, len(ms))
	return nil
}

// newestManifest returns the newest of ms by CreatedAt.
func newestManifest(t *testing.T, ms []*manifest.Manifest) *manifest.Manifest {
	t.Helper()
	require.NotEmpty(t, ms)
	n := ms[0]
	for _, m := range ms[1:] {
		if m.CreatedAt.After(n.CreatedAt) {
			n = m
		}
	}
	return n
}

// TestUpload_FollowsSymlinkedRoot pins #1359 for upload: a source path that is
// a symbolic link to a directory is followed, as `find -H` does. It used to
// fail with "nothing to upload: 1 symbolic link skipped". The manifest records
// the directory as source_path and the link as source_link, and the upload
// restores the directory's tree.
func TestUpload_FollowsSymlinkedRoot(t *testing.T) {
	e := newUploadEmulator(t)
	link, target := linkedSource(t, map[string]string{
		"a.txt":     "cargoship-test 1359 upload a\n",
		"sub/b.txt": "cargoship-test 1359 upload b\n",
	})
	const prefix = "follow-root-upload"

	out, err := e.upload(t, link, prefix)
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	m := ms[0]
	assert.Equal(t, filepath.ToSlash(target), m.SourcePath, "source_path is the directory the link points to")
	assert.Equal(t, []string{"a.txt", "sub/b.txt"}, relFiles(m))
	assert.Equal(t, filepath.ToSlash(link), e.rawManifest(t, prefix, m.UploadID)["source_link"])

	dest := t.TempDir()
	rout, err := runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+m.UploadID, dest,
		"--region", testRegion, "--all")
	require.NoError(t, err, rout)
	got, err := os.ReadFile(filepath.Join(dest, "sub", "b.txt"))
	require.NoError(t, err, rout)
	assert.Equal(t, "cargoship-test 1359 upload b\n", string(got))
}

// TestFollowRoot_LinksInsideTreeStillSkipped: only the root is followed. A
// link inside the directory is skipped and named, as before (#1239).
func TestFollowRoot_LinksInsideTreeStillSkipped(t *testing.T) {
	for _, command := range []string{"upload", "sync"} {
		t.Run(command, func(t *testing.T) {
			e := newUploadEmulator(t)
			link, target := linkedSource(t, map[string]string{"a.txt": "cargoship-test 1359 inner\n"})
			inner := filepath.Join(target, "inner.txt")
			require.NoError(t, os.Symlink(filepath.Join(target, "a.txt"), inner))
			prefix := "follow-root-inner-" + command

			var err error
			stderr := captureStderr(t, func() {
				if command == "upload" {
					_, err = e.upload(t, link, prefix)
				} else {
					err = e.sync(t, link, prefix)
				}
			})
			require.NoError(t, err, stderr)
			assert.Contains(t, stderr, inner+"\": symbolic link (not followed)")
			ms := e.manifestsUnder(t, prefix)
			require.Len(t, ms, 1)
			assert.Equal(t, []string{"a.txt"}, relFiles(ms[0]), "the link inside the tree is not stored")
		})
	}
}

// TestFollowRoot_LinkMustResolveToADirectory: a source link that doesn't
// resolve, or resolves to a file, still fails loudly and writes nothing, and
// the error names where the link points. Before #1359 upload said only "no
// such file or directory" or "is not a directory", naming the link.
func TestFollowRoot_LinkMustResolveToADirectory(t *testing.T) {
	skipSymlinksOnWindows(t)
	dir := canonicalTempDir(t)
	file := filepath.Join(dir, "file.txt")
	require.NoError(t, os.WriteFile(file, []byte("cargoship-test 1359 file\n"), 0o600))
	missing := filepath.Join(dir, "missing")
	cases := []struct {
		name, target, want string
	}{
		{"dangling", missing, "is a symbolic link to " + missing + ", which doesn't resolve to a directory"},
		{"file", file, "is a symbolic link to " + file + ", which is not a directory"},
	}
	for _, tc := range cases {
		for _, command := range []string{"upload", "sync", "create upload"} {
			t.Run(tc.name+"/"+command, func(t *testing.T) {
				e := newUploadEmulator(t)
				link := filepath.Join(t.TempDir(), "link")
				pointLink(t, tc.target, link)
				const prefix = "follow-root-bad"
				var err error
				switch command {
				case "upload":
					_, err = e.upload(t, link, prefix)
				case "sync":
					err = e.sync(t, link, prefix)
				default:
					_, err = e.createUpload(t, link, "--prefix", prefix)
				}
				require.Error(t, err)
				assert.Equal(t, ExitError, ExitCode(err))
				assert.Contains(t, err.Error(), "source path "+link+" "+tc.want)
				assert.Empty(t, e.keys(t, prefix), "nothing may be written")
			})
		}
	}
}

// TestCreateUpload_FollowsSymlinkedRoot: `create upload` follows a symlinked
// source the way upload does (#1359).
func TestCreateUpload_FollowsSymlinkedRoot(t *testing.T) {
	e := newUploadEmulator(t)
	link, target := linkedSource(t, map[string]string{"a.txt": "cargoship-test 1359 create\n"})
	const prefix = "follow-root-create"
	out, err := e.createUpload(t, link, "--prefix", prefix)
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	assert.Equal(t, filepath.ToSlash(target), ms[0].SourcePath)
	assert.Equal(t, []string{"a.txt"}, relFiles(ms[0]))
	assert.Equal(t, filepath.ToSlash(link), e.rawManifest(t, prefix, ms[0].UploadID)["source_link"])
}

// TestSync_FollowsSymlinkedRoot pins #1359 for sync: a source that is a link
// to a directory is backed up, and the next sync through the link finds that
// version by the directory and has nothing to do. #1336 made it fail with
// "nothing to upload"; before that it stored nothing and reported no changes.
func TestSync_FollowsSymlinkedRoot(t *testing.T) {
	e := newUploadEmulator(t)
	link, target := linkedSource(t, map[string]string{
		"a.txt":     "cargoship-test 1359 sync a\n",
		"sub/b.txt": "cargoship-test 1359 sync b\n",
	})
	const prefix = "follow-root-sync"

	require.NoError(t, e.sync(t, link, prefix))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	assert.Equal(t, filepath.ToSlash(target), ms[0].SourcePath)
	assert.Equal(t, []string{"a.txt", "sub/b.txt"}, relFiles(ms[0]))
	assert.Equal(t, filepath.ToSlash(link), e.rawManifest(t, prefix, ms[0].UploadID)["source_link"])

	var err error
	stderr := captureStderr(t, func() { err = e.sync(t, link, prefix) })
	require.NoError(t, err, stderr)
	assert.Len(t, e.manifestsUnder(t, prefix), 1, "an unchanged directory synced through its link again is up to date")
	assert.NotContains(t, stderr, "now points at", "the link still points where it did")
}

// TestSync_RetargetedLinkWarnsAndFollowsTheDirectory pins the dataset identity
// of #1359: a dataset belongs to the directory, not to the link. When the link
// "latest" moves from run-42 to run-43, the sync warns, names both, and starts
// a dataset for run-43 rather than writing run-43's files as a new version of
// run-42. Moving it back attaches to run-42's dataset again.
func TestSync_RetargetedLinkWarnsAndFollowsTheDirectory(t *testing.T) {
	skipSymlinksOnWindows(t)
	e := newUploadEmulator(t)
	base := canonicalTempDir(t)
	run42, run43 := filepath.Join(base, "run-42"), filepath.Join(base, "run-43")
	writeTreeAt(t, run42, map[string]string{"a.txt": "cargoship-test 1359 run-42 a\n"})
	writeTreeAt(t, run43, map[string]string{"b.txt": "cargoship-test 1359 run-43 b\n"})
	link := filepath.Join(base, "latest")
	pointLink(t, run42, link)
	const prefix = "follow-root-retarget"

	require.NoError(t, e.sync(t, link, prefix))
	v42 := e.manifestsUnder(t, prefix)
	require.Len(t, v42, 1)
	first := v42[0]

	pointLink(t, run43, link)
	var err error
	stderr := captureStderr(t, func() { err = e.sync(t, link, prefix) })
	require.NoError(t, err, stderr)
	assert.Contains(t, stderr, "⚠️  "+link+" now points at "+run43+", but the previous sync of it (upload "+
		first.UploadID+") followed it to "+filepath.ToSlash(run42)+". A dataset belongs to the directory, not to the link, "+
		"so this sync starts a new dataset for "+run43+" and uploads it in full; the dataset of "+
		filepath.ToSlash(run42)+" is left as it is")
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)
	m43 := newestManifest(t, ms)
	assert.Equal(t, filepath.ToSlash(run43), m43.SourcePath)
	assert.Equal(t, []string{"b.txt"}, relFiles(m43))
	assert.Empty(t, m43.PreviousManifestID, "run-43 is not a version of run-42")
	assert.NotEqual(t, first.DatasetID, m43.DatasetID)

	// Back to run-42, with a new file: a version of run-42's dataset.
	writeTreeAt(t, run42, map[string]string{"c.txt": "cargoship-test 1359 run-42 c\n"})
	pointLink(t, run42, link)
	stderr = captureStderr(t, func() { err = e.sync(t, link, prefix) })
	require.NoError(t, err, stderr)
	assert.Contains(t, stderr, "⚠️  "+link+" now points at "+run42+", but the previous sync of it (upload "+
		m43.UploadID+") followed it to "+filepath.ToSlash(run43)+". A dataset belongs to the directory, not to the link, "+
		"so this sync attaches to dataset "+first.DatasetID+", the dataset of "+run42+" (its newest version is upload "+
		first.UploadID+", version 1); the dataset of "+filepath.ToSlash(run43)+" is left as it is")
	ms = e.manifestsUnder(t, prefix)
	require.Len(t, ms, 3)
	v2 := newestManifest(t, ms)
	assert.Equal(t, filepath.ToSlash(run42), v2.SourcePath)
	assert.Equal(t, first.UploadID, v2.PreviousManifestID)
	assert.Equal(t, first.DatasetID, v2.DatasetID)
	assert.Equal(t, 2, v2.VersionOrdinal)
	assert.Equal(t, []string{"c.txt"}, relFiles(v2), "only the new file is uploaded")
	assert.Equal(t, filepath.ToSlash(link), e.rawManifest(t, prefix, manifestByID(t, ms, m43.UploadID).UploadID)["source_link"],
		"each version records the link it was synced through")
}

// TestSync_LinkContinuesADatasetSyncedAsADirectory: versions written before
// #1359 have no source_link, and still match. A dataset synced from its
// directory is continued by a sync through a link to that directory.
func TestSync_LinkContinuesADatasetSyncedAsADirectory(t *testing.T) {
	skipSymlinksOnWindows(t)
	e := newUploadEmulator(t)
	dir := canonicalTempDir(t)
	writeTreeAt(t, dir, map[string]string{"a.txt": "cargoship-test 1359 dir a\n"})
	const prefix = "follow-root-old"

	require.NoError(t, e.sync(t, dir, prefix))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	first := ms[0]
	_, has := e.rawManifest(t, prefix, first.UploadID)["source_link"]
	assert.False(t, has, "a directory's manifest has no source_link, as every manifest before #1359")

	writeTreeAt(t, dir, map[string]string{"b.txt": "cargoship-test 1359 dir b\n"})
	link := filepath.Join(t.TempDir(), "latest")
	pointLink(t, dir, link)
	var err error
	stderr := captureStderr(t, func() { err = e.sync(t, link, prefix) })
	require.NoError(t, err, stderr)
	assert.NotContains(t, stderr, "now points at")
	ms = e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)
	v2 := newestManifest(t, ms)
	assert.Equal(t, first.UploadID, v2.PreviousManifestID, "the link's sync continues the directory's dataset")
	assert.Equal(t, first.DatasetID, v2.DatasetID)
	assert.Equal(t, []string{"b.txt"}, relFiles(v2))

	// And the directory itself still finds its dataset, now at version 2.
	require.NoError(t, e.sync(t, dir, prefix))
	assert.Len(t, e.manifestsUnder(t, prefix), 2, "nothing changed")
}
