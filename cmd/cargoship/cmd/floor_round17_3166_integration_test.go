//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// #3166 review round 17, rule K: a prune never says to remove an object by
// hand, and judges no set of what it keeps to choose when it may. Round 18,
// rule K': past a nested manifest it doesn't judge, it names no deletion of
// any kind, a cargoship delete of an interrupted upload there included, and
// says this release's prune can't go past it.

// noRemovalByHand3166 fails if a prune's refusal past a nested object it
// doesn't judge, msg, names a deletion of any kind (rules K and K'), or if
// what it wrote, stdout and stderr, says to remove that object by hand.
// "by hand" and "cargoship delete" are checked in msg alone: #2662's Not
// deleted lines, which predate #3166, say "by hand" of other objects.
func noRemovalByHand3166(t *testing.T, msg, stdout, stderr string) {
	t.Helper()
	for _, hand := range []string{"aws s3api delete-object", "delete-object", "remove that object", "keep it"} {
		assert.NotContains(t, stdout, hand, "a prune says to remove nothing by hand:\n%s", stdout)
		assert.NotContains(t, stderr, hand, "a prune says to remove nothing by hand:\n%s", stderr)
	}
	for _, del := range []string{"aws s3api", "delete-object", "remove that object", "keep it", "by hand",
		"cargoship delete"} {
		assert.NotContains(t, msg, del, "past a nested object it doesn't judge, a prune names no deletion:\n%s", msg)
	}
}

// TestPrune_SaysNoRemovalByHandPastANestedManifestItDoesntJudge pins rule
// K: past a nested final manifest that isn't gzip, and past a web app's
// manifest.json in the tree a direct version stored, a prune said to remove
// the object by hand, with aws s3api delete-object, unless the set of what
// it kept, found incomplete in each of rounds 15 and 16, held its key: each
// gap lost data. It says now that this release's prune can't go past it, at
// the first look, in a dry run and at the look just before the deletes, and
// nothing is changed. Round 18, rule K': past a damaged partial manifest
// alone, as an interrupted upload's root holds, it named `cargoship delete
// --allow-unreadable` of the root, which takes the file beside it too.
func TestPrune_SaysNoRemovalByHandPastANestedManifestItDoesntJudge(t *testing.T) {
	for _, kind := range []struct{ name, object, body string }{
		{"a final manifest that isn't gzip", manifest.ManifestFileNameGZ, "cargoship-test 3166 r17: not gzip"},
		{"a web app's manifest.json", "manifest.json", `{"name": "cargoship-test 3166 r17 web app"}`},
		{"a partial manifest alone that isn't gzip", manifest.PartialManifestFileNameGZ, "cargoship-test 3166 r18: not gzip"},
	} {
		for _, look := range []string{"the first look", "a dry run", "the look just before the deletes"} {
			t.Run(kind.name+", "+look, func(t *testing.T) {
				e := newUploadEmulator(t)
				const prefix = "r17byhand"
				v1, v2 := e.datasetOf2662(t, prefix)
				require.True(t, v1.IsDirectUpload(), "v1 stores its tree under files/")
				root := prefix + "/uploads/" + v1.UploadID + "/files/site/uploads/x/"
				target := root + "files/f.txt" // marks nothing until a manifest is stored beside it
				e.putObject(t, target, "cargoship-test 3166 r17 a file there")
				e.plantKey2662(t, prefix, v1, target)
				key := root + kind.object
				relook := look == "the look just before the deletes"
				store := func() {
					if _, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
						Key: aws.String(key), Body: bytes.NewReader([]byte(kind.body))}); err != nil {
						t.Errorf("store %s: %v", key, err)
					}
				}
				race := &raceStep{match: func(r *http.Request) bool {
					return relook && r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, ".pre-compact.bak")
				}, run: func(*http.Request) { store() }}
				raceProxy(t, race)
				if !relook {
					store()
				}
				before := e.keys(t, prefix)

				args := []string{"--" + allowNestedUploadsFlag}
				if look == "a dry run" {
					args = append(args, "--dry-run")
				}
				stdout, stderr, err := e.pruneSplit(t, prefix, v2.DatasetID, 1, args...)
				t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
				require.Equal(t, relook, race.fired.Load(), "the manifest was stored while prune compacted, or before")
				require.Error(t, err)
				assert.Equal(t, ExitError, ExitCode(err), "%v", err)
				msg := err.Error()
				t.Log(msg)
				if relook {
					assert.Contains(t, msg, "so nothing was deleted (the compacted versions are valid)")
					assert.Contains(t, msg, "found re-checking just before the deletes")
				} else {
					assert.Contains(t, msg, "so nothing was changed")
					assert.Equal(t, before, e.keys(t, prefix), "nothing is changed")
				}
				assert.Contains(t, msg, "s3://"+e.bucket+"/"+key)
				assert.Contains(t, msg, "; "+nestedNotJudgedUpgrade+nestedPruneCantPass, msg)
				floortest.AssertEachWayOnOnce(t, msg, "upgrade cargoship", nestedPruneCantPass)
				noRemovalByHand3166(t, msg, stdout, stderr)
				left := e.keys(t, prefix)
				assert.Contains(t, left, target, "nothing was deleted")
				assert.Contains(t, left, key, "nothing was deleted")
				assert.Contains(t, left, manifest.UploadKey(prefix, v1.UploadID, manifest.ManifestFileNameGZ), "v1 is kept")
			})
		}
	}
}

// TestPrune_NamesNoDeleteOfANestedUploadItDoesntJudge pins rule K' past a
// damaged partial manifest of a nested upload. Round 17 named the delete of
// the upload there when its root held partial manifests alone, as an
// interrupted upload's does, judged by those names alone: `cargoship delete
// --allow-unreadable` of the root takes whatever else it holds. Beside a
// final manifest, round 17 named no delete; alone, it named one. Neither
// names a deletion now.
func TestPrune_NamesNoDeleteOfANestedUploadItDoesntJudge(t *testing.T) {
	for _, alone := range []bool{false, true} {
		t.Run(map[bool]string{false: "beside a final manifest", true: "alone"}[alone], func(t *testing.T) {
			e := newUploadEmulator(t)
			n := e.pruneNested3166(t, fmt.Sprintf("r18partial%v", alone))
			final := n.bRoot() + manifest.ManifestFileNameGZ
			require.Contains(t, e.keys(t, n.prefix), final, "B stores its final manifest")
			if alone {
				e.deleteKeys(t, final)
			}
			damaged := n.bRoot() + manifest.PartialManifestFileNameGZ
			e.putObject(t, damaged, "cargoship-test 3166 r17: not a manifest")
			before := e.keys(t, n.prefix)

			for _, args := range [][]string{{"--dry-run", "--" + allowNestedUploadsFlag}, {"--" + allowNestedUploadsFlag}} {
				stdout, stderr, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1, args...)
				t.Logf("%v stdout:\n%s\nstderr:\n%s", args, stdout, stderr)
				require.Error(t, err, "%v", args)
				assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
				msg := err.Error()
				assert.Contains(t, msg, "s3://"+e.bucket+"/"+damaged)
				assert.Contains(t, msg, "; "+nestedNotJudgedUpgrade+nestedPruneCantPass, msg)
				floortest.AssertEachWayOnOnce(t, msg, "upgrade cargoship", nestedPruneCantPass)
				noRemovalByHand3166(t, msg, stdout, stderr)
				assert.Equal(t, before, e.keys(t, n.prefix), "%v: nothing is changed", args)
			}
		})
	}
}
