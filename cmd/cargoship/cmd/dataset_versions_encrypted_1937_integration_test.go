//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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

// proxyEndpoint points the CLI at a proxy in front of the emulator, which
// answers a request itself when answer does, and passes it on otherwise.
func proxyEndpoint(t *testing.T, answer func(w http.ResponseWriter, r *http.Request) bool) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !answer(w, r) {
			proxy.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// kmsFailingEndpoint answers each KMS Decrypt with the error typ, at status:
// AccessDeniedException is what a caller without kms:Decrypt on the key
// gets for an encrypted manifest's data key.
func kmsFailingEndpoint(t *testing.T, typ string, status int) {
	t.Helper()
	proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("X-Amz-Target") != "TrentService.Decrypt" {
			return false
		}
		_, _ = io.Copy(io.Discard, r.Body)
		msg := typ + " (cargoship-test 1937)"
		if typ == "AccessDeniedException" {
			msg = "User is not authorized to perform: kms:Decrypt (cargoship-test 1937)"
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"__type":"` + typ + `","message":"` + msg + `"}`))
		return true
	})
}

// s3DenyingEndpoint answers the GET of the encrypted manifest object of each
// of encrypted, the upload IDs, with the AccessDenied S3 gives a caller
// without kms:Decrypt on the key of an object stored SSE-KMS (--kms-key-id).
// S3 answers 404 for one that doesn't exist, as it does a caller with
// s3:ListBucket.
func s3DenyingEndpoint(t *testing.T, encrypted ...string) {
	t.Helper()
	proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || !slices.ContainsFunc(encrypted, func(id string) bool {
			return strings.HasSuffix(r.URL.Path, "/uploads/"+id+"/"+manifest.EncryptedManifestFileNameGZ)
		}) {
			return false
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
			`<Message>User is not authorized to perform: kms:Decrypt (cargoship-test 1937)</Message></Error>`))
		return true
	})
}

// versionRows1937 returns each row of a `dataset versions` table that names
// one of ids, by the ID it names. The heading, which names the dataset, is
// not a row.
func versionRows1937(table string, ids ...string) map[string]string {
	rows := make(map[string]string)
	for _, line := range strings.Split(table, "\n") {
		if strings.HasPrefix(line, "Dataset ") {
			continue
		}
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
		name string
		deny func(t *testing.T)
	}{
		{"KMS denies the data key", func(t *testing.T) { kmsFailingEndpoint(t, "AccessDeniedException", 400) }},
		{"S3 denies the SSE-KMS object", func(t *testing.T) { s3DenyingEndpoint(t, v1, v2) }},
	} {
		t.Run("a caller without kms:Decrypt: "+deny.name, func(t *testing.T) {
			deny.deny(t)
			withoutDecrypt1937(t, versions, v1, v2, v3, v4)
		})
	}

	// #1937 review: only a denial is a missing permission. Any other
	// failure to read an encrypted manifest is #1428's, named with its
	// error, and the version isn't listed as if it were one.
	for _, tc := range []struct {
		typ    string
		status int
	}{
		{"ThrottlingException", 400},
		{"KMSInternalException", 500},
	} {
		t.Run("KMS answers "+tc.typ, func(t *testing.T) {
			kmsFailingEndpoint(t, tc.typ, tc.status)
			stdout, stderr := versions(t)
			notListedAsUnreadable1937(t, stdout, stderr, v1, tc.typ)
		})
	}

	// Last, as it overwrites v1's manifest: v2's in its place, which the
	// identity binding (CSH-SEC-004) refuses to decrypt as v1's. That is a
	// substitution, not a missing permission.
	t.Run("another upload's encrypted manifest at its key", func(t *testing.T) {
		ctx := context.Background()
		key := func(id string) string { return prefix + "/uploads/" + id + "/" + manifest.EncryptedManifestFileNameGZ }
		obj, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key(v2))})
		require.NoError(t, err)
		body, err := io.ReadAll(obj.Body)
		_ = obj.Body.Close()
		require.NoError(t, err)
		_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key(v1)),
			Body: bytes.NewReader(body), ContentEncoding: obj.ContentEncoding})
		require.NoError(t, err)
		stdout, stderr := versions(t)
		notListedAsUnreadable1937(t, stdout, stderr, v1, "encrypted manifest s3://"+e.bucket+"/"+key(v1)+
			" exists but could not be read")
		assert.Contains(t, stderr, "InvalidCiphertextException: EncryptionContext is", "the binding's refusal")
	})
}

// notListedAsUnreadable1937 checks that `dataset versions` didn't list v1 as
// an encrypted manifest it can't decrypt, and named it in #1428's warning,
// with its error, which says why.
func notListedAsUnreadable1937(t *testing.T, stdout, stderr, v1, why string) {
	t.Helper()
	assert.NotContains(t, stdout, "unreadable", "listed as if it were a missing permission")
	assert.NotContains(t, versionRows1937(stdout, v1), v1, "not listed: %s", stdout)
	// The warning names them in S3's list order, by upload ID.
	assert.Contains(t, stderr, "could not be read, so any of them could be a version missing below: ")
	assert.Contains(t, stderr, v1+" (encrypted manifest s3://", "named, as on main")
	assert.Contains(t, stderr, why, "with its error")
}

// withoutDecrypt1937 is TestDatasetVersions_MarksEncryptedManifests for a
// caller without kms:Decrypt. v1 and v2 have encrypted manifests, v3 and v4
// plaintext ones.
func withoutDecrypt1937(t *testing.T, versions func(*testing.T, ...string) (string, string), v1, v2, v3, v4 string) {
	t.Helper()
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
	// #1937 review: what it couldn't read of a version it lists is said, on
	// its own line, with its own error.
	assert.Regexp(t, regexp.QuoteMeta("version "+v1+" is listed as encrypted, unreadable: ")+"[^\n]*"+
		regexp.QuoteMeta("/uploads/"+v1+"/")+"[^\n]*"+regexp.QuoteMeta("kms:Decrypt (cargoship-test 1937)"), stderr)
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
