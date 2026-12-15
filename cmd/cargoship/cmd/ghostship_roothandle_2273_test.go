package cmd

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The contents of mine.txt in the watch path, and of the file of that name
// outside it, which no cycle may read (#2273). They differ in size, so a
// scan's record of either tells which it read.
const (
	mine2273  = "cargoship-test 2273: the watch path's mine.txt\n"
	other2273 = "cargoship-test 2273: outside the watch path, which no cycle may read\n"
)

// handleTree2273 makes base/share/docs, the watch path, holding mine.txt, and
// base/other/docs, outside it, holding a mine.txt of its own and
// not-in-scope.txt, with every link in base's path resolved (macOS's /var is
// a link). It returns base and the docs under share. It skips the test where
// a symbolic link can't be made, as on Windows without the privilege.
func handleTree2273(t *testing.T) (base, docs string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	if err := os.Symlink(base, filepath.Join(base, "probe")); err != nil {
		t.Skipf("can't make a symbolic link here: %v", err)
	}
	require.NoError(t, os.Remove(filepath.Join(base, "probe")))
	for path, body := range map[string]string{
		filepath.Join("share", "docs", "mine.txt"):         mine2273,
		filepath.Join("other", "docs", "mine.txt"):         other2273,
		filepath.Join("other", "docs", "not-in-scope.txt"): other2273,
	} {
		require.NoError(t, os.MkdirAll(filepath.Join(base, filepath.Dir(path)), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(base, path), []byte(body), 0o600))
	}
	return base, filepath.Join(base, "share", "docs")
}

// linkSwap2273 is a directory of the tree handleTree2273 makes, swapped for
// a symbolic link to the directory at the same place under base/other.
type linkSwap2273 struct {
	t        *testing.T
	dir, to  string // the directory swapped, and where the link points
	swapped  bool
	refusals int // swaps the OS refused, on Windows only
}

// newLinkSwap2273 is the swap of base/rel for a link to base/other's.
func newLinkSwap2273(t *testing.T, base, rel, otherRel string) *linkSwap2273 {
	return &linkSwap2273{t: t, dir: filepath.Join(base, rel), to: filepath.Join(base, otherRel)}
}

// swap renames the directory away and puts the link in its place. Windows
// can refuse to rename a directory another handle is open in, which a cycle
// holding its watch path open may be: the swap is then not made, and said.
func (s *linkSwap2273) swap() {
	s.t.Helper()
	if err := os.Rename(s.dir, s.dir+".old"); err != nil {
		if runtime.GOOS != "windows" {
			s.t.Errorf("rename %s away: %v", s.dir, err)
			return
		}
		s.refusals++
		s.t.Logf("Windows refused the swap of %s, which the cycle holds open: %v", s.dir, err)
		return
	}
	if err := os.Symlink(s.to, s.dir); err != nil {
		s.t.Errorf("link %s to %s: %v", s.dir, s.to, err)
	}
	s.swapped = true
}

// undo takes the link away and puts the directory back.
func (s *linkSwap2273) undo() {
	s.t.Helper()
	if !s.swapped {
		return
	}
	s.swapped = false
	if err := os.Remove(s.dir); err != nil {
		s.t.Errorf("remove the link %s: %v", s.dir, err)
	}
	if err := os.Rename(s.dir+".old", s.dir); err != nil {
		s.t.Errorf("put %s back: %v", s.dir, err)
	}
}

// swaps2273 are the swaps #2273's tests make: a directory above the watch
// path, and the watch path itself, each for a link to its counterpart
// outside it.
var swaps2273 = []struct {
	name        string
	rel, other  string // relative to base
	description string
}{
	{"a directory above the watch path", "share", "other", "share"},
	{"the watch path itself", filepath.Join("share", "docs"), filepath.Join("other", "docs"), "docs"},
}

// TestRunOneSync_TheScanReadsTheRootItOpened is #2273: a cycle checks that
// its watch path is the directory its check found before its scan and after
// it (#2206), but the scan read the path by its name, so a link put in place
// after one check and taken away before the next had the scan read the tree
// it pointed to. The delta then held the files outside the watch path, and
// their sizes. The cycle now reads the directory through a handle it opened
// before either check, so the swap changes nothing it reads. A dry run with
// force reads nothing from S3, and its client refuses every request.
func TestRunOneSync_TheScanReadsTheRootItOpened(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("TEMPORARY (#2273): this commit has no fix; it shows the test failing on Windows CI, and the fix's commit runs it everywhere")
	}
	for _, tc := range swaps2273 {
		t.Run(tc.name, func(t *testing.T) {
			base, docs := handleTree2273(t)
			sw := newLinkSwap2273(t, base, tc.rel, tc.other)
			t.Cleanup(sw.undo)
			pin := pinRoot(docs, docs)
			check := func(stage string) error {
				if stage == rootAfterScan {
					sw.undo() // gone again before the next check
				}
				err := pin.check(stage)
				if err == nil && stage == rootBeforeScan {
					sw.swap() // just after the check before the scan
				}
				return err
			}
			var sent atomic.Int32
			client := s3.New(s3.Options{Region: "us-east-1", Credentials: aws.AnonymousCredentials{},
				HTTPClient: refusingHTTP{sent: &sent}, RetryMaxAttempts: 1})
			res, err := runOneSync(context.Background(), syncRunParams{s3Client: client, bucket: "b", prefix: "p",
				sourcePath: docs, force: true, dryRun: true, rootCheck: check})
			require.NoError(t, err, "the swap was undone before the next check, which passes")
			require.NotNil(t, res.Delta)
			got := map[string]int64{}
			for _, f := range res.Delta.New {
				got[f.Path] = f.Size
			}
			assert.Equal(t, map[string]int64{"mine.txt": int64(len(mine2273))}, got,
				"the scan reads the watch path's files, and none outside it")
			assert.Zero(t, sent.Load(), "nothing may be sent to S3")
		})
	}
}
