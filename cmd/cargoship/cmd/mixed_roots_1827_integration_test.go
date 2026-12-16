//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// infoJSON runs `info --json` on url and returns its stdout and stderr apart.
func infoJSON(t *testing.T, url string) (stdout, stderr string, err error) {
	t.Helper()
	c := NewInfoCmd()
	c.SetArgs([]string{url, "--json", "--region", testRegion})
	c.SilenceUsage = true
	stderr = captureStderr(t, func() {
		stdout = captureStdout(t, func() { err = c.Execute() })
	})
	return stdout, stderr, err
}

// mixedField returns the mixed_source_roots field of a --json document; nil
// when it has none.
func mixedField(t *testing.T, doc string) *mixedRootsJSON {
	t.Helper()
	var d struct {
		MixedSourceRoots *mixedRootsJSON `json:"mixed_source_roots"`
	}
	require.NoError(t, json.Unmarshal([]byte(doc), &d), "stdout is one JSON document:\n%s", doc)
	return d.MixedSourceRoots
}

// TestInfoJSON_WarnsOfMixedSourceRoots pins #1827's info --json item: `info`
// and `list --json` warn about a dataset whose files don't share one source
// root (#1713), and `info --json`, which didn't resolve the chain, said
// nothing. It now warns on stderr, and its stdout, the version's manifest as
// stored, ends with a mixed_source_roots field, as list --json's document
// has it. A chain that can't be resolved says so on stderr, and doesn't fail
// it, as before.
func TestInfoJSON_WarnsOfMixedSourceRoots(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "mixed-info-json-1827"
	m1, m2 := e.mixedChain(t, prefix, false)
	url := func(id string) string { return "s3://" + e.bucket + "/" + prefix + "/uploads/" + id }
	manifestOf := func(t *testing.T, stdout string) *manifest.Manifest {
		t.Helper()
		var m manifest.Manifest
		require.NoError(t, json.Unmarshal([]byte(stdout), &m), "stdout is the manifest alone:\n%s", stdout)
		return &m
	}

	t.Run("a chain of two roots", func(t *testing.T) {
		stdout, stderr, err := infoJSON(t, url(m2.UploadID))
		require.NoError(t, err, stderr)
		assert.Equal(t, m2.UploadID, manifestOf(t, stdout).UploadID)
		assert.Contains(t, stderr, "records 2 source roots", "info --json says what info says")
		assert.Contains(t, stderr, m1.SourcePath)
		assert.Contains(t, stderr, m2.SourcePath)
		assert.Equal(t, &mixedRootsJSON{Roots: []mixedRootJSON{
			{SourcePath: m2.SourcePath, UploadIDs: []string{m2.UploadID}},
			{SourcePath: m1.SourcePath, UploadIDs: []string{m1.UploadID}},
		}}, mixedField(t, stdout), "and its stdout has the field")
	})

	t.Run("one root", func(t *testing.T) {
		stdout, stderr, err := infoJSON(t, url(m1.UploadID))
		require.NoError(t, err, stderr)
		assert.Equal(t, m1.UploadID, manifestOf(t, stdout).UploadID)
		assert.NotContains(t, stderr, "source root", "v1 alone has one root")
		assert.Nil(t, mixedField(t, stdout))
	})

	t.Run("a compacted chain of two roots", func(t *testing.T) {
		const prefix = "mixed-info-json-1827-compacted"
		m1, m2 := e.mixedChain(t, prefix, false)
		compacted := manifest.MergeChain([]*manifest.Manifest{m2, m1})
		compacted.PreviousManifestID, compacted.SyncType = "", manifest.SyncTypeFull
		require.NoError(t, compacted.UploadToS3(ctx, e.s3, true))

		stdout, stderr, err := infoJSON(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+m2.UploadID)
		require.NoError(t, err, stderr)
		assert.Equal(t, m2.UploadID, manifestOf(t, stdout).UploadID)
		assert.Contains(t, stderr, "aren't under the source root", "info --json says what info says")
		f := mixedField(t, stdout)
		require.NotNil(t, f)
		require.NotNil(t, f.Outside)
		assert.Equal(t, m2.SourcePath, f.Outside.SourcePath)
		assert.Positive(t, f.Outside.Files)
	})

	t.Run("a chain that can't be resolved", func(t *testing.T) {
		const prefix = "mixed-info-json-1827-broken"
		m1, m2 := e.mixedChain(t, prefix, false)
		var gone []string
		for _, k := range e.keysUnder(t, prefix, m1.UploadID) {
			if isFinalManifestName(k[strings.LastIndex(k, "/")+1:]) {
				gone = append(gone, k)
			}
		}
		require.NotEmpty(t, gone)
		e.deleteKeys(t, gone...)

		stdout, stderr, err := infoJSON(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+m2.UploadID)
		require.NoError(t, err, "info --json prints the version's own manifest, as before:\n%s", stderr)
		assert.Equal(t, m2.UploadID, manifestOf(t, stdout).UploadID)
		assert.Contains(t, stderr, "isn't checked", "and says it couldn't check the roots")
		assert.Nil(t, mixedField(t, stdout))
		// #1863 review round 2: and so does the document, rather than leave
		// the field out as for one root.
		var d struct {
			Unknown *bool `json:"mixed_source_roots_unknown"`
		}
		require.NoError(t, json.Unmarshal([]byte(stdout), &d))
		require.NotNil(t, d.Unknown, "the document says the roots aren't known:\n%s", stdout)
		assert.True(t, *d.Unknown)
	})

	t.Run("one root says nothing of unknown roots", func(t *testing.T) {
		stdout, _, err := infoJSON(t, url(m1.UploadID))
		require.NoError(t, err)
		assert.NotContains(t, stdout, "mixed_source_roots_unknown")
	})

	// #1863 review round 2: a version that can't be read fails --json with
	// the text it had before it resolved the chain.
	t.Run("a version that can't be read", func(t *testing.T) {
		const missing = "20261207-0000000000000000"
		_, _, err := infoJSON(t, url(missing))
		require.Error(t, err)
		_, _, derr := readUploadManifest(ctx, e.s3, e.kms, e.bucket, prefix, missing, manifest.DownloadOptions{})
		require.Error(t, derr)
		// #2392: wrapped once; the not-found error already says it.
		assert.EqualError(t, err, manifestReadError(derr).Error())
		assert.Equal(t, 1, strings.Count(err.Error(), "failed to download manifest"), "%v", err)
	})
}

