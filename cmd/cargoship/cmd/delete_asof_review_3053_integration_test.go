//go:build integration

package cmd

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/encryption"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// deleteSplit3053 runs delete with args, with what it writes to stdout and
// to stderr apart.
func deleteSplit3053(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	c := NewDeleteCmd()
	c.SetArgs(args)
	c.SetOut(&out)
	c.SetErr(&errOut)
	c.SilenceUsage = true
	c.SilenceErrors = true
	captured := captureStderr(t, func() {
		stdout = captureStdout(t, func() { err = c.Execute() })
	})
	return stdout + out.String(), captured + errOut.String(), err
}

// datedChain3053 syncs len(days) versions under prefix, with args on each,
// --force on the versions force numbers (from 1), and dates each as days says, storing
// its manifest again, sealed with key when key isn't "". It returns
// the versions' upload IDs, oldest first.
func (e *uploadEmulator) datedChain3053(t *testing.T, prefix, key string, force []int, days []string,
	args ...string) []string {
	t.Helper()
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3053 a\n", "b.txt": "cargoship-test 3053 b\n"})
	p := filepath.Join(src, "a.txt")
	for i := range days {
		if i > 0 {
			require.NoError(t, os.WriteFile(p, []byte(fmt.Sprintf("cargoship-test 3053 a, edit %d\n", i)), 0o600))
			mt := time.Now().Add(time.Duration(i) * 5 * time.Minute)
			require.NoError(t, os.Chtimes(p, mt, mt))
		}
		a := slices.Clone(args)
		if slices.Contains(force, i+1) {
			a = append(a, "--force")
		}
		require.NoError(t, e.sync(t, src, prefix, a...))
	}
	kms := e.kms
	if key == "" {
		kms = nil
	}
	var vs []*manifest.Manifest
	srcs := map[string]manifest.ManifestSource{}
	for _, id := range uploadIDs1937(t, e, prefix) {
		m, src, err := manifest.DownloadFromS3WithOptions(ctx, e.s3, kms, e.bucket, prefix, id, manifest.DownloadOptions{})
		require.NoError(t, err)
		vs = append(vs, m)
		srcs[id] = src
	}
	require.Len(t, vs, len(days))
	sort.Slice(vs, func(i, j int) bool { return vs[i].VersionOrdinal < vs[j].VersionOrdinal })
	var ids []string
	for i, m := range vs {
		require.Equal(t, i+1, m.VersionOrdinal)
		ids = append(ids, m.UploadID)
		at, err := time.Parse(time.RFC3339, days[i])
		require.NoError(t, err)
		m.CreatedAt = at
		if key == "" {
			require.NoError(t, m.UploadToS3(ctx, e.s3, true))
			continue
		}
		require.True(t, srcs[m.UploadID].Encrypted)
		plain, err := m.ToJSON()
		require.NoError(t, err)
		sealed, err := encryption.NewKMSEncryptor(e.kms, key).EncryptManifest(ctx, plain,
			encryption.ManifestIdentity{UploadID: m.UploadID})
		require.NoError(t, err)
		body, err := json.Marshal(sealed)
		require.NoError(t, err)
		if strings.HasSuffix(srcs[m.UploadID].Key, ".gz") {
			var b bytes.Buffer
			zw := gzip.NewWriter(&b)
			_, err = zw.Write(body)
			require.NoError(t, err)
			require.NoError(t, zw.Close())
			body = b.Bytes()
		}
		_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(srcs[m.UploadID].Key), Body: bytes.NewReader(body)})
		require.NoError(t, err)
	}
	return ids
}

