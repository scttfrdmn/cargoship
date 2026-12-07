//go:build integration

package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// incrementalJSON1818 runs `upload --incremental --prev-manifest` of src on
// version prevID under prefix, with --json, and returns the result it printed
// on stdout and what it said on stderr.
func (e *uploadEmulator) incrementalJSON1818(t *testing.T, src, prefix, prevID string) (uploadResult, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	c := NewUploadCmd()
	c.SetArgs([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet", "--ignore-budget",
		"--json", "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, prevID)})
	c.SetOut(&stdout)
	c.SetErr(&stderr)
	c.SilenceUsage, c.SilenceErrors = true, true
	err := c.Execute()
	var res uploadResult
	if err == nil {
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &res), "stdout: %s", stdout.String())
	}
	return res, stderr.String(), err
}

// ownObjectOf1818 returns the key of the data object upload id stores of
// name under prefix, as its own object.
func (e *uploadEmulator) ownObjectOf1818(t *testing.T, prefix, id, name string) string {
	t.Helper()
	var keys []string
	for _, k := range e.keys(t, prefix+"/uploads/"+id) {
		if strings.HasSuffix(k, "/"+name) {
			keys = append(keys, k)
		}
	}
	require.Len(t, keys, 1, "upload %s stores %s as its own object", id, name)
	return keys[0]
}

// listDeniedProxy is a proxy in front of the emulator that answers every
// ListObjectsV2 with 403 AccessDenied, as a role that may read and write but
// not list (a fleet writer's, #1024) is answered.
func listDeniedProxy(t *testing.T) string {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
				`<Message>cargoship-test 1818: no listing</Message></Error>`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestUpload_ANoChangeIncrementalChecksItsVersionsObjects pins #1818 review
// round 4's I1 for regular files. #1746's check that the version an
// incremental builds on still holds its data objects ran only once the scan
// found changes. So with an unchanged file's object gone, as an interrupted
// `cargoship delete` leaves it, a run with nothing changed said "No changes"
// and exited 0, every run, on a version no restore can read in full. The
// check runs before that exit now, and refuses as it does for a run with
// changes; with every object stored, the run still has nothing to upload.
func TestUpload_ANoChangeIncrementalChecksItsVersionsObjects(t *testing.T) {
	e := newUploadEmulator(t)
	v1Of := func(t *testing.T, prefix string) (src, v1 string) {
		t.Helper()
		src = writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1818 r4 a\n", "b.txt": "cargoship-test 1818 r4 b\n"})
		_, err := e.upload(t, src, prefix)
		require.NoError(t, err)
		return src, e.newUploadID(t, prefix)
	}

	t.Run("every object stored", func(t *testing.T) {
		const prefix = "no-change-data-1818-stored"
		src, v1 := v1Of(t, prefix)
		res, stderr, err := e.incrementalJSON1818(t, src, prefix, v1)
		require.NoError(t, err, "stderr: %s", stderr)
		assert.True(t, res.Unchanged, "nothing changed since v1")
		assert.Equal(t, v1, res.PreviousUploadID)
		assert.NotContains(t, stderr, "data objects")
		assert.Equal(t, []string{v1}, versionsUnder(t, e, prefix), "no version is written")
	})

	t.Run("an unchanged file's object gone", func(t *testing.T) {
		const prefix = "no-change-data-1818-lost"
		src, v1 := v1Of(t, prefix)
		bKey := e.ownObjectOf1818(t, prefix, v1, "b.txt")
		e.deleteKeys(t, bKey)

		_, stderr, err := e.incrementalJSON1818(t, src, prefix, v1)
		require.Error(t, err, "a version that doesn't hold its data objects must be refused. stderr: %s", stderr)
		assert.Equal(t, ExitError, ExitCode(err))
		assert.Contains(t, err.Error(), "upload "+v1+", the version this upload builds on (--prev-manifest), is missing 1 "+
			"of the 2 data objects its manifest names under its own uploads/"+v1+"/ ("+bKey+" among them)")
		assert.NotContains(t, err.Error(), "no longer regular files", "b.txt is a regular file, which can be uploaded again")
		assert.Equal(t, []string{v1}, versionsUnder(t, e, prefix), "no version is written")
	})

	// A role that can't list the destination skips the check, as a run with
	// changes does, and is told the check doesn't run.
	t.Run("a role that can't list", func(t *testing.T) {
		const prefix = "no-change-data-1818-unlisted"
		src, v1 := v1Of(t, prefix)
		e.deleteKeys(t, e.ownObjectOf1818(t, prefix, v1, "b.txt"))
		t.Setenv("AWS_ENDPOINT_URL", listDeniedProxy(t))
		// The upload of v1 cached a client of the emulator for the bucket.
		cargoconfig.ClearGlobalCache()
		t.Cleanup(cargoconfig.ClearGlobalCache)
		res, stderr, err := e.incrementalJSON1818(t, src, prefix, v1)
		require.NoError(t, err, "stderr: %s", stderr)
		assert.True(t, res.Unchanged)
		assert.Contains(t, stderr, "the version this upload builds on (upload "+v1+", --prev-manifest) can't be listed (")
		assert.Contains(t, stderr, "so it isn't checked for data objects a `cargoship delete` removed")
		assert.NotContains(t, stderr, "before this version is recorded", "a run with no changes records no version")
	})
}