// TestListJSON_CarriesMixedSourceRoots pins #1827's field in `list --json`,
// which warned only on stderr: its document now says the roots as info
// --json's does, and leaves the field out for one root.
func TestListJSON_CarriesMixedSourceRoots(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "mixed-list-json-1827"
	m1, m2 := e.mixedChain(t, prefix, false)
	list := func(t *testing.T, id string) (string, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		c := NewListCmd()
		c.SetArgs([]string{"s3://" + e.bucket + "/" + prefix + "/uploads/" + id, "--json", "--region", testRegion})
		c.SetOut(&stdout)
		c.SetErr(&stderr)
		c.SilenceUsage = true
		require.NoError(t, c.Execute(), stderr.String())
		return stdout.String(), stderr.String()
	}

	stdout, stderr := list(t, m2.UploadID)
	assert.Contains(t, stderr, "records 2 source roots")
	assert.Equal(t, &mixedRootsJSON{Roots: []mixedRootJSON{
		{SourcePath: m2.SourcePath, UploadIDs: []string{m2.UploadID}},
		{SourcePath: m1.SourcePath, UploadIDs: []string{m1.UploadID}},
	}}, mixedField(t, stdout))

	stdout, _ = list(t, m1.UploadID)
	assert.Nil(t, mixedField(t, stdout), "one root: no field")
}