// TestDelete_RefusesAStampTheSummaryDidntShow pins the #3076 review, round
// 1, finding 1: the stamps delete stores are those of the versions as
// re-checked just before the delete, and a full version that replaces the
// upload stored while it waited, whose stamp the summary didn't show, was
// stored again unseen. Now a stamp the summary didn't show, or showed at
// another time, refuses the delete before anything is written, naming it.
func TestDelete_RefusesAStampTheSummaryDidntShow(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "delete-3053-unshown"
	ids, _ := e.asOfFullChain3005(t, prefix)
	v3, v4 := ids[2], ids[3]
	const v4b = "20261230-30530000000004bb"
	var wrote atomic.Pointer[error]
	// Once the summary's stamps are planned, from the first listing, a
	// writer stores a full version that records it replaced v3 too.
	step := &raceStep{match: isManifestHead(v4), after: true, run: func(*http.Request) {
		err := func() error {
			ctx := context.Background()
			m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v4)
			if err != nil {
				return err
			}
			m.UploadID, m.ReplacesManifestID, m.PreviousManifestID = v4b, v3, ""
			m.CreatedAt = time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC)
			return m.UploadToS3(ctx, e.s3, true)
		}()
		wrote.Store(&err)
	}}
	raceProxy(t, step)
	body := e.manifestBody(t, prefix, v4)

	out, err := runOut(t, NewDeleteCmd(), e.deleteURL3053(prefix, v3), "--region", testRegion, "--yes")
	require.NotNil(t, wrote.Load(), "the writer ran:\n%s", out)
	require.NoError(t, *wrote.Load())
	require.Error(t, err, out)
	t.Log(err)
	assert.Equal(t, ExitError, ExitCode(err), out)
	assert.Contains(t, out, "   Stamp:            upload "+v4+" is stored again", "the summary shows v4's stamp")
	assert.NotContains(t, out, "upload "+v4b+" is stored again", "and not v4b's, which wasn't there")
	msg := err.Error()
	assert.Contains(t, msg, "refusing to delete "+v3+", so nothing was deleted")
	assert.Contains(t, msg, "upload "+v4b+", stored again recording that --as-of counts it from 2026-03-11T00:30:00Z, "+
		"which the summary didn't show")
	assert.Contains(t, msg, "found re-checking just before the delete")
	assert.Contains(t, msg, "run delete again")
	assert.True(t, slices.ContainsFunc(e.keys(t, prefix), func(k string) bool {
		return strings.Contains(k, "/uploads/"+v3+"/")
	}), "v3 is kept")
	assert.Equal(t, body, e.manifestBody(t, prefix, v4), "nothing is stored")
	assert.True(t, e.manifestOf(t, prefix, v4b).NotBefore.IsZero(), "nor is v4b")
	step.off.Store(true)
}

// TestDelete_LeavesAReplacementUndatedOnlyWithTheFlag pins the #3076
// review, round 1, finding 2: a delete whose full version that replaced it
// has an encrypted manifest, which a stamp can't store, was refused with no
// way past, where v0.56.0 deleted it. Now --allow-undated-replacement
// deletes it without the stamp, warning on stderr and naming the version
// it leaves counted from its own time. Without it the refusal, a dry run's
// too, names the flag and what it costs.
func TestDelete_LeavesAReplacementUndatedOnlyWithTheFlag(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "delete-3053-sealed"
	key := e.newKey(t)
	ids := e.datedChain3053(t, prefix, key, []int{4}, []string{"2026-03-08T12:00:00Z", "2026-03-09T12:00:00Z",
		"2026-03-11T00:30:00Z", "2000-01-01T00:00:00Z", "2000-01-02T00:00:00Z"}, "--kms-key-id", key, "--encrypt-manifest")
	v3, v4 := ids[2], ids[3]
	url := e.deleteURL3053(prefix, v3)
	before := e.keys(t, prefix)

	for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
		stdout, stderr, err := deleteSplit3053(t, append([]string{url, "--region", testRegion}, args...)...)
		require.Error(t, err, "%v:\n%s\n%s", args, stdout, stderr)
		assert.Equal(t, ExitError, ExitCode(err), "%v", args)
		msg := err.Error()
		if args[0] == "--dry-run" {
			assert.Contains(t, stdout, "This delete would be REFUSED", "%v", args)
			msg = stdout
		}
		t.Log(args, msg)
		for _, w := range []string{
			"refusing to delete " + v3 + ", so nothing was deleted",
			"version 4 (upload " + v4 + ")",
			"its manifest is encrypted (--encrypt-manifest)",
			"--allow-undated-replacement",
			"counts version 4 (upload " + v4 + ") from its own time, 2000-01-01T00:00:00Z",
		} {
			assert.Contains(t, msg, w, "%v", args)
		}
		assert.ElementsMatch(t, before, e.keys(t, prefix), "%v: nothing is deleted", args)
	}

	stdout, stderr, err := deleteSplit3053(t, url, "--region", testRegion, "--yes", "--allow-undated-replacement")
	require.NoError(t, err, "%s\n%s", stdout, stderr)
	t.Log(stderr)
	assert.Contains(t, stderr, "--allow-undated-replacement", stderr)
	assert.Contains(t, stderr, "upload "+v4+" (version 4)", "the warning names the version left undated")
	assert.Contains(t, stderr, "from its own time, 2000-01-01T00:00:00Z", stderr)
	assert.NotContains(t, stdout, "✅ Stored upload", "nothing is stored again")
	for _, k := range e.keys(t, prefix) {
		assert.NotContains(t, k, "/uploads/"+v3+"/", "v3 is deleted")
	}
}

