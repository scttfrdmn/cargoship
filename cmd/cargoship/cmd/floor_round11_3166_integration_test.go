//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// #3166 review round 11: the resumes of an interrupted incremental upload,
// `sync --force`, and delete and prune with --allow-nested-uploads, each
// over a manifest the format floor refuses.

// floorKinds3166 are the manifests the format floor refuses, as raw writes
// them, with the way on from each.
var floorKinds3166 = []struct {
	name string
	raw  func(id string) map[string]any
	way  string
}{
	{"a release before v0.58.0's", belowRaw3166, floor.ManifestWayOn},
	{"a later release's", laterRaw3166, floor.NewerWayOn},
}

// interruptedOnARefusedHead3166 stores version 1 of a source under prefix,
// then version 2 on it, the dataset's HEAD, and interrupts an `upload
// --incremental` on version 1: numbered 3, as #1795's is, or, not numbered,
// with no dataset ID or number, as a state before #1454 saved one. It then
// stores raw as version 2's manifest, one the format floor refuses.
func interruptedOnARefusedHead3166(t *testing.T, e *uploadEmulator, prefix string, numbered bool,
	raw func(id string) map[string]any) interruptedIncremental {
	t.Helper()
	ctx := context.Background()
	src := interruptedSource(t)
	_, err := e.upload(t, src, prefix, "--direct-upload=false")
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	first, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	rewriteVersion(t, src, "v2")
	_, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1),
		"--direct-upload=false")
	require.NoError(t, err)
	v2 := e.newUploadID(t, prefix, v1)
	changed := rewriteVersion(t, src, "v3")
	id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, v1
		cfg.IncludeOnlyFiles = changed
		if numbered {
			cfg.DatasetID, cfg.VersionOrdinal = first.DatasetID, 3
		}
	})
	e.putRawManifest(t, prefix, v2, raw(v2))
	return interruptedIncremental{src: src, prefix: prefix, root: v2, parent: v1, id: id}
}

// TestResumes_RefuseAHeadTheFormatFloorRefuses pins item 1: with the
// dataset's HEAD a manifest the format floor refuses, `upload --resume`
// was refused (refuseFloorUnread), and `cargoship resume` and `create
// upload --resume` went on: judgeResumedVersion passed it to
// refuseUnreadHeadDowngrade alone, and the version number's check only
// warned of it. Each resume is refused now, exit 1, with the way on once,
// and stores nothing.
func TestResumes_RefuseAHeadTheFormatFloorRefuses(t *testing.T) {
	for i, p := range resumePaths {
		for j, k := range floorKinds3166 {
			for _, numbered := range []bool{true, false} {
				name := fmt.Sprintf("%s/%s/numbered=%v", p.name, k.name, numbered)
				t.Run(name, func(t *testing.T) {
					e := newUploadEmulator(t)
					u := interruptedOnARefusedHead3166(t, e, fmt.Sprintf("r11-resume-%d-%d-%v", i, j, numbered), numbered,
						k.raw)
					before := e.keys(t, u.prefix+"/uploads/"+u.id)

					out, err := p.resume(t, e, u)
					t.Log(out, err)
					require.Error(t, err, "a resume must not go past a HEAD the format floor refuses: %s", out)
					assert.Equal(t, ExitError, ExitCode(err), "%v", err)
					msg := err.Error()
					assert.Contains(t, msg, u.root, "the refusal names the manifest")
					assert.Contains(t, msg, "refused")
					floortest.AssertEachWayOnOnce(t, msg, k.way)
					assert.LessOrEqual(t, strings.Count(out, k.way), 1, "no warning says the way on again:\n%s", out)
					assert.NotContains(t, msg, "readable and retry")
					assert.NotRegexp(t, `(?i)\bfix\b`, msg, "no advice to fix the read")
					if k.way == floor.ManifestWayOn {
						assert.Contains(t, msg, "also remove the upload with that release's `cargoship delete`")
					}
					assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
					assert.ElementsMatch(t, before, e.keys(t, u.prefix+"/uploads/"+u.id), "nothing is stored")
					_, serr := resume.LoadState(u.id)
					assert.NoError(t, serr, "a refusal before anything is written keeps the local state")
				})
			}
		}
	}
}

