//go:build e2e

package e2e

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCrossVersionRootedUploadsAreRead pins the readers' half of #2132. A
// release before v0.44.0 kept the slash after the bucket in s3://b//x, so it
// recorded the prefix "/x" and stored the upload under /x/uploads/<id>/: its
// manifest, its chunks and its direct files (the rooted sets, which v0.43.1
// wrote). No reader looked there, so info, list, verify and restore failed
// with NoSuchKey, naming s3://b/x/uploads/<id>/ as the location.
//
// Each now reads such an upload by either spelling of its URL: as typed for
// the upload, s3://b//x/…, which TestCrossVersionArchiveReadability and
// TestCrossVersionDeepVerify read every rooted set by, and as every release
// since v0.44.0 prints it, s3://b/x/…. Each says where the upload is stored,
// and none writes anything.
//
// #2545: v0.43.1's sync to s3://b//x/, typed with the trailing slash, which
// upload trimmed and sync didn't, recorded "/x/" and stored the upload under
// /x//uploads/<id>/ (rooted-slash-sync), where no reader looked either. It is
// read by s3://b//x//…, as typed, too.
func TestCrossVersionRootedUploadsAreRead(t *testing.T) {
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
				// The upload's root as the release keyed it from the prefix it
				// recorded: /archives/uploads/<id>/, or /archives//uploads/<id>/.
				note := fmt.Sprintf("is stored under s3://%s/%s/uploads/%s/,", bucket, fm.Prefix, fm.UploadID)

				urls := []string{
					fmt.Sprintf("s3://%s//%s/uploads/%s", bucket, fixturePrefix, fm.UploadID),
					fmt.Sprintf("s3://%s/%s/uploads/%s", bucket, fixturePrefix, fm.UploadID),
				}
				if rootedSlashSet(set) {
					urls = append(urls, fmt.Sprintf("s3://%s/%s/uploads/%s", bucket, fm.Prefix, fm.UploadID))
				}
				for _, url := range urls {
					for _, cmd := range [][]string{{"info"}, {"list", "--json"}, {"verify"}} {
						out := runCargoship(t, append(cmd, url, "--region", "us-east-1")...)
						if !strings.Contains(out, note) {
							t.Errorf("%s %s doesn't say %q:\n%s", cmd[0], url, note, out)
						}
						if cmd[0] != "list" {
							continue
						}
						for _, f := range fm.Files {
							if !strings.Contains(out, f.ManifestPath) {
								t.Errorf("list %s doesn't name %s:\n%s", url, f.ManifestPath, out)
							}
						}
					}
					// #2139 review L3: every layout, rooted-direct's files too.
					runCargoship(t, "verify", url, "--deep", "--region", "us-east-1")

					restoreDir := t.TempDir()
					args := []string{"restore", url, restoreDir, "--region", "us-east-1"}
					for _, f := range fm.Files {
						args = append(args, "--file", f.ManifestPath)
					}
					runCargoship(t, args...)
					for _, f := range fm.Files {
						got, err := os.ReadFile(findFileByBase(t, restoreDir, f.Base))
						if err != nil {
							t.Fatalf("restore %s: %s: %v", url, f.Base, err)
						}
						if sum := sha256.Sum256(got); hex.EncodeToString(sum[:]) != f.SHA256 {
							t.Errorf("restore %s: %s isn't the file v0.43.1 stored (%d bytes, want %d)", url, f.Base, len(got), f.Size)
						}
					}
				}

				// The readers wrote nothing: no manifest at the current
				// location, and nothing else.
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