// TestDelete_StampsAFullVersionThatReplacedADependent pins the #3076
// review, round 1, finding 3: a delete stamped only a full version that
// records it replaced the upload deleted. With --allow-dependents, a full
// version that replaced a version built on it, v3 ← v3i ← v4 (full), counts
// from v3's time through v3i while v3 is there, and from its own and v3i's
// once it is gone: a date before v3 took v4 again. Now delete stamps each
// full version whose time the delete would lower.
func TestDelete_StampsAFullVersionThatReplacedADependent(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "delete-3053-dependent"
	ids := e.datedChain3053(t, prefix, "", []int{5}, []string{"2026-03-08T12:00:00Z", "2026-03-09T12:00:00Z",
		"2026-03-11T00:30:00Z", "2000-01-01T00:00:00Z", "2000-01-02T00:00:00Z", "2000-01-03T00:00:00Z"})
	v3, v3i, v4, v5 := ids[2], ids[3], ids[4], ids[5]
	require.Equal(t, v3, e.manifestOf(t, prefix, v3i).PreviousManifestID, "v3i builds on v3")
	m4 := e.manifestOf(t, prefix, v4)
	require.Empty(t, m4.PreviousManifestID, "v4 is a full version")
	require.Equal(t, v3i, m4.ReplacesManifestID, "that records it replaced v3i")
	dataset, err := manifest.DatasetIDOf(context.Background(), e.manifestOf(t, prefix, ids[0]), nil)
	require.NoError(t, err)
	require.Equal(t, ids[1], e.asOf3005(t, prefix, dataset, "2026-03-10"), "before the delete")

	out, err := runOut(t, NewDeleteCmd(), e.deleteURL3053(prefix, v3), "--region", testRegion, "--yes",
		"--allow-dependents")
	require.NoError(t, err, out)
	t.Log(out)
	assert.Contains(t, out, "   Stamp:            upload "+v4+" is stored again recording that --as-of counts it from "+
		"2026-03-11T00:30:00Z", out)
	assert.Contains(t, out, "✅ Stored upload "+v4+" again, recording that --as-of counts it from 2026-03-11T00:30:00Z.")
	assert.NotContains(t, out, "upload "+v3i+" is stored again", "v3i, a dependent the delete strands, isn't stamped")
	assert.Equal(t, "2026-03-11T00:30:00Z", e.manifestOf(t, prefix, v4).NotBefore.UTC().Format(time.RFC3339))
	got := e.asOf3005(t, prefix, dataset, "2026-03-10")
	assert.NotEqual(t, v4, got, "v4 holds v3's change of 2026-03-11")
	assert.NotEqual(t, v5, got, "and so does v5, built on it")
	assert.Equal(t, v5, e.asOf3005(t, prefix, dataset, "2026-03-11"))
}

// days3053 are the dates of #3053's chain of two full versions in a row:
// v1 to v3 of March 2026, then v4, a full version that replaced v3, and v5,
// one that replaced v4, both from a writer whose clock read 2000.
var days3053 = []string{"2026-03-08T12:00:00Z", "2026-03-09T12:00:00Z", "2026-03-11T00:30:00Z",
	"2000-01-01T00:00:00Z", "2000-01-02T00:00:00Z"}

// twoFull3053 syncs days3053's chain under prefix, with args on each, and
// checks its shape: v4 replaced v3, and v5 replaced v4.
func (e *uploadEmulator) twoFull3053(t *testing.T, prefix, key string, args ...string) []string {
	t.Helper()
	ids := e.datedChain3053(t, prefix, key, []int{4, 5}, days3053, args...)
	kms := e.kms
	if key == "" {
		kms = nil
	}
	for i, replaced := range map[int]string{3: ids[2], 4: ids[3]} {
		m, _, err := manifest.DownloadFromS3WithOptions(context.Background(), e.s3, kms, e.bucket, prefix, ids[i],
			manifest.DownloadOptions{})
		require.NoError(t, err)
		require.Empty(t, m.PreviousManifestID, "version %d is a full version", i+1)
		require.Equal(t, replaced, m.ReplacesManifestID, "version %d records the version it replaced", i+1)
	}
	return ids
}