// TestUpload_OnAChainAlreadyOfTwoRoots pins #1827's second item. refuseMixedRoot
// (#1713) compared only --prev-manifest's root with the directory being
// uploaded, so `upload --incremental` of B on a version whose own chain
// already mixed two roots, or on one a prune compacted, exited 0, and readers
// then warned about the chain it extended and restore refused it. Both now
// exit 2 without --allow-mixed-roots, store nothing, and name the flag, which
// builds on the chain with the readers' warning. TestInfoJSON's mixedChain is
// the chain: v1 of A, then v2 of B on it.
func TestUpload_OnAChainAlreadyOfTwoRoots(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		chain func(t *testing.T, prefix string) (prev *manifest.Manifest, roots, ids []string)
		says  string
	}{
		{"a chain of two roots", func(t *testing.T, prefix string) (*manifest.Manifest, []string, []string) {
			m1, m2 := e.mixedChain(t, prefix, false)
			return m2, []string{m1.SourcePath, m2.SourcePath}, []string{m1.UploadID, m2.UploadID}
		}, "records 2 source roots"},
		{"a compacted chain of two roots", func(t *testing.T, prefix string) (*manifest.Manifest, []string, []string) {
			m1, m2 := e.mixedChain(t, prefix, false)
			compacted := manifest.MergeChain([]*manifest.Manifest{m2, m1})
			compacted.PreviousManifestID, compacted.SyncType = "", manifest.SyncTypeFull
			require.NoError(t, compacted.UploadToS3(ctx, e.s3, true))
			return compacted, []string{m2.SourcePath, m1.SourcePath}, []string{m1.UploadID, m2.UploadID}
		}, "aren't under the source root"},
	} {
		t.Run(c.name, func(t *testing.T) {
			prefix := fmt.Sprintf("mixed-chain-1827-%d", time.Now().UnixNano())
			prev, roots, ids := c.chain(t, prefix)
			// v3, of v2's root B: refuseMixedRoot finds one root.
			require.NoError(t, os.WriteFile(filepath.Join(prev.SourcePath, "y.txt"), []byte("cargoship-test 1827 y, v3\n"), 0o600))
			file := e.prevManifestFile(t, prefix, prev.UploadID)
			before := e.keys(t, prefix)

			out, err := e.upload(t, prev.SourcePath, prefix, "--incremental", "--prev-manifest", file)
			require.Error(t, err, "a version built on a chain that already mixes roots: %s", out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, prev.UploadID)
			for _, r := range roots {
				assert.ErrorContains(t, err, r)
			}
			assert.ErrorContains(t, err, "--allow-mixed-roots", "the refusal names the flag")
			assert.ElementsMatch(t, before, e.keys(t, prefix), "a refused upload stores nothing")

			out, err = e.upload(t, prev.SourcePath, prefix, "--incremental", "--prev-manifest", file, "--allow-mixed-roots")
			require.NoError(t, err, out)
			assert.Contains(t, out, c.says, "the upload warns as the readers do:\n%s", out)
			assert.Contains(t, out, "anyway (--allow-mixed-roots)")
			v3 := e.newUploadID(t, prefix, ids...)
			m3, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v3)
			require.NoError(t, err)
			assert.Equal(t, prev.UploadID, m3.PreviousManifestID)
		})
	}
}

// newInterruptedOnAnotherRoot stores version 1 of directory A under prefix,
// and interrupts an `upload --incremental` of directory B on it, recording
// allow as the --allow-mixed-roots the upload was run with (nil: a state
// saved before v0.52.0). u.parent and u.root are version 1.
func newInterruptedOnAnotherRoot(t *testing.T, e *uploadEmulator, prefix string, allow *bool) interruptedIncremental {
	t.Helper()
	ctx := context.Background()
	r, err := manifest.ResolveSourceRoot(interruptedSource(t))
	require.NoError(t, err)
	b := r.Resolved
	_, err = e.upload(t, copySource(t, b), prefix, "--direct-upload=false")
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	first, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	changed := rewriteVersion(t, b, "v2")
	id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, b, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, v1
		cfg.IncludeOnlyFiles = changed
		cfg.DatasetID, cfg.VersionOrdinal = first.DatasetID, 2
		cfg.AllowMixedRoots = allow
	})
	require.NotEqual(t, filepath.ToSlash(b), first.SourcePath, "version 1 is of another directory")
	return interruptedIncremental{src: b, prefix: prefix, root: v1, parent: v1, id: id}
}

