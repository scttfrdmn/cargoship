//go:build e2e

package e2e

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestCrossVersionV0431Uploads_ReadsRefuseTheRemovedLayout pins #3167 on the
// sets v0.43.1 wrote for s3://b//x. A release before v0.44.0 kept the slash
// after the bucket, so it recorded the prefix "/x" and stored the upload
// under /x/uploads/<id>/ (#2132), or under /x//uploads/<id>/ for a sync
// typed with the trailing slash (#2545). No release since v0.58.0 reads an
// upload there: a read by its ID misses at x/uploads/<id>/, finds it with a
// LIST of one key of its root in each tree a release before v0.58.0 stored
// the uploads of x in, and refuses it, exit 1, in the format floor's terms,
// naming the object, never as not found, by every spelling of its URL. None
// writes anything.
func TestCrossVersionV0431Uploads_ReadsRefuseTheRemovedLayout(t *testing.T) {
	ran := 0
	for _, version := range committedFixtureVersions(t) {
		for _, set := range committedFixtureSets(t, version) {
			if !rootedSet(set) {
				continue
			}
			ran++
			dir := filepath.Join(archivesDir, version, set)
			fm := loadFixtureManifest(t, dir)
			t.Run(version+"/"+set, func(t *testing.T) {
				bucket := "read-" + strings.ReplaceAll(version, ".", "-") + "-" + set
				replayFixture(t, bucket, dir)
				stored := listKeys(t, bucket, "")
				found := "s3://" + bucket + "/" + removedRoot(set, fm.UploadID)

				urls := []string{
					fmt.Sprintf("s3://%s//%s/uploads/%s", bucket, fixturePrefix, fm.UploadID),
					fmt.Sprintf("s3://%s/%s/uploads/%s", bucket, fixturePrefix, fm.UploadID),
				}
				if rootedSlashSet(set) {
					urls = append(urls, fmt.Sprintf("s3://%s/%s/uploads/%s", bucket, fm.Prefix, fm.UploadID))
				}
				for _, url := range urls {
					for _, cmd := range [][]string{{"info"}, {"list", "--json"}, {"verify"}, {"verify", "--deep"}} {
						assertRemovedLayoutRefusal(t, runRefused(t, append(cmd, url, "--region", "us-east-1")...), found)
					}
					restoreDir := t.TempDir()
					args := []string{"restore", url, restoreDir, "--region", "us-east-1"}
					for _, f := range fm.Files {
						args = append(args, "--file", f.ManifestPath)
					}
					assertRemovedLayoutRefusal(t, runRefused(t, args...), found)
					assertNothingWritten(t, restoreDir)
				}

				if after := listKeys(t, bucket, ""); strings.Join(after, "\n") != strings.Join(stored, "\n") {
					t.Errorf("the readers changed the bucket's keys:\nbefore %q\nafter  %q", stored, after)
				}
			})
		}
	}
	if ran == 0 {
		t.Fatal("no rooted fixture set is committed, so the test checked nothing")
	}
}

// removedRoot is the root where v0.43.1 stored upload id of set, a rooted
// set (rootedSet): /archives/uploads/<id>/, or /archives//uploads/<id>/ for
// its sync typed with the trailing slash (rootedSlashSet).
func removedRoot(set, id string) string {
	if rootedSlashSet(set) {
		return "/" + fixturePrefix + "//uploads/" + id + "/"
	}
	return "/" + fixturePrefix + "/uploads/" + id + "/"
}

// assertRemovedLayoutRefusal fails unless out, a refused run's, refuses what
// is stored in a tree no release since v0.58.0 reads (#3167), naming an
// object under found, and never as not found.
func assertRemovedLayoutRefusal(t *testing.T, out, found string) {
	t.Helper()
	if !strings.Contains(out, found) || !strings.Contains(out, "no release since reads them (#3167)") {
		t.Errorf("the refusal doesn't name the object under %s it found, in the removed layout's terms:\n%s", found, out)
	}
	if strings.Contains(strings.ToLower(out), "not found") {
		t.Errorf("the refusal reads as a not-found:\n%s", out)
	}
}
