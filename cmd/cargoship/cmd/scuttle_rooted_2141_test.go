package cmd

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRefuseRootedSweep_TheRootedRoot pins #2141 (c) at function level, on a
// stub lister. A v0.44.0–v0.51.1 resume of a state a release before v0.44.0
// saved for s3://b//p stored the data under /p/uploads/<id>/ and the
// manifest, which records "/p", under p/uploads/<id>/. A scuttle of p
// deleted the manifest, left the data billed with nothing naming it, closed
// the entry whole, and exited 0: refuseRootedSweep looked only at the root
// path.Join cleaned a prefix to, which a plain p has none of. It lists the
// upload's rooted roots now, /p/uploads/<id>/ and /p//uploads/<id>/ (and
// /x//y/uploads/<id>/ for x//y), and refuses while one holds objects or
// can't be listed, naming the root and the objects. A manifest that records
// p leaves what is there another upload's, as for the cleaned root.
func TestRefuseRootedSweep_TheRootedRoot(t *testing.T) {
	manifestNaming := func(prefix, chunkKey string) []byte {
		t.Helper()
		m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: prefix, SourcePath: "/src",
			TotalChunks: 1, Chunks: []manifest.ChunkEntry{{S3Key: chunkKey, CompressedSize: 1}}}
		data, err := m.ToJSON()
		require.NoError(t, err)
		return data
	}
	manifestOf := func(prefix string) []byte {
		t.Helper()
		return manifestNaming(prefix, "uploads/V/shard-0/chunk-0.tar.zst")
	}
	const (
		chunk   = "/p/uploads/V/shard-0/chunk-0.tar.zst"
		sealed  = "p/uploads/V/manifest.encrypted.json.gz"
		partial = "p/uploads/V/manifest.partial.json.gz"
		sealedP = "p/uploads/V/manifest.partial.encrypted.json.gz"
		// bothGrants is the refusal's way out under a role whose
		// s3:ListBucket is limited to p/*, of a manifest KMS won't decrypt.
		bothGrants = "(allow s3:ListBucket on the prefix /p/uploads/, or kms:Decrypt on the KMS key its %s is sealed under, " +
			"to tell)"
	)
	// scoped is what a role whose s3:ListBucket has the condition s3:prefix
	// p/* denies a listing of: every rooted base and root of upload V.
	scoped := []string{"b//p/uploads/", "b//p/uploads/V/", "b//p//uploads/", "b//p//uploads/V/"}
	for _, tc := range []struct {
		name   string
		sweep  string
		stored []string
		bodies map[string][]byte
		denied []string // prefixes S3 denies listing
		kms    []string // sealed manifests KMS denies the Decrypt of
		want   []string
	}{
		{name: "a resume of an upload to s3://b//p", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", chunk, "/p/uploads/V/shard-0/chunk-1.tar.zst"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p")},
			want: []string{"refusing to scuttle s3://b/p/: upload V, whose manifest records the prefix \"/p\"",
				"objects of it are under s3://b//p/uploads/V/ (s3://b//p/uploads/V/shard-0/chunk-0.tar.zst, " +
					"s3://b//p/uploads/V/shard-0/chunk-1.tar.zst)", "Nothing was deleted",
				"cargoship scuttle --bucket b --prefix /p/uploads/V/"}},
		{name: "a resume of its sync to s3://b//p/", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", "/p//uploads/V/shard-0/chunk-0.tar.zst"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p/")},
			want: []string{"upload V, whose manifest records the prefix \"/p/\"", "objects of it are under s3://b//p//uploads/V/ (",
				"cargoship scuttle --bucket b --prefix /p//uploads/V/"}},
		{name: "a chunked upload to s3://b//x//y", sweep: "x//y/",
			stored: []string{"x//y/uploads/V/manifest.json", "/x//y/uploads/V/shard-0/chunk-0.tar.zst"},
			bodies: map[string][]byte{"x//y/uploads/V/manifest.json": manifestOf("/x//y")},
			want: []string{"upload V, whose manifest records the prefix \"/x//y\"", "objects of it are under s3://b//x//y/uploads/V/ (",
				"cargoship scuttle --bucket b --prefix /x//y/uploads/V/"}},
		{name: "an encrypted manifest KMS won't decrypt", sweep: "p/", stored: []string{sealed, chunk}, kms: []string{sealed},
			bodies: map[string][]byte{sealed: manifestOf("p")},
			want: []string{"upload V, whose manifest \"s3://b/" + sealed + "\" can't be read to tell whether it records the " +
				"prefix \"/p\" (", "AccessDeniedException", "), and objects are under s3://b//p/uploads/V/, where a release before " +
				"v0.52.0 stored an upload to s3://b//p (allow kms:Decrypt on the KMS key its manifest is sealed under, to tell) " +
				"(s3://b//p/uploads/V/shard-0/chunk-0.tar.zst)"}},
		{name: "an encrypted manifest that records /p", sweep: "p/", stored: []string{sealed, chunk},
			bodies: map[string][]byte{sealed: manifestOf("/p")},
			want:   []string{"upload V, whose manifest records the prefix \"/p\"", "objects of it are under s3://b//p/uploads/V/ ("}},
		{name: "an encrypted manifest that records p", sweep: "p/", stored: []string{sealed, chunk},
			bodies: map[string][]byte{sealed: manifestOf("p")}},
		{name: "a p/*-scoped role: an encrypted manifest that records p", sweep: "p/", denied: scoped,
			stored: []string{sealed}, bodies: map[string][]byte{sealed: manifestOf("p")}},
		{name: "a p/*-scoped role: an encrypted manifest KMS won't decrypt", sweep: "p/", denied: scoped,
			stored: []string{sealed}, bodies: map[string][]byte{sealed: manifestOf("p")}, kms: []string{sealed},
			want: []string{"upload V, whose manifest \"s3://b/" + sealed + "\" can't be read", "AccessDeniedException",
				fmt.Sprintf(bothGrants, "manifest"), "cargoship scuttle --bucket b --prefix /p/uploads/V/"}},
		{name: "a p/*-scoped role: an interrupted upload whose partial manifest records p", sweep: "p/", denied: scoped,
			stored: []string{partial}, bodies: map[string][]byte{partial: manifestOf("p")}},
		{name: "a p/*-scoped role: an interrupted upload whose sealed partial manifest records p", sweep: "p/", denied: scoped,
			stored: []string{sealedP}, bodies: map[string][]byte{sealedP: manifestOf("p")}},
		{name: "a p/*-scoped role: an interrupted upload whose partial manifest KMS won't decrypt", sweep: "p/", denied: scoped,
			stored: []string{sealedP}, bodies: map[string][]byte{sealedP: manifestOf("p")}, kms: []string{sealedP},
			want: []string{"upload V, whose partial manifest \"s3://b/" + sealedP + "\" can't be read", "AccessDeniedException",
				fmt.Sprintf(bothGrants, "partial manifest")}},
		{name: "a p/*-scoped role: an interrupted upload whose partial manifest can't be read", sweep: "p/", denied: scoped,
			stored: []string{partial},
			want: []string{"upload V, whose partial manifest \"s3://b/" + partial + "\" can't be read",
				"(allow s3:ListBucket on the prefix /p/uploads/, to tell)"}},
		{name: "an interrupted upload whose partial manifest records /p", sweep: "p/", stored: []string{partial, chunk},
			bodies: map[string][]byte{partial: manifestOf("/p")},
			want:   []string{"upload V, whose partial manifest records the prefix \"/p\"", "objects of it are under s3://b//p/uploads/V/ ("}},
		{name: "a manifest that records p and names a key under the rooted root", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", chunk},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestNaming("p", chunk)},
			want: []string{"upload V, whose manifest records the prefix \"p\" but names s3://b/" + chunk + ", and objects are " +
				"under s3://b//p/uploads/V/"}},
		{name: "a p/*-scoped role: a manifest that records p and names a key under the rooted root", sweep: "p/", denied: scoped,
			stored: []string{"p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestNaming("p", chunk)},
			want: []string{"upload V, whose manifest records the prefix \"p\" but names s3://b/" + chunk,
				"(allow s3:ListBucket on the prefix /p/uploads/, to tell)"}},
		{name: "a p/*-scoped role: a manifest that records p", sweep: "p/", denied: scoped,
			stored: []string{"p/uploads/V/manifest.json"}, bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p")}},
		{name: "S3 denies listing the rooted root", sweep: "p/", denied: []string{"b//p/uploads/", "b//p/uploads/V/"},
			stored: []string{"p/uploads/V/manifest.json", chunk},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p")},
			want: []string{"and the listing of where that release stored its objects failed", "AccessDenied",
				"(allow s3:ListBucket on the prefix /p/uploads/, to tell)"}},
		{name: "S3 denies listing the base, not the root, which is listed alone", sweep: "p/", denied: []string{"b//p/uploads/"},
			stored: []string{"p/uploads/V/manifest.json", chunk},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p")},
			want: []string{"objects of it are under s3://b//p/uploads/V/ (s3://b//p/uploads/V/shard-0/chunk-0.tar.zst)",
				"cargoship scuttle --bucket b --prefix /p/uploads/V/"}},
		{name: "S3 denies listing the base, and the root listed alone holds nothing", sweep: "p/",
			denied: []string{"b//p/uploads/", "b//p//uploads/"}, stored: []string{"p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p")}},
		{name: "another upload's objects at the base", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", "/p/uploads/W/shard-0/chunk-0.tar.zst"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p")}},
		{name: "nothing under the rooted roots", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p")}},
		{name: "an upload that records p: another's objects there", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", chunk},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p")}},
		{name: "a sweep of /p/, which holds the rooted root", sweep: "/p/",
			stored: []string{"/p/uploads/V/manifest.json", chunk}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeBuckets{pageSize: 100, deniedPrefixes: map[string]bool{}, bodies: map[string]map[string][]byte{"b": tc.bodies}}
			for _, k := range tc.stored {
				f.put("b", k, 1, s3types.ObjectStorageClassStandard, cleanedAt)
			}
			ctx := context.Background()
			before, err := listObjectsUnder(ctx, f, "b", []string{tc.sweep})
			require.NoError(t, err)
			for _, d := range tc.denied {
				f.deniedPrefixes[d] = true
			}
			err = refuseRootedSweep(ctx, f, fakeSweepManifests(f, tc.kms...), "b", tc.sweep, maps.Keys(before))
			if tc.want == nil {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, w := range tc.want {
				assert.Contains(t, err.Error(), w)
			}
		})
	}
}

