//go:build integration

package cmd

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// uploadIDs1937 returns the IDs of the uploads under prefix that have a final
// manifest, encrypted or not.
func uploadIDs1937(t *testing.T, e *uploadEmulator, prefix string) []string {
	t.Helper()
	var ids []string
	for _, k := range e.keys(t, prefix) {
		rest, ok := strings.CutPrefix(k, prefix+"/uploads/")
		if !ok {
			continue
		}
		id, name, _ := strings.Cut(rest, "/")
		switch name {
		case manifest.ManifestFileNameGZ, manifest.ManifestFileName,
			manifest.EncryptedManifestFileNameGZ, manifest.EncryptedManifestFileName:
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// kmsDecryptDenyingEndpoint points the CLI at a proxy in front of the
// emulator that answers as AWS does a caller without kms:Decrypt on the key.
// With s3Get, S3 denies the GET of the encrypted manifest object of each of
// encrypted, the upload IDs, as it does one stored SSE-KMS (--kms-key-id),
// and answers 404 for one that doesn't exist; otherwise KMS denies the
// Decrypt of its data key.
func kmsDecryptDenyingEndpoint(t *testing.T, s3Get bool, encrypted ...string) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		object := func() bool {
			for _, id := range encrypted {
				if strings.HasSuffix(r.URL.Path, "/uploads/"+id+"/"+manifest.EncryptedManifestFileNameGZ) {
					return true
				}
			}
			return false
		}
		switch {
		case s3Get && r.Method == http.MethodGet && object():
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
				`<Message>User is not authorized to perform: kms:Decrypt (cargoship-test 1937)</Message></Error>`))
		case !s3Get && r.Header.Get("X-Amz-Target") == "TrentService.Decrypt":
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"__type":"AccessDeniedException","message":"User is not authorized to perform: ` +
				`kms:Decrypt (cargoship-test 1937)"}`))
		default:
			proxy.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// versionRows1937 returns each line of a `dataset versions` table that names
// one of ids, by the ID it names.
func versionRows1937(table string, ids ...string) map[string]string {
	rows := make(map[string]string)
	for _, line := range strings.Split(table, "\n") {
		for _, id := range ids {
			if strings.Contains(line, " "+id+" ") {
				rows[id] = strings.TrimRight(line, " ")
			}
		}
	}
	return rows
}

// versionsJSON1937 decodes `dataset versions --json` by upload ID.
func versionsJSON1937(t *testing.T, out string) map[string]map[string]any {
	t.Helper()
	var list []map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &list), out)
	byID := make(map[string]map[string]any, len(list))
	for _, v := range list {
		id, _ := v["upload_id"].(string)
		byID[id] = v
	}
	return byID
}