// TestResumes_CheckTheSourceRoot pins #1827's first item. `upload
// --incremental` refuses a version of another directory than --prev-manifest's
// (#1713), but the resumes, which take the version from the state, didn't
// check the root, so an upload refused that way could be resumed into the
// chain readers warn about and restore refuses. Each resume now checks it,
// under the --allow-mixed-roots the upload was run with, which its state
// records: refused (exit 2, keeping the state) when it was run without it,
// and built with a warning when it was run with it, or when the state, saved
// before v0.52.0, records neither, since that upload couldn't have been run
// with a flag that didn't exist yet.
func TestResumes_CheckTheSourceRoot(t *testing.T) {
	yes, no := true, false
	for i, p := range resumePaths {
		t.Run(p.name, func(t *testing.T) {
			t.Run("run without --allow-mixed-roots", func(t *testing.T) {
				e := newUploadEmulator(t)
				u := newInterruptedOnAnotherRoot(t, e, fmt.Sprintf("resume-root-1827-no-%d", i), &no)
				before := e.keys(t, u.prefix+"/uploads/"+u.id)

				out, err := p.resume(t, e, u)
				require.Error(t, err, "a version of B on a version of A: %s", out)
				assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
				assert.ErrorContains(t, err, u.parent)
				assert.ErrorContains(t, err, "--allow-mixed-roots")
				assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
				assert.ElementsMatch(t, before, e.keys(t, u.prefix+"/uploads/"+u.id), "nothing is uploaded or deleted")
				_, serr := resume.LoadState(u.id)
				assert.NoError(t, serr, "a refusal before anything is written keeps the local state")
			})
			for _, c := range []struct {
				name  string
				allow *bool
				why   string
			}{
				{"run with --allow-mixed-roots", &yes, "⚠️  --allow-mixed-roots: this upload"},
				{"a state saved before v0.52.0", nil, "doesn't record whether it was run with --allow-mixed-roots"},
			} {
				t.Run(c.name, func(t *testing.T) {
					e := newUploadEmulator(t)
					u := newInterruptedOnAnotherRoot(t, e, fmt.Sprintf("resume-root-1827-%t-%d", c.allow != nil, i), c.allow)
					out, err := p.resume(t, e, u)
					require.NoError(t, err, out)
					assert.Contains(t, out, "two source roots", "the resume warns:\n%s", out)
					assert.Contains(t, out, c.why)
					assert.Contains(t, versionsUnder(t, e, u.prefix), u.id, "the version is recorded")
				})
			}
		})
	}
}

// TestUploadResume_TakesAllowMixedRoots pins that `upload --resume`, which
// takes --allow-mixed-roots with --incremental, builds on another root with
// it, though the upload it resumes was run without it (#1827).
func TestUploadResume_TakesAllowMixedRoots(t *testing.T) {
	e := newUploadEmulator(t)
	no := false
	u := newInterruptedOnAnotherRoot(t, e, "resume-root-1827-flag", &no)
	out, err := e.upload(t, u.src, u.prefix, "--resume", "--incremental",
		"--prev-manifest", e.prevManifestFile(t, u.prefix, u.parent), "--allow-mixed-roots")
	require.NoError(t, err, out)
	assert.Contains(t, out, "⚠️  --allow-mixed-roots: this upload")
	assert.Contains(t, versionsUnder(t, e, u.prefix), u.id, "the version is recorded")
}

// newInterruptedOnAChainOfTwoRoots stores version 1 of directory A under
// prefix and version 2 of directory B on it, a chain of two source roots,
// and interrupts an `upload --incremental` of B on version 2 numbered 3,
// recording allow as the --allow-mixed-roots it was run with (nil: none, as
// a state saved before v0.52.0 records). Version 2 is of B, so the root check
// (refuseMixedRoot) finds one root, and only the chain's (refuseMixedChain)
// finds two. u.parent is version 2, and u.root version 1.
func newInterruptedOnAChainOfTwoRoots(t *testing.T, e *uploadEmulator, prefix string, allow *bool) interruptedIncremental {
	t.Helper()
	ctx := context.Background()
	r, err := manifest.ResolveSourceRoot(interruptedSource(t))
	require.NoError(t, err)
	b := r.Resolved
	_, err = e.upload(t, copySource(t, b), prefix, "--direct-upload=false")
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	first, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	rewriteVersion(t, b, "v2")
	out, err := e.upload(t, b, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1),
		"--allow-mixed-roots", "--direct-upload=false")
	require.NoError(t, err, out)
	v2 := e.newUploadID(t, prefix, v1)
	changed := rewriteVersion(t, b, "v3")
	id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, b, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, v2
		cfg.IncludeOnlyFiles = changed
		cfg.DatasetID, cfg.VersionOrdinal = first.DatasetID, 3
		cfg.AllowMixedRoots = allow
	})
	return interruptedIncremental{src: b, prefix: prefix, root: v1, parent: v2, id: id}
}