// TestRefuseRootedSweep_ListsEachRootedBaseOnce pins the cost of #2141 (c)'s
// listings. Listing each upload's rooted roots, /p/uploads/<id>/ and
// /p//uploads/<id>/, made a sweep of a prefix with N uploads 2N LISTs more,
// for roots nearly always empty. Each base is listed once now, and only an
// upload found there has its root listed.
func TestRefuseRootedSweep_ListsEachRootedBaseOnce(t *testing.T) {
	const n = 40
	for _, tc := range []struct {
		name   string
		rooted bool // and upload U00 has an object under /p/uploads/U00/
		want   []string
	}{
		{name: "nothing rooted", want: []string{"b//p/uploads/", "b//p//uploads/"}},
		{name: "one upload's data at its rooted root", rooted: true,
			want: []string{"b//p/uploads/", "b//p/uploads/U00/", "b//p//uploads/"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeBuckets{pageSize: 1000, bodies: map[string]map[string][]byte{"b": {}}}
			var keys []string
			for i := range n {
				id := fmt.Sprintf("U%02d", i)
				m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: "b", Prefix: "p", SourcePath: "/src"}
				data, err := m.ToJSON()
				require.NoError(t, err)
				k := "p/uploads/" + id + "/manifest.json"
				f.bodies["b"][k], keys = data, append(keys, k)
			}
			if tc.rooted {
				f.put("b", "/p/uploads/U00/shard-0/chunk-0.tar.zst", 1, s3types.ObjectStorageClassStandard, cleanedAt)
			}
			require.NoError(t, refuseRootedSweep(context.Background(), f, fakeSweepManifests(f), "b", "p/", slices.Values(keys)),
				"each manifest records p: what is there is another upload's")
			var rooted []string
			for _, l := range f.listed {
				if strings.HasPrefix(l, "b//") {
					rooted = append(rooted, l)
				}
			}
			assert.Equal(t, tc.want, rooted, "the listings of the rooted roots")
		})
	}
}

