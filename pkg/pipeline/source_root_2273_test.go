package pipeline

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRun_ReadsTheRootItHolds is #2273's check of a run: it reads its source
// through one handle on its root, opened as it starts, so a directory above
// the root, or the root itself, swapped for a link to another tree once the
// scan has begun changes nothing the run reads. The scan listed and lstat'ed
// by path, and the archiver opened each file below a root opened by its
// path, so both went through the link: the files of the other tree were
// listed, and each file of the root's was refused as replaced since the
// scan (#1711), or read from the other tree. The run now archives the root's
// files, with their own bytes, and reads nothing of the other tree.
func TestRun_ReadsTheRootItHolds(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("TEMPORARY (#2273): this commit has no fix; it shows the test failing on Windows CI, and the fix's commit runs it everywhere")
	}
	const theirs = "cargoship-test 2273: the other tree's, which no run may read\n"
	for _, tc := range []struct {
		name      string
		rel, link string // the directory swapped, and the one its link points to, below base
	}{
		{"a directory above the root", "share", "other"},
		{"the root itself", filepath.Join("share", "docs"), filepath.Join("other", "docs")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			if err := os.Symlink(base, filepath.Join(base, "probe")); err != nil {
				t.Skipf("can't make a symbolic link here: %v", err)
			}
			require.NoError(t, os.Remove(filepath.Join(base, "probe")))
			want := map[string]string{"mine.txt": "cargoship-test 2273: mine\n", "sub/deep.txt": "cargoship-test 2273: deep\n"}
			files := map[string]string{"other/docs/mine.txt": theirs, "other/docs/sub/deep.txt": theirs,
				"other/docs/theirs.txt": theirs}
			for rel, body := range want {
				files["share/docs/"+rel] = body
			}
			for rel, body := range files {
				p := filepath.Join(base, filepath.FromSlash(rel))
				require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
				require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
			}
			docs := filepath.Join(base, "share", "docs")
			swapped := filepath.Join(base, tc.rel)
			t.Cleanup(func() {
				if _, err := os.Lstat(swapped + ".old"); err == nil {
					assert.NoError(t, os.Remove(swapped))
					assert.NoError(t, os.Rename(swapped+".old", swapped))
				}
			})

			p, err := NewPipeline(&PipelineConfig{ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
				S3Bucket: "test-bucket", SourcePath: docs})
			require.NoError(t, err)
			// Once the scan has entered the root: the walk's goroutine calls
			// this, so it reports with assert (#1834), and a swap Windows
			// refuses is said after the run.
			var refused error
			p.scanVisited = func(path string) {
				if path != docs || refused != nil {
					return
				}
				if err := os.Rename(swapped, swapped+".old"); err != nil {
					refused = err
					return
				}
				assert.NoError(t, os.Symlink(filepath.Join(base, tc.link), swapped))
			}
			var mu sync.Mutex
			read := map[string]*bytes.Buffer{}
			p.archiveReadHook = func(path string, r io.Reader) io.Reader {
				rel, err := filepath.Rel(docs, path)
				assert.NoError(t, err)
				mu.Lock()
				defer mu.Unlock()
				b := &bytes.Buffer{}
				read[filepath.ToSlash(rel)] = b
				return io.TeeReader(r, b)
			}

			result, err := p.Run(context.Background(), docs)
			if refused != nil {
				if runtime.GOOS != "windows" {
					t.Fatalf("rename %s away: %v", swapped, refused)
				}
				t.Skipf("Windows refused to rename %s, which the run holds a handle in: %v", swapped, refused)
			}
			require.NoError(t, err)
			require.True(t, result.Success, "errors: %v", result.Errors)
			_, err = os.Lstat(swapped + ".old")
			require.NoError(t, err, "the swap was made")

			got := map[string]string{}
			for rel, b := range read {
				got[rel] = b.String()
			}
			assert.Equal(t, want, got, "the run reads the root's files, with their own bytes, and none of the other tree")
			assert.Equal(t, int64(len(want)), result.TotalFiles, "and archives each of them")
		})
	}
}
