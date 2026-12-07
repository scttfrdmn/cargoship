package cmd

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/archivefs"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// chunkServer serves stored objects by key.
type chunkServer map[string][]byte

func (c chunkServer) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	body, ok := c[aws.ToString(in.Key)]
	if !ok {
		return nil, fmt.Errorf("NoSuchKey: %s", aws.ToString(in.Key))
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(body)), ContentLength: aws.Int64(int64(len(body)))}, nil
}

// windowsShell builds a shell over a chunked archive written on Windows before
// #1047: its source path and every file path use `\`, and its tar holds the
// files under those names.
func windowsShell(t *testing.T) (*archiveShell, *bytes.Buffer) {
	t.Helper()
	const key = "uploads/win/shard-0/chunk-0.tar.zst"
	contents := map[string]string{
		`C:\Users\lab\data\top.txt`:              "top\n",
		`C:\Users\lab\data\runs\day1\result.csv`: "a,b\n1,2\n",
	}
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "win", Bucket: "b",
		CompressionType: "zstd", SourcePath: `C:\Users\lab\data`,
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: key}}}
	var body bytes.Buffer
	zw, err := zstd.NewWriter(&body)
	require.NoError(t, err)
	tw := tar.NewWriter(zw)
	for _, p := range []string{`C:\Users\lab\data\top.txt`, `C:\Users\lab\data\runs\day1\result.csv`} {
		c := contents[p]
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: p, Mode: 0o644, Size: int64(len(c)), Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte(c))
		require.NoError(t, err)
		m.Files = append(m.Files, manifest.FileEntry{Path: p, Size: int64(len(c)), S3Key: key})
	}
	require.NoError(t, tw.Close())
	require.NoError(t, zw.Close())

	view, paths := shellView(m)
	out := new(bytes.Buffer)
	return &archiveShell{
		vfs:   archivefs.New(view),
		paths: paths,
		se:    manifest.NewSelectiveExtractor(m, chunkServer{key: body.Bytes()}, 0),
		in:    bufio.NewScanner(strings.NewReader("")),
		out:   out,
	}, out
}

// TestShell_LegacyWindowsArchive: on Unix, `\` is an ordinary filename
// character, so the shell showed a Windows archive as flat names holding whole
// Windows paths, which cat and head then failed to open and get reported at a
// place restore never wrote (#1620). It now shows the tree restore writes.
func TestShell_LegacyWindowsArchive(t *testing.T) {
	sh, out := windowsShell(t)
	sh.dispatch(context.Background(), "ls")
	assert.Contains(t, out.String(), "top.txt")
	assert.Contains(t, out.String(), "runs/")
	assert.NotContains(t, out.String(), `C:\`, "a name must not hold the Windows path")
	assert.True(t, sh.vfs.IsDir("runs/day1"))
	assert.Equal(t, `C:\Users\lab\data\runs\day1\result.csv`, sh.manifestPath("runs/day1/result.csv"))

	out.Reset()
	sh.dispatch(context.Background(), "cat runs/day1/result.csv")
	assert.Equal(t, "a,b\n1,2\n", out.String())

	// The shell splits a line on white space, so get's destination is
	// relative: a temp directory's path can hold a space.
	t.Chdir(t.TempDir())
	out.Reset()
	sh.dispatch(context.Background(), "get runs/day1/result.csv restored")
	want := filepath.Join("restored", "runs", "day1", "result.csv")
	assert.Contains(t, out.String(), "Restored → "+want)
	got, err := os.ReadFile(want)
	require.NoError(t, err, "get must report where restore wrote the file")
	assert.Equal(t, "a,b\n1,2\n", string(got))
}

// TestShellView_MatchesRestoreLayout: every path the shell shows is the path
// a restore writes the file at, so cat, head and get find what they restored.
func TestShellView_MatchesRestoreLayout(t *testing.T) {
	for _, tc := range []struct {
		name string
		m    *manifest.Manifest
		want []string
	}{
		{"unix source", &manifest.Manifest{SourcePath: "/home/u/data", Files: []manifest.FileEntry{
			{Path: "/home/u/data/a.txt"}, {Path: "/home/u/data/sub/b.txt"}, {Path: `/home/u/data/odd\name.txt`}}},
			[]string{"a.txt", "sub/b.txt", `odd\name.txt`}},
		{"windows source", &manifest.Manifest{SourcePath: `C:\Users\lab\data`, Files: []manifest.FileEntry{
			{Path: `C:\Users\lab\data\a.txt`}, {Path: `C:\Users\lab\data\sub\b.txt`}}},
			[]string{"a.txt", "sub/b.txt"}},
		{"windows, no source path", &manifest.Manifest{Files: []manifest.FileEntry{{Path: `D:\data\runs\x.txt`}}},
			[]string{"data/runs/x.txt"}},
		{"relative", &manifest.Manifest{Files: []manifest.FileEntry{{Path: "data/raw/input.csv"}}},
			[]string{"data/raw/input.csv"}},
		{"dot segments", &manifest.Manifest{SourcePath: "/s", Files: []manifest.FileEntry{{Path: "/s/./x/../y.txt"}}},
			[]string{"x/y.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if filepath.Separator != '/' && strings.Contains(tc.name, "unix") {
				t.Skip("`\\` is a separator on Windows")
			}
			view, _ := shellView(tc.m)
			var got []string
			for _, f := range view.Files {
				got = append(got, f.Path)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}