// fakeSweepManifests is sweepManifests over f's bodies, as
// s3SweepManifests reads S3: a manifest there under an encrypted name stands
// for one sealed under a KMS key, and is read as the plaintext stored,
// unless denied names it: KMS denies its Decrypt. One that isn't there is
// S3's NoSuchKey.
func fakeSweepManifests(f *fakeBuckets, denied ...string) sweepManifests {
	read := func(names ...string) func(context.Context, string, uploadAt) (*manifest.Manifest, error) {
		return func(_ context.Context, bucket string, u uploadAt) (*manifest.Manifest, error) {
			for _, lp := range manifest.UploadsPrefixes(u.prefix) {
				for _, name := range names {
					k := lp + u.id + "/" + name
					if slices.Contains(denied, k) {
						return nil, fmt.Errorf("decrypt s3://%s/%s: %w", bucket, k, &smithy.GenericAPIError{Code: "AccessDeniedException",
							Message: "not authorized to perform: kms:Decrypt"})
					}
					if body, ok := f.bodies[bucket][k]; ok {
						return manifest.FromJSONAuto(body)
					}
				}
			}
			return nil, &s3types.NoSuchKey{Message: aws.String("The specified key does not exist.")}
		}
	}
	return sweepManifests{
		final: read(manifest.EncryptedManifestFileNameGZ, manifest.EncryptedManifestFileName, manifest.ManifestFileNameGZ,
			manifest.ManifestFileName),
		partial: read(manifest.PartialEncryptedManifestFileNameGZ, manifest.PartialManifestFileNameGZ),
	}
}
