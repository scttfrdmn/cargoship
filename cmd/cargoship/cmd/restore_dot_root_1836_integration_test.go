//go:build integration

package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestRunOneSync_ADotRootKeepsAPOSIXNamesBackslash pins #1886's review
// round 2, the reviewer's repro. A v0.51.1 ghostship agent whose watch path
// is relative records the version's root as ".", and a POSIX writer's
// top-level `a\b.txt` as it is named, beside sub/c.txt. #1886's first round
// judged each path alone, so it took `a\b.txt` for a Windows writer's and
// restored it as a/b.txt, where main restored it as named. A root of "." says
// nothing of the writer's OS, so the whole version is judged: one path with
// "/" says it is a POSIX writer's.
func TestRunOneSync_ADotRootKeepsAPOSIXNamesBackslash(t *testing.T) {
	if filepath.Separator != '/' {
		t.Skip(`on Windows, \ is a separator`)
	}
	e := newUploadEmulator(t)
	want := map[string]string{`a\b.txt`: "cargoship-test 1836 a\n", "sub/c.txt": "cargoship-test 1836 c\n"}
	src := writeSourceTree(t, want)
	t.Chdir(src)
	store, err := manifestcache.NewStore(t.TempDir())
	require.NoError(t, err)
	p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: "writers/w1", sourcePath: ".", region: testRegion,
		writerID: "w1", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin", manifestCache: store}
	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 1)
	require.Equal(t, ".", vs[0].SourcePath, "the agent records its relative watch path")

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+vs[0].UploadID+"/", dest, "--all",
		"--region", testRegion)
	require.NoError(t, err, out)
	var got []string
	require.NoError(t, filepath.WalkDir(dest, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dest, path)
		got = append(got, filepath.ToSlash(rel))
		return err
	}))
	sort.Strings(got)
	assert.Equal(t, []string{`a\b.txt`, "sub/c.txt"}, got, "restored as named:\n%s", out)
	for rel, body := range want {
		data, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(rel)))
		if assert.NoError(t, err, rel) {
			assert.Equal(t, body, string(data), rel)
		}
	}
}

// TestRestore_SaysOnStderrWhenItReadsATargetsBackslashAsASeparator (#1886
// review round 2): `restore --file 'sub\y.txt'` of a POSIX writer's version
// finds no file named so as written, so it reads the `\` as a separator and
// restores sub/y.txt, and says so on stderr: a POSIX name may hold a `\`.
func TestRestore_SaysOnStderrWhenItReadsATargetsBackslashAsASeparator(t *testing.T) {
	if filepath.Separator != '/' {
		t.Skip(`on Windows, \ is a separator`)
	}
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"top.txt": "cargoship-test 1836 top\n", "sub/y.txt": "cargoship-test 1836 y\n"})
	out, err := e.upload(t, src, "slashed")
	require.NoError(t, err, out)
	id := uploadIDFromKeys(t, "slashed", e.keys(t, "slashed"))

	dest := t.TempDir()
	c := NewRestoreCmd()
	var stderr bytes.Buffer
	c.SetArgs([]string{"s3://" + e.bucket + "/slashed/uploads/" + id + "/", dest, "--file", `sub\y.txt`, "--region", testRegion})
	c.SetErr(&stderr)
	c.SilenceUsage = true
	stdout := captureStdout(t, func() { err = c.Execute() })
	require.NoError(t, err, "%s\n%s", stdout, stderr.String())
	data, err := os.ReadFile(filepath.Join(dest, "sub", "y.txt"))
	require.NoError(t, err)
	assert.Equal(t, "cargoship-test 1836 y\n", string(data))
	assert.Contains(t, stderr.String(), `Restored sub\y.txt as `)
	assert.Contains(t, stderr.String(), "sub/y.txt: no file is named so as written, so its \\ was read as a separator")
	assert.NotContains(t, stdout, "no file is named so as written", "on stderr, not stdout")
}