// refusalOf is what a delete or a prune that out and err are of refused
// with: its error, or, for a dry run, whose error is silent, all its
// output prints after the refusal's marker.
func refusalOf(out string, err error) string {
	if _, refused, ok := strings.Cut(out, "⛔ This delete would be REFUSED: "); ok {
		return refused
	}
	return err.Error()
}

// TestDelete_ANestedUploadOfALaterReleaseIsRefusedWhateverTheFlags pins
// item 2 for delete: --allow-nested-uploads deleted an upload stored in a
// root nested in the deleted one's, its manifest too, without reading it,
// so one a later release stored went with it. It is refused now whatever
// the flags, says to upgrade, once, and offers no flag; one a release
// before v0.58.0 stored is still deleted with the flag.
func TestDelete_ANestedUploadOfALaterReleaseIsRefusedWhateverTheFlags(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprintf("partial=%v", partial), func(t *testing.T) {
			e := newUploadEmulator(t)
			n := e.nest2877(t, fmt.Sprintf("r11nestedlater%v", partial), false)
			if partial { // an interrupted upload a later release runs there
				e.putRawPartial3166(t, n.bPrefix, n.b, laterRaw3166(n.b))
				_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
					Key: aws.String(n.bRoot() + manifest.ManifestFileNameGZ)})
				require.NoError(t, err)
			} else {
				e.putRawManifest(t, n.bPrefix, n.b, laterRaw3166(n.b))
			}
			url := n.url(e.bucket)
			before := e.keys(t, n.prefix)
			for _, flags := range [][]string{
				{"--yes", "--" + allowNestedUploadsFlag},
				{"--dry-run", "--" + allowNestedUploadsFlag},
				{"--yes"},
				{"--yes", "--" + allowNestedUploadsFlag, "--allow-unreadable", "--allow-dependents"},
			} {
				t.Run(strings.Join(flags, " "), func(t *testing.T) {
					out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion}, flags...)...)
					t.Log(out)
					require.Error(t, err, out)
					assert.Equal(t, ExitError, ExitCode(err), "%v", err)
					msg := refusalOf(out, err)
					assert.Contains(t, msg, "refusing to delete upload "+n.a+", so nothing was deleted")
					assert.Contains(t, msg, "No flag of this release's deletes past it, --"+allowNestedUploadsFlag+
						" included")
					assert.Contains(t, msg, "s3://"+e.bucket+"/"+n.bRoot())
					floortest.AssertEachWayOnOnce(t, msg, floor.NewerWayOn)
					assert.NotContains(t, msg, "Before you pass --"+allowNestedUploadsFlag, "no flag is offered")
					assert.NotContains(t, strings.ToLower(out), "fix access")
					assert.Equal(t, before, e.keys(t, n.prefix), "nothing is deleted")
				})
			}
		})
	}
}