// TestDelete_StampsTheVersionAfterOneLeftUndated pins the #3076 review,
// round 3, finding 1: the plan counted a stamp it wouldn't store when it
// planned the versions after it. v4, a full version that replaced v3, can't
// be stored again; v5, a full version that replaced v4, counted from v4's
// stamp in the plan, so it got none. With --allow-undated-replacement, v4
// was left undated, and v5 counted from its own time, 2000, so --as-of a
// date before v3 took v5, which holds v3's change. Now the versions after
// one left undated are planned without its stamp, and v5 is stamped.
//   - v4 can't be stored again: another command stored its manifest again
//     after the delete read it (its ETag changed), before the plan checks it.
//     The summary shows v5's stamp, which is stored.
//   - v4's write fails after the prompt: v5 is planned again, and needs a
//     stamp the summary didn't show. Round 3 stored it, a write the summary
//     didn't show; round 4 refused the delete, so a role that may delete
//     but not store the manifest had no way past. Round 5: delete stores
//     nothing for v5, leaves it undated too, as the flag consents to, names
//     it with its time, and deletes v3.
//   - the same write failure without the flag stops the delete.
func TestDelete_StampsTheVersionAfterOneLeftUndated(t *testing.T) {
	e := newUploadEmulator(t)
	for _, tc := range []struct {
		name     string
		step     func(prefix, v4 string) *raceStep
		bothLeft bool // v4 and v5 are both left undated
		noFlag   bool
	}{
		{name: "its manifest changed", step: func(prefix, v4 string) *raceStep {
			return &raceStep{match: isManifestHead(v4), run: func(*http.Request) {
				ctx := context.Background()
				key := manifest.UploadKey(prefix, v4, manifest.ManifestFileNameGZ)
				got, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
				if err != nil {
					return
				}
				defer func() { _ = got.Body.Close() }()
				zr, err := gzip.NewReader(got.Body)
				if err != nil {
					return
				}
				var b bytes.Buffer
				zw := gzip.NewWriter(&b)
				zw.Comment = "stored again" // other bytes, the same manifest
				if _, err := io.Copy(zw, zr); err != nil || zw.Close() != nil {
					return
				}
				_, _ = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
					Body: bytes.NewReader(b.Bytes())})
			}}
		}},
		{name: "its write fails after the prompt", step: func(_, v4 string) *raceStep {
			return &raceStep{every: true, match: isManifestWrite(v4), status: http.StatusForbidden}
		}, bothLeft: true},
		{name: "its write fails after the prompt, without the flag", step: func(_, v4 string) *raceStep {
			return &raceStep{every: true, match: isManifestWrite(v4), status: http.StatusForbidden}
		}, noFlag: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := "delete-3053-undated-" + strings.NewReplacer(" ", "-", ",", "").Replace(tc.name)
			ids := e.twoFull3053(t, prefix, "")
			v3, v4, v5 := ids[2], ids[3], ids[4]
			dataset, err := manifest.DatasetIDOf(context.Background(), e.manifestOf(t, prefix, ids[0]), nil)
			require.NoError(t, err)
			step := tc.step(prefix, v4)
			raceProxy(t, step)
			before := e.keys(t, prefix)

			args := []string{e.deleteURL3053(prefix, v3), "--region", testRegion, "--yes"}
			if !tc.noFlag {
				args = append(args, "--allow-undated-replacement")
			}
			stdout, stderr, err := deleteSplit3053(t, args...)
			step.off.Store(true)
			t.Log(stdout, stderr, err)
			if tc.noFlag {
				require.Error(t, err, "%s\n%s", stdout, stderr)
				assert.Contains(t, err.Error(), "refusing to delete "+v3+", so nothing was deleted")
				assert.Contains(t, err.Error(), "version 4 (upload "+v4+")")
				assert.True(t, e.manifestOf(t, prefix, v4).NotBefore.IsZero(), "v4 is as it was")
				assert.True(t, e.manifestOf(t, prefix, v5).NotBefore.IsZero(), "and so is v5")
				assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is deleted")
				return
			}
			require.NoError(t, err, "%s\n%s", stdout, stderr)
			assert.Contains(t, stderr, "this delete leaves upload "+v4+" (version 4) counted from its own time, "+
				"2000-01-01T00:00:00Z", "v4 is named undated")
			if tc.bothLeft {
				assert.Contains(t, stderr, "this delete leaves upload "+v5+" (version 5) counted from its own time, "+
					"2000-01-02T00:00:00Z, not from 2026-03-11T00:30:00Z", "v5 is named undated, with its time")
				assert.Contains(t, stderr, "the summary didn't show this stamp, so delete stores nothing for it")
				assert.NotContains(t, stdout, "✅ Stored upload "+v5, "v5 isn't stored unseen")
				assert.True(t, e.manifestOf(t, prefix, v4).NotBefore.IsZero(), "v4 is as it was")
				assert.True(t, e.manifestOf(t, prefix, v5).NotBefore.IsZero(), "and so is v5")
				assert.NotContains(t, uploadIDs(e.keys(t, prefix), prefix), v3, "v3 is deleted")
				return
			}
			assert.Contains(t, stdout, "✅ Stored upload "+v5+" again, recording that --as-of counts it from "+
				"2026-03-11T00:30:00Z.", "v5 is stamped")
			assert.Equal(t, "2026-03-11T00:30:00Z", e.manifestOf(t, prefix, v5).NotBefore.UTC().Format(time.RFC3339))
			assert.True(t, e.manifestOf(t, prefix, v4).NotBefore.IsZero(), "v4 is left undated")
			assert.NotEqual(t, v5, e.asOf3005(t, prefix, dataset, "2026-03-10"), "v5 holds v3's change of 2026-03-11")
			assert.Equal(t, v5, e.asOf3005(t, prefix, dataset, "2026-03-11"))
		})
	}
}

