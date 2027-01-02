package cmd

import (
	"bytes"
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// getsDenied is f with every GET denied (AccessDenied), as a role without
// s3:GetObject on the manifests is.
type getsDenied struct{ *fakeBuckets }

func (d getsDenied) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	d.got = append(d.got, aws.ToString(in.Key))
	return nil, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
}

// typedUploadV is a direct upload V under x//y since #2052: its manifest and
// its one file, t.txt, 5 bytes, under x//y/uploads/V/, and nothing under the
// prefix as path.Join cleaned it, x/y.
func typedUploadV() (*manifest.Manifest, *fakeBuckets) {
	const t = "x//y/uploads/V/files/t.txt"
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x//y", SourcePath: "/src",
		Files: []manifest.FileEntry{{Path: "/src/t.txt", S3Key: t, Size: 5}}}
	f := &fakeBuckets{pageSize: 1000}
	f.put("b", t, 5, s3types.ObjectStorageClassStandard, cleanedAt)
	return m, f
}

// typedV is typedUploadV as a listing counts it.
var typedV = cost.ListedUpload{Manifest: true, Newest: cleanedAt,
	Data: map[string]cost.ListedClass{"STANDARD": {Bytes: 5, Objects: 1, Oldest: cleanedAt, Newest: cleanedAt}}}

// TestListReconcileLocation_ListsTheCleanedRootBeforeTheManifest pins #2123.
// Under a prefix path.Join changes, reconcile read each direct upload's
// manifest, to count the files a direct upload before #2052 stored under the
// prefix cleaned, and an upload it couldn't read had none of its data
// counted (manifest_only), though one stored since #2052 has every file under
// the prefix as typed, where the listing counts it. It lists the upload's
// root under the prefix cleaned first now, and reads no manifest when that
// holds nothing: the upload is counted as under any other prefix, whatever
// its manifest is.
func TestListReconcileLocation_ListsTheCleanedRootBeforeTheManifest(t *testing.T) {
	for _, tc := range []struct {
		name string
		// get is how the manifest's GET is answered: "" serves it; "denied"
		// denies it; "missing" answers NoSuchKey; "garbled" serves bytes that
		// don't decode; "another" serves one that records upload A.
		get string
		// records is a file's path under /src the manifest records too, 50
		// B, at key, which isn't stored.
		records, key string
	}{
		{name: "a manifest it can read"},
		{name: "a manifest S3 denies the read of", get: "denied"},
		{name: "a manifest S3 doesn't serve", get: "missing"},
		{name: "a manifest that doesn't decode", get: "garbled"},
		{name: "a manifest that records another upload", get: "another"},
		{name: "a key shaped like a chunk there, not stored", records: "shard-0/chunk-0.tar.zst", key: "x/y/uploads/V/shard-0/chunk-0.tar.zst"},
		{name: "a key in neither root, not stored", records: "elsewhere/c.txt", key: "x//y/elsewhere/c.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, f := typedUploadV()
			if tc.records != "" {
				m.Files = append(m.Files, manifest.FileEntry{Path: "/src/" + tc.records, S3Key: tc.key, Size: 50})
			}
			const key = "x//y/uploads/V/manifest.json.gz"
			var c reconcileClient = f
			switch tc.get {
			case "missing":
				f.put("b", key, 9, s3types.ObjectStorageClassStandard, cleanedAt)
			case "garbled":
				storeBody2095(f, key, []byte("{not a manifest"))
			case "another":
				m.UploadID = "A"
				storeManifest2095(t, f, key, m)
			default:
				storeManifest2095(t, f, key, m)
				if tc.get == "denied" {
					c = getsDenied{f}
				}
			}

			var warned bytes.Buffer
			got, missing, err := listReconcileLocation(context.Background(), c, "b", "x//y", &warned)
			require.NoError(t, err)
			assert.False(t, missing)
			assert.Empty(t, warned.String(), "nothing to warn of")
			assert.Equal(t, map[string]cost.ListedUpload{"V": typedV}, withoutSmall(t, got), "counted from its root under the prefix as typed")
			assert.Empty(t, f.got, "no manifest is read")
			assert.Contains(t, f.listed, "b/x/y/uploads/V/", "its root under the prefix cleaned is listed")
		})
	}
}

// deniedXY is the warning of an upload V at x//y held because S3 denied
// listing its root under the prefix cleaned (#2656, maintainer decision D1).
const deniedXY = `warning: S3 denied listing the upload's root under the prefix cleaned, "s3://b/x/y/uploads/V/" ` +
	`(list "s3://b/x/y/uploads/V/": api error AccessDenied: Access Denied; allow s3:ListBucket on bucket "b" for the ` +
	`prefix "x/y/uploads/" to measure it)` + refusedV

// TestListReconcileLocation_ADeniedListingOfTheCleanedRootHoldsTheUpload
// pins #2656 (maintainer decision D1) over #2123 and #2149. Where S3 denies
// listing an upload's root under the prefix cleaned, reconcile read its
// manifest, and counted an upload it records no file there of, nor a file a
// resume may have kept a copy of there. But anyone who may PutObject under
// the prefix can store a manifest again that records none, over a direct
// upload's files there, which --apply then booked deleted while they stay
// billed. The upload is held now whatever its manifest records, and the
// manifest isn't read: the warning names the root and the grant.
func TestListReconcileLocation_ADeniedListingOfTheCleanedRootHoldsTheUpload(t *testing.T) {
	held := cost.ListedUpload{Manifest: true, Newest: cleanedAt, Unmeasured: unmeasuredXY}
	for _, tc := range []struct {
		name   string
		unread bool // the manifest has no body: a GET of it answers NoSuchKey
		// outside is the upload's file at x//y/uploads/V/t.txt, outside its
		// files/ root, as no release stores one.
		outside bool
	}{
		{name: "a manifest that records no file a copy can be of, which no release writes", outside: true},
		{name: "a manifest that records a file a copy there can be of"},
		{name: "a manifest S3 doesn't serve", unread: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, f := typedUploadV()
			want := held
			if tc.outside {
				const outside = "x//y/uploads/V/t.txt"
				f = &fakeBuckets{pageSize: 1000}
				f.put("b", outside, 5, s3types.ObjectStorageClassStandard, cleanedAt)
				m.Files[0].S3Key = outside
			}
			f.deniedPrefixes = map[string]bool{"b/x/y/uploads/V/": true}
			const key = "x//y/uploads/V/manifest.json.gz"
			if tc.unread {
				f.put("b", key, 9, s3types.ObjectStorageClassStandard, cleanedAt)
			} else {
				storeManifest2095(t, f, key, m)
			}

			var warned bytes.Buffer
			got, _, err := listReconcileLocation(context.Background(), f, "b", "x//y", &warned)
			require.NoError(t, err)
			assert.Equal(t, deniedXY, warned.String())
			assert.Equal(t, map[string]cost.ListedUpload{"V": want}, withoutSmall(t, got))
			assert.Empty(t, f.got, "the manifest isn't read: no manifest shows what the listing would")
		})
	}
}