// TestResumes_CheckTheChainsSourceRoots pins #1863 review round 2's N2: no
// test reached the chain's check in the resumes' (refuseMixedChain in
// judgeResumedVersion), so dropping it passed. Each resume of an upload of B
// on version 2 of a chain of A then B now warns, for a state that records no
// --allow-mixed-roots, and exits 2, keeping the state, for one run without
// it. The root check alone finds one root: version 2 is of B too.
func TestResumes_CheckTheChainsSourceRoots(t *testing.T) {
	no := false
	for i, p := range resumePaths {
		t.Run(p.name, func(t *testing.T) {
			t.Run("a state saved before v0.52.0", func(t *testing.T) {
				e := newUploadEmulator(t)
				u := newInterruptedOnAChainOfTwoRoots(t, e, fmt.Sprintf("resume-chain-1863-nil-%d", i), nil)
				out, err := p.resume(t, e, u)
				require.NoError(t, err, out)
				assert.Contains(t, out, "records 2 source roots", "the resume warns as the readers do:\n%s", out)
				assert.Contains(t, out, "built on it anyway (this upload's resume state, saved before v0.52.0")
				assert.Contains(t, versionsUnder(t, e, u.prefix), u.id, "the version is recorded")
			})
			t.Run("run without --allow-mixed-roots", func(t *testing.T) {
				e := newUploadEmulator(t)
				u := newInterruptedOnAChainOfTwoRoots(t, e, fmt.Sprintf("resume-chain-1863-no-%d", i), &no)
				before := e.keys(t, u.prefix+"/uploads/"+u.id)
				out, err := p.resume(t, e, u)
				require.Error(t, err, "a version on a chain that already has two roots: %s", out)
				assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
				assert.ErrorContains(t, err, u.parent)
				assert.ErrorContains(t, err, "records 2 source roots")
				assert.ErrorContains(t, err, "--allow-mixed-roots")
				assert.NotContains(t, versionsUnder(t, e, u.prefix), u.id, "no version is recorded")
				assert.ElementsMatch(t, before, e.keys(t, u.prefix+"/uploads/"+u.id), "nothing is uploaded or deleted")
				_, serr := resume.LoadState(u.id)
				assert.NoError(t, serr, "a refusal before anything is written keeps the local state")
			})
		})
	}
}

// TestJudgeIncrementalParent_ChecksTheRootsOfThePartItRead pins #1863 review
// round 2's N3. For a role that can't read the oldest version of a chain,
// guardedChain judged the versions after it, as its note says, and then
// returned no chain, so the source-root check looked at --prev-manifest
// alone: B on a chain of A, after a version it couldn't read, wasn't refused.
// It now returns the part it read, and the check refuses it.
func TestJudgeIncrementalParent_ChecksTheRootsOfThePartItRead(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "mixed-chain-1863-unread"
	a := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1863 a\n", "b.txt": "cargoship-test 1863 b\n"})
	ids := e.incrementalChainOf(t, a, prefix, 2) // v0 and v1, of A
	b := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1863 a, of B\n", "b.txt": "cargoship-test 1863 b\n"})
	out, err := e.upload(t, b, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, ids[1]),
		"--allow-mixed-roots")
	require.NoError(t, err, out)
	v2 := e.newUploadID(t, prefix, ids...)
	prev, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v2)
	require.NoError(t, err)
	oldest := manifest.UploadsPrefix(prefix) + ids[0] + "/"
	role := fleetRoleS3(e.s3, prefix, func(key string) bool { return !strings.HasPrefix(key, oldest) })

	var notes bytes.Buffer
	chain, err := judgeIncrementalParent(ctx, syncManifestStore{s3: role, kms: e.kms, bucket: e.bucket, prefix: prefix,
		parent: parentCheck{notes: &notes}}, prev, incrementalWay{})
	require.NoError(t, err, notes.String())
	assert.Contains(t, notes.String(), ids[0], "the version it can't read is named")
	assert.Contains(t, notes.String(), "the 2 after it are")
	require.Len(t, chain, 2, "the part it read, v2 and v1: %v", notes.String())
	assert.Equal(t, v2, chain[0].UploadID)
	assert.Equal(t, ids[1], chain[1].UploadID)

	var w bytes.Buffer
	err = refuseMixedChain(&w, prev, chain, mixedRootsRuleOf(false), incrementalWay{})
	require.Error(t, err, "v1 of A and v2 of B already have two roots")
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "records 2 source roots")
	assert.ErrorContains(t, err, ids[1])
}