// TestDatasetVersions_MarksEncryptedManifests pins #1937. No listing showed
// which versions of a dataset have an encrypted manifest, which `dataset
// prune` refuses a dataset for, so its refusal and #1927's notice couldn't
// point to a full list.
//
//   - dataset versions has a MANIFEST column, and its --json the
//     manifest_encrypted and readable fields.
//   - A caller without kms:Decrypt still lists, and marks, the version whose
//     encrypted manifest is provably the dataset's: its first, whose upload ID
//     is the dataset ID. The manifest of any other names its dataset only
//     inside, so the warning on stderr names each of them, marked, and says
//     that it can't tell their dataset.
//   - prune's refusal gives the count of the encrypted versions and names
//     the command.
func TestDatasetVersions_MarksEncryptedManifests(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "dsenc1937"
	dest := "s3://" + e.bucket + "/" + prefix
	encrypt := []string{"--kms-key-id", e.newKey(t), "--encrypt-manifest"}

	// v1 and v2 encrypted, then a plaintext full version (sync --force),
	// which continues the dataset (#1454), and a plaintext incremental on it.
	src := pruneTree1888(t)
	var ids []string
	next := func(t *testing.T, args ...string) string {
		t.Helper()
		require.NoError(t, e.sync(t, src, prefix, args...))
		now := uploadIDs1937(t, e, prefix)
		require.Len(t, now, len(ids)+1, "the sync writes a version")
		for _, id := range now {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
				return id
			}
		}
		return ""
	}
	v1 := next(t, encrypt...)
	change1888(t, src)
	v2 := next(t, encrypt...)
	v3 := next(t, "--force")
	p := filepath.Join(src, "b.txt")
	require.NoError(t, os.WriteFile(p, []byte("cargoship-test 1937 b, changed\n"), 0o600))
	later := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(p, later, later))
	v4 := next(t)

	versions := func(t *testing.T, args ...string) (stdout, stderr string) {
		t.Helper()
		stdout, stderr, err := runStreams1854(t, NewDatasetCmd(), append([]string{"versions", dest,
			"--dataset-id", v1, "--region", testRegion}, args...)...)
		require.NoError(t, err, stdout+stderr)
		return stdout, stderr
	}

	t.Run("a caller with kms:Decrypt", func(t *testing.T) {
		stdout, stderr := versions(t)
		assert.Contains(t, stdout, "MANIFEST")
		rows := versionRows1937(stdout, v1, v2, v3, v4)
		require.Len(t, rows, 4, stdout)
		for id, want := range map[string]string{v1: "encrypted", v2: "encrypted", v3: "plain", v4: "plain"} {
			assert.True(t, strings.HasSuffix(rows[id], "  "+want), "%s is %s: %q", id, want, rows[id])
		}
		assert.NotContains(t, stderr, "WARNING")

		out, _ := versions(t, "--json")
		byID := versionsJSON1937(t, out)
		require.Len(t, byID, 4, out)
		for id, enc := range map[string]bool{v1: true, v2: true, v3: false, v4: false} {
			assert.Equal(t, enc, byID[id]["manifest_encrypted"], "%s manifest_encrypted", id)
			assert.Equal(t, true, byID[id]["readable"], "%s readable", id)
		}

		// Optional item 3: the refusal counts them and names the command.
		pout, perr, err := runStreams1854(t, NewDatasetCmd(), "prune", dest, "--dataset-id", v1, "--keep-last", "1",
			"--region", testRegion, "--dry-run")
		require.Error(t, err, pout+perr)
		assert.Contains(t, err.Error(), "2 version(s) of dataset "+v1+" have an encrypted manifest")
		assert.Contains(t, err.Error(), "`cargoship dataset versions "+dest+" --dataset-id "+v1+"` marks them")
	})

	for _, deny := range []struct {
		name  string
		s3Get bool
	}{
		{"KMS denies the data key", false},
		{"S3 denies the SSE-KMS object", true},
	} {
		t.Run("a caller without kms:Decrypt: "+deny.name, func(t *testing.T) {
			withoutDecrypt1937(t, versions, deny.s3Get, v1, v2, v3, v4)
		})
	}
}

// withoutDecrypt1937 is TestDatasetVersions_MarksEncryptedManifests for a
// caller without kms:Decrypt, as s3Get says it is denied
// (kmsDecryptDenyingEndpoint). v1 and v2 have encrypted manifests, v3 and v4
// plaintext ones.
func withoutDecrypt1937(t *testing.T, versions func(*testing.T, ...string) (string, string), s3Get bool,
	v1, v2, v3, v4 string) {
	t.Helper()
	kmsDecryptDenyingEndpoint(t, s3Get, v1, v2)
	stdout, stderr := versions(t)
	rows := versionRows1937(stdout, v1, v2, v3, v4)
	assert.True(t, strings.HasSuffix(rows[v1], "  encrypted, unreadable"), "the dataset's first version is listed, "+
		"and marked: %q\n%s", rows[v1], stdout)
	assert.True(t, strings.HasSuffix(rows[v3], "  plain"), "%q", rows[v3])
	assert.True(t, strings.HasSuffix(rows[v4], "  plain"), "%q", rows[v4])
	assert.NotContains(t, stdout, v2, "its dataset can't be told")
	assert.Contains(t, stdout, "3 version(s)")

	assert.Contains(t, stderr, "upload "+v2+" (encrypted manifest)", "named on stderr, and marked")
	assert.Contains(t, stderr, "without kms:Decrypt on its key this command can't tell which dataset an encrypted "+
		"manifest belongs to")
	assert.NotContains(t, stderr, "upload "+v1+" (", "listed, so not in the warning")
	assert.NotContains(t, stderr, "could not be read, so", "no other manifest is unreadable")

	out, _ := versions(t, "--json")
	byID := versionsJSON1937(t, out)
	require.Len(t, byID, 3, out)
	assert.Equal(t, true, byID[v1]["manifest_encrypted"])
	assert.Equal(t, false, byID[v1]["readable"], "its files and size aren't known")
	for _, id := range []string{v3, v4} {
		assert.Equal(t, false, byID[id]["manifest_encrypted"], id)
		assert.Equal(t, true, byID[id]["readable"], id)
	}
}
