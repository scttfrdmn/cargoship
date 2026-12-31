//go:build e2e

package e2e

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestCrossVersionRootedUploadsAreRefused pins the format floor (#3166) on
// the rooted sets v0.43.1 wrote. A release before v0.44.0 kept the slash
// after the bucket in s3://b//x, so it recorded the prefix "/x" and stored
// the upload under /x/uploads/<id>/ (#2132), or under /x//uploads/<id>/ for
// a sync typed with the trailing slash (#2545). The readers found such an
// upload by either spelling of its URL; each now refuses it with the one
// message, by every spelling, as it refuses every upload a release before
// v0.58.0 wrote, and none writes anything.
func TestCrossVersionRootedUploadsAreRefused(t *testing.T) {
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

				urls := []string{
					fmt.Sprintf("s3://%s//%s/uploads/%s", bucket, fixturePrefix, fm.UploadID),
					fmt.Sprintf("s3://%s/%s/uploads/%s", bucket, fixturePrefix, fm.UploadID),
				}
				if rootedSlashSet(set) {
					urls = append(urls, fmt.Sprintf("s3://%s/%s/uploads/%s", bucket, fm.Prefix, fm.UploadID))
				}
				for _, url := range urls {
					for _, cmd := range [][]string{{"info"}, {"list", "--json"}, {"verify"}, {"verify", "--deep"}} {
						runRefused(t, append(cmd, url, "--region", "us-east-1")...)
					}
					restoreDir := t.TempDir()
					args := []string{"restore", url, restoreDir, "--region", "us-east-1"}
					for _, f := range fm.Files {
						args = append(args, "--file", f.ManifestPath)
					}
					runRefused(t, args...)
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
