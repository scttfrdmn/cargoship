package cmd

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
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

// refusingHTTP fails every request it is given, and counts them.
type refusingHTTP struct{ sent *atomic.Int32 }

func (h refusingHTTP) Do(*http.Request) (*http.Response, error) {
	h.sent.Add(1)
	return nil, errors.New("cargoship-test 2206: no S3 here")
}

// rootPinTree makes base/share/docs, holding mine.txt, and base/other/docs,
// holding not-in-scope.txt, with every link in base's path resolved, and
// returns base and the docs under share.
func rootPinTree(t *testing.T) (base, docs string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	for dir, name := range map[string]string{"share": "mine.txt", "other": "not-in-scope.txt"} {
		require.NoError(t, os.MkdirAll(filepath.Join(base, dir, "docs"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(base, dir, "docs", name), []byte("cargoship-test 2206 "+name+"\n"), 0o600))
	}
	return base, filepath.Join(base, "share", "docs")
}

// linkShareToOther renames base/share away and puts a symbolic link to
// base/other in its place; it skips the test where one can't be made.
func linkShareToOther(t *testing.T, base string) {
	t.Helper()
	share := filepath.Join(base, "share")
	require.NoError(t, os.Rename(share, share+".old"))
	if err := os.Symlink(filepath.Join(base, "other"), share); err != nil {
		t.Skipf("can't make a symbolic link here: %v", err)
	}
}

// linkShareToOtherUnlessRefused is linkShareToOther, but returns Windows's
// refusal to rename base/share while a handle is open below it, as a cycle
// holds its watch path open from its start (#2273). Any other failure fails
// the test.
func linkShareToOtherUnlessRefused(t *testing.T, base string) error {
	t.Helper()
	share := filepath.Join(base, "share")
	if err := os.Rename(share, share+".old"); err != nil {
		if runtime.GOOS == "windows" && errors.Is(err, fs.ErrPermission) {
			return err
		}
		require.NoError(t, err)
	}
	if err := os.Symlink(filepath.Join(base, "other"), share); err != nil {
		t.Skipf("can't make a symbolic link here: %v", err)
	}
	return nil
}

// linkDocsToOther renames base/share/docs, the watch path itself, away and
// puts a symbolic link to base/other/docs in its place, as a change
// TestRunOneSync_RechecksTheRoot makes: Windows allows it while a handle is
// open on the directory itself (#2273 review), so the link check runs there
// too. It skips the test where no link can be made.
func linkDocsToOther(t *testing.T, base string) error {
	t.Helper()
	docs := filepath.Join(base, "share", "docs")
	require.NoError(t, os.Rename(docs, docs+".old"))
	if err := os.Symlink(filepath.Join(base, "other", "docs"), docs); err != nil {
		t.Skipf("can't make a symbolic link here: %v", err)
	}
	return nil
}

// replaceDocsChange is replaceDocs, as a change TestRunOneSync_RechecksTheRoot
// makes: Windows allows it while a handle is open on the directory itself.
func replaceDocsChange(t *testing.T, base string) error {
	t.Helper()
	replaceDocs(t, base)
	return nil
}

// replaceDocs renames base/share/docs away and moves base/other/docs into its
// place: another directory, at the same path, with no link.
func replaceDocs(t *testing.T, base string) {
	t.Helper()
	docs := filepath.Join(base, "share", "docs")
	require.NoError(t, os.Rename(docs, docs+".old"))
	require.NoError(t, os.Rename(filepath.Join(base, "other", "docs"), docs))
}

// TestRootPin_Check pins #2206's check: the directory a cycle backs up is
// the one its check of the watch path found, reached through no link.
func TestRootPin_Check(t *testing.T) {
	t.Run("unchanged", func(t *testing.T) {
		_, docs := rootPinTree(t)
		pin := checkPin(t, docs, docs)
		for _, stage := range []string{rootBeforeScan, rootAfterScan, rootBeforeUpload} {
			assert.NoError(t, pin.check(stage), stage)
		}
	})
	t.Run("a parent swapped for a link", func(t *testing.T) {
		base, docs := rootPinTree(t)
		pin := checkPin(t, docs, docs)
		linkShareToOther(t, base)
		err := pin.check(rootBeforeScan)
		require.Error(t, err)
		assert.Equal(t, "watch path "+docs+" is now reached through the link "+filepath.Join(base, "share")+
			", which it wasn't when this cycle checked it, so the cycle stopped before the scan (#2206): it would "+
			"back up another directory under this watch path's name. Check who can change the directories above "+
			"it; the next cycle checks the path again", err.Error())
	})
	t.Run("replaced by another directory", func(t *testing.T) {
		base, docs := rootPinTree(t)
		pin := checkPin(t, docs, docs)
		replaceDocs(t, base)
		err := pin.check(rootAfterScan)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "watch path "+docs+" is another directory than the one this cycle checked: "+
			"it, or a directory above it, was replaced, so the cycle stopped after the scan (#2206)")
	})
	t.Run("gone", func(t *testing.T) {
		base, docs := rootPinTree(t)
		pin := checkPin(t, docs, docs)
		require.NoError(t, os.Rename(docs, filepath.Join(base, "docs.old")))
		err := pin.check(rootBeforeUpload)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "watch path "+docs+" can't be read now (")
		assert.Contains(t, err.Error(), "so the cycle stopped before the upload (#2206)")
	})
	t.Run("a followed watch path names its directory", func(t *testing.T) {
		base, docs := rootPinTree(t)
		latest := filepath.Join(base, "latest")
		pin := checkPin(t, latest, docs)
		replaceDocs(t, base)
		err := pin.check(rootBeforeScan)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "watch path "+latest+" (the directory "+docs+") is another directory")
	})
	t.Run("unreadable at the check: left to the scan", func(t *testing.T) {
		base, _ := rootPinTree(t)
		missing := filepath.Join(base, "missing")
		pin := checkPin(t, missing, missing)
		assert.NoError(t, pin.check(rootBeforeScan), "the scan names a path that can't be read (#705)")
		require.NoError(t, os.Mkdir(missing, 0o750))
		assert.NoError(t, pin.check(rootBeforeScan), "a directory made since is reached through no link")
	})
}