// TestDelete_NamesEachVersionLeftUndatedWithItsTime pins the #3076 review,
// round 3, finding 2: v4 and v5, two full versions in a row, both with an
// encrypted manifest. The plan counted v4's stamp for v5, so v5 wasn't named
// at all, and the times it said of a version left undated were those it
// would count from with the others' stamps stored. Now each is named, with
// the time it counts from once the delete leaves all of them undated, in
// the refusal, a dry run's, and the warning of --allow-undated-replacement.
func TestDelete_NamesEachVersionLeftUndatedWithItsTime(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "delete-3053-two-sealed"
	key := e.newKey(t)
	ids := e.twoFull3053(t, prefix, key, "--kms-key-id", key, "--encrypt-manifest")
	v3, v4, v5 := ids[2], ids[3], ids[4]
	url := e.deleteURL3053(prefix, v3)
	before := e.keys(t, prefix)

	for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
		stdout, stderr, err := deleteSplit3053(t, append([]string{url, "--region", testRegion}, args...)...)
		require.Error(t, err, "%v:\n%s\n%s", args, stdout, stderr)
		msg := err.Error()
		if args[0] == "--dry-run" {
			msg = stdout
		}
		t.Log(args, msg)
		for _, w := range []string{
			"version 4 (upload " + v4 + ") from its own time, 2000-01-01T00:00:00Z",
			"version 5 (upload " + v5 + ")",
			"from its own time, 2000-01-02T00:00:00Z",
		} {
			assert.Contains(t, msg, w, "%v", args)
		}
		assert.ElementsMatch(t, before, e.keys(t, prefix), "%v: nothing is deleted", args)
	}

	stdout, stderr, err := deleteSplit3053(t, url, "--region", testRegion, "--yes", "--allow-undated-replacement")
	require.NoError(t, err, "%s\n%s", stdout, stderr)
	t.Log(stdout, stderr)
	for _, w := range []string{
		"this delete leaves upload " + v4 + " (version 4) counted from its own time, 2000-01-01T00:00:00Z",
		"this delete leaves upload " + v5 + " (version 5) counted from its own time, 2000-01-02T00:00:00Z",
	} {
		assert.Contains(t, stderr, w)
	}
	assert.Contains(t, stdout, "   Undated:          upload "+v5+" can't be stored again", "the summary names v5 too")
}