// TestPrune_ANestedUploadOfALaterReleaseIsRefusedWhateverTheFlags pins
// item 2 for dataset prune: a pruned version whose manifest names the
// manifest of an upload stored in its root had prune delete it with
// --allow-nested-uploads, unread. One a later release stored refuses the
// prune whatever the flags, in a dry run too. One a release before v0.58.0
// stored was pruned with the flag; round 15, rule J: it isn't judged, so the
// flag refuses too, saying to upgrade first, and naming that release's
// delete; followed by hand, the prune goes ahead.
func TestPrune_ANestedUploadOfALaterReleaseIsRefusedWhateverTheFlags(t *testing.T) {
	for _, k := range floorKinds3166 {
		t.Run(k.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			n := e.nest2935(t, "r11prunenested", false)
			target := n.bRoot() + manifest.ManifestFileNameGZ
			e.plantKey2662(t, n.prefix, n.v1, target)
			e.putRawManifest(t, n.bPrefix, n.b.UploadID, k.raw(n.b.UploadID))
			if k.way == floor.ManifestWayOn {
				before := e.keys(t, n.prefix)
				_, _, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1, "--"+allowNestedUploadsFlag)
				require.Error(t, err, "the flag alone doesn't prune past a manifest it doesn't read whole")
				assert.Equal(t, ExitError, ExitCode(err), "%v", err)
				msg := err.Error()
				way := nestedNotJudgedUpgrade + "delete the upload stored there first with " + nestedBelowDelete +
					", or remove that object, unjudged, with " + keyCommand("delete-object", "--key", e.bucket, target) +
					", then prune again"
				assert.Contains(t, msg, "; "+way)
				floortest.AssertEachWayOnOnce(t, msg, "upgrade cargoship", nestedBelowDelete, "remove that object")
				assert.NotContains(t, msg, floor.ManifestWayOn, "its own way on is no way on from a nested root")
				assert.Equal(t, before, e.keys(t, n.prefix), "nothing is changed")
				e.deleteKeys(t, target) // the way on, followed
				stdout, stderr, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1, "--"+allowNestedUploadsFlag)
				t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
				require.NoError(t, err, "then the prune goes ahead")
				return
			}
			before := e.keys(t, n.prefix)
			for _, args := range [][]string{{"--" + allowNestedUploadsFlag}, {"--dry-run", "--" + allowNestedUploadsFlag}, nil} {
				stdout, stderr, err := e.pruneSplit(t, n.prefix, n.v2.DatasetID, 1, args...)
				t.Logf("%v stdout:\n%s\nstderr:\n%s", args, stdout, stderr)
				require.Error(t, err, "%v", args)
				assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
				msg := err.Error()
				assert.Contains(t, msg, "refusing to prune dataset "+n.v2.DatasetID+", so nothing was changed")
				assert.Contains(t, msg, "No flag of this release's deletes past it, --"+allowNestedUploadsFlag+" included")
				floortest.AssertEachWayOnOnce(t, msg, floor.NewerWayOn)
				assert.NotContains(t, msg, "Before you pass --"+allowNestedUploadsFlag, "no flag is offered")
				assert.Equal(t, before, e.keys(t, n.prefix), "%v: nothing is changed", args)
			}
		})
	}
}

// TestSync_ForceRefusesWhatTheFloorRefusesAndWarnsOfTheRest pins the sweep
// of item 1 for `sync --force`: its listing of the versions it numbers the
// full version after warned of each manifest it couldn't read and started a
// new dataset, past one the format floor refuses, whatever wrote it. Such a
// manifest now refuses it, before it stores anything; a damaged one still
// gets the warning.
func TestSync_ForceRefusesWhatTheFloorRefusesAndWarnsOfTheRest(t *testing.T) {
	for _, k := range floorKinds3166 {
		t.Run(k.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := tenFileTree(t)
			sync := func(args ...string) (string, error) {
				c := NewSyncCmd()
				var out bytes.Buffer
				c.SetArgs(append([]string{src, "s3://" + e.bucket, "--writer-id", "w1", "--region", testRegion,
					"--quiet"}, args...))
				c.SetOut(&out)
				c.SetErr(&out)
				c.SilenceUsage = true
				var err error
				stderr := captureStderr(t, func() { err = c.Execute() })
				return out.String() + stderr, err
			}
			_, err := sync()
			require.NoError(t, err)
			const prefix = "writers/w1"
			const refused = "20261130-3166f00000000001"
			e.putRawManifest(t, prefix, refused, k.raw(refused))
			before := e.keys(t, prefix)

			out, err := sync("--force")
			t.Log(out, err)
			require.Error(t, err)
			assert.Equal(t, ExitError, ExitCode(err))
			msg := err.Error()
			assert.Contains(t, msg, "sync --force refused, so nothing was stored")
			assert.Contains(t, msg, refused)
			floortest.AssertEachWayOnOnce(t, msg, k.way)
			assert.NotRegexp(t, `(?i)\bfix\b`, msg)
			assert.NotContains(t, out, "starts a new dataset")
			assert.Equal(t, before, e.keys(t, prefix), "nothing is stored")

			// A damaged manifest in its place still gets the warning, and the
			// full version is stored.
			e.putKey(t, prefix+"/uploads/"+refused+"/"+manifest.ManifestFileNameGZ, "not a manifest")
			out, err = sync("--force")
			require.NoError(t, err, out)
			assert.Contains(t, out, "--force: the previous versions can't be read")
			assert.Greater(t, len(e.keys(t, prefix)), len(before), "the full version is stored")
		})
	}
}