// TestRunOneSync_RechecksTheRoot pins where a cycle checks its pin (#2206):
// a parent swapped for a link, or the directory replaced, after one check is
// caught by the next, before anything is stored. Each hook runs once its
// stage's check has passed. A cycle with force reads nothing from S3 before
// its upload, and its client refuses every request.
//
// #2273: a cycle holds its watch path open from its check, and Windows
// refuses to rename a directory above it then (Access is denied). There the
// swap of a parent can't be made, so the cycle has nothing to catch: it runs
// on, and that case is skipped once it has. #2273 review: the watch path
// itself, which Windows lets be renamed while a handle is open on it, is
// swapped for a link too, so the link check runs on Windows as well.
func TestRunOneSync_RechecksTheRoot(t *testing.T) {
	for _, tc := range []struct {
		name   string
		after  string                                // the check the change follows
		change func(t *testing.T, base string) error // nil, or Windows's refusal of the swap
		want   string
	}{
		{"a link swapped in after the check before the scan", rootBeforeScan, linkShareToOtherUnlessRefused,
			"is now reached through the link"},
		{"the directory replaced after the check before the scan", rootBeforeScan, replaceDocsChange,
			"is another directory than the one this cycle checked"},
		{"a link swapped in after the scan", rootAfterScan, linkShareToOtherUnlessRefused,
			"is now reached through the link"},
		{"the watch path swapped for a link after the check before the scan", rootBeforeScan, linkDocsToOther,
			"is now reached through the link"},
		{"the watch path swapped for a link after the scan", rootAfterScan, linkDocsToOther,
			"is now reached through the link"},
		{"the directory replaced after the scan", rootAfterScan, replaceDocsChange,
			"is another directory than the one this cycle checked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, docs := rootPinTree(t)
			var checked []string
			var refused error // Windows's refusal of the swap (#2273)
			var sent atomic.Int32
			client := s3.New(s3.Options{Region: "us-east-1", Credentials: aws.AnonymousCredentials{},
				HTTPClient: refusingHTTP{sent: &sent}, RetryMaxAttempts: 1})
			p := heldCycle(t, syncRunParams{s3Client: client, bucket: "b", prefix: "p", sourcePath: docs, force: true},
				docs, func(stage string, check func(string) error) error {
					checked = append(checked, stage)
					err := check(stage)
					if err == nil && stage == tc.after && refused == nil {
						refused = tc.change(t, base)
					}
					return err
				})
			_, err := runOneSync(context.Background(), p)
			if refused != nil {
				t.Skipf("Windows refused the swap while the cycle held its watch path, so there was none to catch "+
					"(the cycle ran on: %v): %v", err, refused)
			}
			next := map[string]string{rootBeforeScan: rootAfterScan, rootAfterScan: rootBeforeUpload}[tc.after]
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Contains(t, err.Error(), "so the cycle stopped "+next+" (#2206)")
			assert.Equal(t, next, checked[len(checked)-1], "the check that caught it is the last")
			assert.Zero(t, sent.Load(), "nothing may be sent to S3")
		})
	}
}
