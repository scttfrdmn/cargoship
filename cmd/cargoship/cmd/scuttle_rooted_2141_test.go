package cmd

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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
		// listGrant is the refusal's way out under that role of a manifest
		// that tells nothing, or that names a key under the rooted root.
		listGrant = "(allow s3:ListBucket on the prefix /p/uploads/, to tell)"
		// d1 is why an upload whose manifest records p is refused where S3
		// denies listing its rooted roots (#2656, maintainer decision D1).
		d1 = " records the prefix \"p\" and names nothing under its rooted roots, but no manifest shows what that listing would"
		// #2141 (c) review, N4: the delete of an upload whose manifest
		// records "/p" deletes its objects under its rooted roots too, and
		// records that in the budget store. The scuttle of the root records
		// nothing.
		deleteV   = "cargoship delete s3://b/p/uploads/V"
		scuttleV  = "cargoship scuttle --bucket b --prefix /p/uploads/V/"
		vManifest = "p/uploads/V/manifest.json"
		// nested is a direct upload's file whose path in the source tree
		// is static/uploads/2024/manifest.json: V's file, not a manifest
		// of an upload 2024 (#2141 (c) review, I1 (a)).
		nested = "p/uploads/V/files/static/uploads/2024/manifest.json"
		// copied is upload V's manifest, copied into a new ID directory, W
		// (#2141 (c) review, I1 (b)).
		// ownChunk is the chunk manifestOf names, under V's root at p, as a
		// genuine upload that records p stores it (#2656).
		ownChunk = "p/uploads/V/shard-0/chunk-0.tar.zst"
		copied   = "p/uploads/W/manifest.json"
		copiedP  = "p/uploads/W/manifest.partial.json.gz"
	)
	// manifestAsRecording is a manifest of upload id that records prefix
	// and chunks.
	manifestAsRecording := func(id, prefix string, chunks ...manifest.ChunkEntry) []byte {
		t.Helper()
		m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: "b", Prefix: prefix, SourcePath: "/src",
			TotalChunks: len(chunks), ChecksumAlgorithm: manifest.ChecksumAlgorithmSHA256, Chunks: chunks}
		data, err := m.ToJSON()
		require.NoError(t, err)
		return data
	}
	// manifestNamingFiles is a manifest of upload id that records prefix,
	// files, and no chunks (#2713 review round 4).
	manifestNamingFiles := func(id, prefix string, files ...manifest.FileEntry) []byte {
		t.Helper()
		m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: "b", Prefix: prefix, SourcePath: "/src",
			TotalFiles: int64(len(files)), ChecksumAlgorithm: manifest.ChecksumAlgorithmSHA256, Files: files}
		data, err := m.ToJSON()
		require.NoError(t, err)
		return data
	}
	// manifestBefore21 is manifestAsRecording of format 2.0, before #445,
	// whose chunks' entries don't show their writer wrote the size they
	// record (manifest.StoredChunkSize; #2713 review round 4).
	manifestBefore21 := func(id, prefix string, chunks ...manifest.ChunkEntry) []byte {
		t.Helper()
		m := &manifest.Manifest{Version: "2.0", UploadID: id, Bucket: "b", Prefix: prefix, SourcePath: "/src",
			TotalChunks: len(chunks), ChecksumAlgorithm: manifest.ChecksumAlgorithmSHA256, Chunks: chunks}
		data, err := m.ToJSON()
		require.NoError(t, err)
		return data
	}
	// manifestAsNaming is a manifest of upload id that records prefix and
	// names chunkKeys, each a chunk of chunkBytes: a copy of it, stored
	// where it names them, holds them (#2713 review).
	manifestAsNaming := func(id, prefix string, chunkKeys ...string) []byte {
		t.Helper()
		var chunks []manifest.ChunkEntry
		for _, k := range chunkKeys {
			chunks = append(chunks, manifest.ChunkEntry{S3Key: k, CompressedSize: int64(len(chunkBytes2713)), Checksum: chunkSum2713})
		}
		return manifestAsRecording(id, prefix, chunks...)
	}
	// withChunk is bodies with the chunk under the rooted root holding
	// chunkBytes, as a copy of manifestAs's upload stores it there.
	withChunk := func(bodies map[string][]byte) map[string][]byte {
		bodies[chunk] = chunkBytes2713
		return bodies
	}
	// vBytes are upload V's own bytes, in its chunk under the rooted root.
	vBytes := []byte("cargoship-test 2713 V's data")
	vSum, otherSum := sha256Hex2713(vBytes), sha256Hex2713([]byte("cargoship-test 2713 other bytes"))
	// predictable is the chunk under the rooted root by the name upload A
	// gives its first chunk, which a manifest of A read as a copy there names.
	const predictable = "uploads/A/shard-0/chunk-0.tar.zst"
	manifestAs := func(id, prefix string) []byte {
		t.Helper()
		return manifestAsNaming(id, prefix, "uploads/"+id+"/shard-0/chunk-0.tar.zst")
	}
	// scoped is what a role whose s3:ListBucket has the condition s3:prefix
	// p/* denies a listing of: every rooted base and root of upload V.
	scoped := []string{"b//p/uploads/", "b//p/uploads/V/", "b//p//uploads/", "b//p//uploads/V/"}
	for _, tc := range []struct {
		name   string
		sweep  string
		stored []string
		bodies map[string][]byte
		denied []string // prefixes S3 denies listing
		// scopedAll is a role whose s3:ListBucket has the condition
		// s3:prefix p/*: S3 denies listing any prefix that starts with "/".
		scopedAll bool
		kms       []string // sealed manifests KMS denies the Decrypt of
		s3        []string // sealed manifests S3 denies the GET of
		throttled []string // prefixes S3 throttles a listing of (SlowDown)
		want      []string
		notWant   []string
		notListed []string // prefixes that are never listed
		glacier   []string // objects stored in GLACIER, not restored
	}{
		{name: "a resume of an upload to s3://b//p", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", chunk, "/p/uploads/V/shard-0/chunk-1.tar.zst"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p")},
			want: []string{"refusing to scuttle s3://b/p/: upload \"V\", whose manifest records the prefix \"/p\"",
				"objects of it are under s3://b//p/uploads/V/ (\"s3://b//p/uploads/V/shard-0/chunk-0.tar.zst\", " +
					"\"s3://b//p/uploads/V/shard-0/chunk-1.tar.zst\")", "Nothing was deleted", deleteV},
			notWant: []string{scuttleV}},
		{name: "a resume of its sync to s3://b//p/", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", "/p//uploads/V/shard-0/chunk-0.tar.zst"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p/")},
			want: []string{"upload \"V\", whose manifest records the prefix \"/p/\"", "objects of it are under s3://b//p//uploads/V/ (",
				deleteV}, notWant: []string{"cargoship scuttle"}},
		{name: "a manifest that records /p, and objects under /p//uploads/V/, which its delete leaves", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", chunk, "/p//uploads/V/other.bin"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p")},
			// The #2774 review, finding 1: other.bin may be another tool's,
			// so the way on deletes nothing there.
			want:    []string{deleteV, unknownAt("/p//uploads/V/", "/p//uploads/V/other.bin", noChunkShape)},
			notWant: []string{scuttleV, "cargoship scuttle --bucket b --prefix /p//uploads/V/"}},
		{name: "a chunked upload to s3://b//x//y", sweep: "x//y/",
			stored: []string{"x//y/uploads/V/manifest.json", "/x//y/uploads/V/shard-0/chunk-0.tar.zst"},
			bodies: map[string][]byte{"x//y/uploads/V/manifest.json": manifestOf("/x//y")},
			want: []string{"upload \"V\", whose manifest records the prefix \"/x//y\"", "objects of it are under s3://b//x//y/uploads/V/ (",
				"cargoship delete s3://b/x//y/uploads/V"}, notWant: []string{"cargoship scuttle"}},
		{name: "an encrypted manifest KMS won't decrypt", sweep: "p/", stored: []string{sealed, chunk}, kms: []string{sealed},
			bodies: map[string][]byte{sealed: manifestOf("p")},
			want: []string{"upload \"V\", whose manifest \"s3://b/" + sealed + "\" can't be read to tell whether it records the " +
				"prefix \"/p\" (", "AccessDeniedException", "), and objects are under \"s3://b//p/uploads/V/\", where a release before " +
				"v0.52.0 stored an upload to s3://b//p (allow kms:Decrypt on the KMS key its manifest is sealed under, to tell) " +
				"(\"s3://b//p/uploads/V/shard-0/chunk-0.tar.zst\")"}},
		{name: "an encrypted manifest that records /p", sweep: "p/", stored: []string{sealed, chunk},
			bodies: map[string][]byte{sealed: manifestOf("/p")},
			want:   []string{"upload \"V\", whose manifest records the prefix \"/p\"", "objects of it are under s3://b//p/uploads/V/ ("}},
		// #2667 review round 4, finding 9: judged by the listing, as a
		// plaintext one is, and as budget reconcile holds it.
		{name: "an encrypted manifest that records p", sweep: "p/", stored: []string{sealed, chunk},
			bodies: map[string][]byte{sealed: manifestOf("p")},
			want: []string{"upload \"V\", whose manifest records the prefix \"p\" and names nothing under its rooted roots, but objects " +
				"are there", "objects are under \"s3://b//p/uploads/V/\"", scuttleV}},
		// #2696: an object of no chunk's shape, outside files/, may be a
		// file a direct upload from v0.31.0 to v0.43.x stored there, at
		// uploads/<id>/<path>: held, not taken for another tool's.
		{name: "an encrypted manifest that records p, and an object of no chunk's shape under the rooted root", sweep: "p/",
			stored: []string{sealed, "/p/uploads/V/other-tool.bin"}, bodies: map[string][]byte{sealed: manifestOf("p")},
			want: []string{"upload \"V\", whose manifest records the prefix \"p\" and names nothing under its rooted roots, but objects " +
				"are there", "objects are under \"s3://b//p/uploads/V/\"", unknownAt("/p/uploads/V/", "/p/uploads/V/other-tool.bin", noChunkShape)},
			notWant: []string{scuttleV, "delete-object"}},
		{name: "an encrypted manifest that records p, and another upload's manifest under the rooted root", sweep: "p/",
			stored: []string{sealed, chunk, "/p/uploads/V/manifest.json"},
			bodies: withChunk(map[string][]byte{sealed: manifestOf("p"), "/p/uploads/V/manifest.json": manifestAs("A", "/p")})},
		// #2667 review round 5, B9: a manifest of upload V itself there shows
		// the objects V's, not another upload's.
		{name: "an encrypted manifest that records p, and its own manifest under the rooted root that records /p", sweep: "p/",
			stored: []string{sealed, chunk, "/p/uploads/V/manifest.json"},
			bodies: map[string][]byte{sealed: manifestOf("p"), "/p/uploads/V/manifest.json": manifestOf("/p")},
			want: []string{"upload \"V\", whose manifest records the prefix \"p\" and names nothing under its rooted roots, but objects " +
				"are there", scuttleV}},
		{name: "a p/*-scoped role: an encrypted manifest that records p", sweep: "p/", denied: scoped,
			stored: []string{sealed}, bodies: map[string][]byte{sealed: manifestOf("p")},
			want: []string{"upload \"V\", whose manifest" + d1, listGrant}},
		{name: "a p/*-scoped role: an encrypted manifest KMS won't decrypt", sweep: "p/", denied: scoped,
			stored: []string{sealed}, bodies: map[string][]byte{sealed: manifestOf("p")}, kms: []string{sealed},
			// #2780: S3 denies listing the root, so the way is the grant, and
			// no scuttle of the root, which deleted every object there
			// unjudged once S3 listed it.
			want: append([]string{"upload \"V\", whose manifest \"s3://b/" + sealed + "\" can't be read", "AccessDeniedException",
				fmt.Sprintf(bothGrants, "manifest")}, unlistedAt("/p/uploads/V/", "/p/uploads/")...),
			notWant: []string{"cargoship scuttle"}},
		{name: "a p/*-scoped role: an interrupted upload whose partial manifest records p", sweep: "p/", denied: scoped,
			stored: []string{partial, ownChunk}, bodies: map[string][]byte{partial: manifestOf("p")},
			want: []string{"upload \"V\", whose partial manifest" + d1, listGrant}},
		{name: "a p/*-scoped role: an interrupted upload whose sealed partial manifest records p", sweep: "p/", denied: scoped,
			stored: []string{sealedP}, bodies: map[string][]byte{sealedP: manifestOf("p")},
			want: []string{"upload \"V\", whose partial manifest" + d1, listGrant}},
		{name: "a p/*-scoped role: an interrupted upload whose partial manifest KMS won't decrypt", sweep: "p/", denied: scoped,
			stored: []string{sealedP}, bodies: map[string][]byte{sealedP: manifestOf("p")}, kms: []string{sealedP},
			want: []string{"upload \"V\", whose partial manifest \"s3://b/" + sealedP + "\" can't be read", "AccessDeniedException",
				fmt.Sprintf(bothGrants, "partial manifest")}},
		{name: "a p/*-scoped role: an interrupted upload whose partial manifest can't be read", sweep: "p/", denied: scoped,
			stored: []string{partial},
			want: []string{"upload \"V\", whose partial manifest \"s3://b/" + partial + "\" can't be read",
				"(allow s3:ListBucket on the prefix /p/uploads/, to tell)"}},
		{name: "an interrupted upload whose partial manifest records /p", sweep: "p/", stored: []string{partial, chunk},
			bodies: map[string][]byte{partial: manifestOf("/p")},
			want:   []string{"upload \"V\", whose partial manifest records the prefix \"/p\"", "objects of it are under s3://b//p/uploads/V/ ("}},
		{name: "a manifest that records p and names a key under the rooted root", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", chunk},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestNaming("p", chunk)},
			want: []string{"upload \"V\", whose manifest records the prefix \"p\" but names \"s3://b/" + chunk + "\", and objects are " +
				"under \"s3://b//p/uploads/V/\""}},
		{name: "a p/*-scoped role: a manifest that records p and names a key under the rooted root", sweep: "p/", denied: scoped,
			stored: []string{"p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestNaming("p", chunk)},
			want: []string{"upload \"V\", whose manifest records the prefix \"p\" but names \"s3://b/" + chunk + "\"",
				"(allow s3:ListBucket on the prefix /p/uploads/, to tell)"}},
		{name: "a p/*-scoped role: a manifest that records p", sweep: "p/", denied: scoped,
			stored: []string{"p/uploads/V/manifest.json", ownChunk}, bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p")},
			want: []string{"upload \"V\", whose manifest" + d1, listGrant}},
		{name: "a p/*-scoped role: a direct upload's file named like another upload's manifest", sweep: "p/", scopedAll: true,
			stored: []string{vManifest, nested, ownChunk}, bodies: map[string][]byte{vManifest: manifestOf("p"), nested: []byte(`{"name": "app"}`)},
			want: []string{"upload \"V\", whose manifest" + d1, listGrant}, notWant: []string{"upload 2024"}},
		{name: "a direct upload's file named like another upload's manifest is the upload's", sweep: "p/",
			stored: []string{vManifest, nested}, bodies: map[string][]byte{vManifest: manifestOf("p"), nested: []byte(`{"name": "app"}`)},
			notListed: []string{"b//p/uploads/V/files/static/uploads/", "b//p/uploads/V/files/static//uploads/"}},
		{name: "a p/*-scoped role: a copy of upload V's manifest into W, that records p", sweep: "p/", scopedAll: true,
			stored: []string{copied, "p/uploads/W/shard-0/chunk-0.tar.zst"}, bodies: map[string][]byte{copied: manifestAs("V", "p")},
			want: []string{"upload \"W\", whose manifest (copied or moved from upload \"V\")" + d1, listGrant}},
		{name: "a p/*-scoped role: a copy of upload V's manifest into W, that records /p", sweep: "p/", scopedAll: true,
			stored: []string{copied}, bodies: map[string][]byte{copied: manifestAs("V", "/p")},
			want: append([]string{"upload \"W\", whose manifest (copied or moved from upload \"V\") records the prefix \"/p\"",
				listGrant}, unlistedAt("/p/uploads/W/", "/p/uploads/")...),
			notWant: []string{"cargoship delete", "cargoship scuttle"}},
		// #2141 (c) review round 2, N-R2-1: a delete of W refuses a manifest
		// copied from another upload, so W's root, listed, is named to scuttle.
		{name: "a copy of upload V's manifest into W, that records /p, and objects under /p/uploads/W/", sweep: "p/",
			stored: []string{copied, "/p/uploads/W/shard-0/chunk-0.tar.zst"}, bodies: map[string][]byte{copied: manifestAs("V", "/p")},
			want: []string{"upload \"W\", whose manifest (copied or moved from upload \"V\") records the prefix \"/p\"",
				"objects of it are under s3://b//p/uploads/W/ (\"s3://b//p/uploads/W/shard-0/chunk-0.tar.zst\")",
				"cargoship scuttle --bucket b --prefix /p/uploads/W/"}, notWant: []string{"cargoship delete"}},
		{name: "a p/*-scoped role: a copy of upload V's partial manifest into W, that records p", sweep: "p/", scopedAll: true,
			stored: []string{copiedP, ownChunk}, bodies: map[string][]byte{copiedP: manifestAs("V", "p")},
			want: []string{"upload \"W\", whose partial manifest (copied or moved from upload \"V\")" + d1, listGrant}},
		{name: "a p/*-scoped role: a copy of upload V's partial manifest into W, that records /p", sweep: "p/", scopedAll: true,
			stored: []string{copiedP}, bodies: map[string][]byte{copiedP: manifestAs("V", "/p")},
			want: []string{"upload \"W\", whose partial manifest (copied or moved from upload \"V\") records the prefix \"/p\"", listGrant}},
		// #2141 (c) review, I2: the root of the first upload under a base S3
		// denies is listed alone; S3 denies it too, so V's is taken as
		// denied, unlisted, and V, which nothing can be read of, is refused.
		{name: "a p/*-scoped role: a second upload whose partial manifest can't be read", sweep: "p/", scopedAll: true,
			stored: []string{"p/uploads/A/manifest.partial.json.gz", partial},
			want: []string{"upload \"A\", whose partial manifest", "upload \"V\", whose partial manifest \"s3://b/" + partial + "\" can't be read",
				"not listed: S3 denied listing \"s3://b//p/uploads/\", and \"s3://b//p/uploads/A/\" under it", listGrant},
			notListed: []string{"b//p/uploads/V/", "b//p//uploads/V/"}},
		{name: "a p/*-scoped role: an encrypted manifest S3 denies the GET of", sweep: "p/", scopedAll: true,
			stored: []string{sealed}, bodies: map[string][]byte{sealed: manifestOf("p")}, s3: []string{sealed},
			want:    []string{"upload \"V\", whose manifest \"s3://b/" + sealed + "\" can't be read", "api error AccessDenied", listGrant},
			notWant: []string{"kms:Decrypt"}},
		{name: "S3 denies listing the rooted root", sweep: "p/", denied: []string{"b//p/uploads/", "b//p/uploads/V/"},
			stored: []string{"p/uploads/V/manifest.json", chunk},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p")},
			want: append([]string{"and the listing of where that release stored its objects failed", "AccessDenied",
				"(allow s3:ListBucket on the prefix /p/uploads/, to tell)"}, unlistedAt("/p/uploads/V/", "/p/uploads/")...),
			// #2141 (c) review round 2, N-R2-1: a delete of V refuses a root S3
			// can't list. #2780: and so does the way on, which named the
			// scuttle of the root, which deleted every object there unjudged
			// once S3 listed it.
			notWant: []string{"cargoship delete", "cargoship scuttle"}},
		// #2141 (c) review round 2, N-R2-1: a probe S3 throttles is no
		// denial, so the next root under the base is listed alone, not taken
		// as denied.
		{name: "S3 denies listing the base and throttles the first root listed alone", sweep: "p/",
			denied: []string{"b//p/uploads/"}, throttled: []string{"b//p/uploads/A/"},
			stored: []string{"p/uploads/A/manifest.json", "p/uploads/V/manifest.json", chunk},
			bodies: map[string][]byte{"p/uploads/A/manifest.json": manifestAs("A", "/p"), "p/uploads/V/manifest.json": manifestOf("/p")},
			want: append([]string{"upload \"A\", whose manifest records the prefix \"/p\"", "SlowDown",
				"objects of it are under s3://b//p/uploads/V/ (\"s3://b//p/uploads/V/shard-0/chunk-0.tar.zst\")", deleteV},
				unlistedAt("/p/uploads/A/", "")...),
			notWant: []string{"not listed", "cargoship scuttle --bucket b --prefix /p/uploads/A/"}},
		{name: "S3 denies listing the base, not the root, which is listed alone", sweep: "p/", denied: []string{"b//p/uploads/"},
			stored: []string{"p/uploads/V/manifest.json", chunk},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p")},
			want:   []string{"objects of it are under s3://b//p/uploads/V/ (\"s3://b//p/uploads/V/shard-0/chunk-0.tar.zst\")", deleteV}},
		{name: "S3 denies listing the base, and the root listed alone holds nothing", sweep: "p/",
			denied: []string{"b//p/uploads/", "b//p//uploads/"}, stored: []string{"p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p")}},
		{name: "another upload's objects at the base", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", "/p/uploads/W/shard-0/chunk-0.tar.zst"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p")}},
		{name: "nothing under the rooted roots", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p")}},
		// #2656: another upload's, as the listing shows by its manifest.
		{name: "an upload that records p: another's objects there", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json"},
			bodies: withChunk(map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"),
				"/p/uploads/V/manifest.json": manifestAs("A", "/p")})},
		// #2656: a manifest stored again to record p, as anyone who may
		// PutObject under p can store, over an upload a v0.44.0-v0.51.1
		// resume split, doesn't show that what is under /p/uploads/V/ is
		// another's: the listing does, by a manifest of another upload
		// there that names each object (#2696: any object, not only one
		// shaped as an upload's own).
		{name: "a manifest that records p, and a chunk under the rooted root", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p")},
			want: []string{"upload \"V\", whose manifest records the prefix \"p\" and names nothing under its rooted roots, but objects " +
				"are there, and no other upload's manifest that records its rooted prefix is stored there",
				"objects are under \"s3://b//p/uploads/V/\"", scuttleV}},
		{name: "a manifest that records p, and another upload's manifest under the rooted root", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json"},
			bodies: withChunk(map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"),
				"/p/uploads/V/manifest.json": manifestAs("A", "/p")}),
			notWant: []string{"upload V"}},
		{name: "a manifest that records p, and another upload's compressed manifest under the rooted root", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json.gz"},
			bodies: withChunk(map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"),
				"/p/uploads/V/manifest.json.gz": gzipped2667(t, manifestAs("A", "/p"))})},
		// #2713: another upload's manifest there shows only the objects it
		// names another's, read as a copy stored there is (re-keyed to V).
		// Anyone who may store objects under the prefix can store one that
		// names nothing, and the scuttle took V's chunks for another's,
		// closed V's entry and deleted V's manifest, which left them billed
		// with nothing naming them.
		{name: "a manifest that records p, and another upload's manifest under the rooted root that names nothing", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"), "/p/uploads/V/manifest.json": manifestAsNaming("A", "/p")},
			want: []string{"upload \"V\", whose manifest records the prefix \"p\" and names nothing under its rooted roots, but " +
				"objects there aren't named by the manifest of another upload stored there " +
				"(\"s3://b//p/uploads/V/manifest.json\", of upload \"A\")", "(\"s3://b/" + chunk + "\", which no other upload's manifest there names)",
				// #2713 review: the way forward deletes nothing there: a
				// scuttle of the root deleted A's copy, and a delete of an
				// object held can delete one of it.
				checkV("manifest.json")},
			notWant: []string{"s3://b//p/uploads/V/manifest.json)", scuttleV, "delete-object"}},
		{name: "a manifest that records p, and another upload's manifest under the rooted root that names one of two chunks",
			sweep:  "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/shard-0/chunk-1.tar.zst", "/p/uploads/V/manifest.json.gz"},
			bodies: withChunk(map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"),
				"/p/uploads/V/manifest.json.gz": gzipped2667(t, manifestAs("A", "/p"))}),
			want: []string{"aren't named by the manifest of another upload stored there (\"s3://b//p/uploads/V/manifest.json.gz\", of upload \"A\")",
				"(\"s3://b//p/uploads/V/shard-0/chunk-1.tar.zst\", which no other upload's manifest there names)", checkV("manifest.json.gz")},
			notWant: []string{"s3://b/" + chunk, "delete-object", scuttleV}},
		{name: "a manifest that records p, and another upload's manifest under the rooted root that names a key of its own root",
			sweep:  "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"),
				"/p/uploads/V/manifest.json": manifestAsNaming("A", "/p", "uploads/A/shard-0/chunk-7.tar.zst")},
			want: []string{"aren't named by the manifest of another upload stored there",
				"(\"s3://b/" + chunk + "\", which no other upload's manifest there names)", checkV("manifest.json")},
			notWant: []string{scuttleV, "delete-object"}},
		// #2696: and the object it doesn't name, of no chunk's shape, is
		// held, as a file of V's a release from v0.31.0 to v0.43.x stored.
		{name: "a manifest that records p, and another upload's manifest under the rooted root that names all but an object of no chunk's shape",
			sweep:  "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/other-tool.bin", "/p/uploads/V/manifest.json"},
			bodies: withChunk(map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"),
				"/p/uploads/V/manifest.json": manifestAs("A", "/p")}),
			want: []string{"aren't named by the manifest of another upload stored there",
				"(\"s3://b//p/uploads/V/other-tool.bin\", which no other upload's manifest there names)", checkV("manifest.json")},
			notWant: []string{scuttleV, "delete-object", chunk + "\", which"}},
		// #2713 review: a key alone shows nothing, since an upload names its
		// objects predictably. Another upload's manifest there that names
		// V's chunk by the name A gives its first chunk, read as a copy there
		// is (re-keyed to V), credited it to A, and the scuttle deleted V's
		// manifest and closed V's entry. Round 2: each object held is named
		// with why, and no command deletes it, since it may be A's. An object
		// is judged by the listing alone, and none is read: the size its
		// entry records its writer wrote (manifest.StoredChunkSize), else the
		// size it records (round 4).
		{name: "another upload's manifest under the rooted root that names V's chunk by its name, recording no size",
			sweep:  "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"), chunk: vBytes,
				"/p/uploads/V/manifest.json": manifestAsRecording("A", "/p", manifest.ChunkEntry{S3Key: predictable})},
			want: []string{"aren't named by the manifest of another upload stored there (\"s3://b//p/uploads/V/manifest.json\", of " +
				"upload \"A\"), at the size the listing shows", "(\"s3://b/" + chunk + "\", which the manifest of upload \"A\" records no " +
				"size of)", "Nothing was deleted", checkV("manifest.json")},
			notWant: []string{"delete-object", scuttleV}},
		// #2713 review round 4: a key the listing gives is anyone's to write,
		// so each object named is quoted, whether held for the manifest of
		// another upload there or not.
		{name: "a resume of an upload to s3://b//p, with a key of a control character under its rooted root", sweep: "p/",
			stored:  []string{"p/uploads/V/manifest.json", "/p/uploads/V/shard-0/chunk-\x1b[2J.tar.zst"},
			bodies:  map[string][]byte{"p/uploads/V/manifest.json": manifestOf("/p")},
			want:    []string{"(\"s3://b//p/uploads/V/shard-0/chunk-\\x1b[2J.tar.zst\")", deleteV},
			notWant: []string{"\x1b"}},
		{name: "another upload's manifest under the rooted root, and a key of a control character there", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, "/p/uploads/V/shard-0/chunk-\x1b[2J.tar.zst",
				"/p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"), "/p/uploads/V/manifest.json": manifestAsNaming("A", "/p")},
			want: []string{"(\"s3://b//p/uploads/V/shard-0/chunk-\\x1b[2J.tar.zst\", which no other upload's manifest there names)",
				checkV("manifest.json")},
			notWant: []string{"\x1b"}},
		// #2713 review round 4: a file entry that names V's chunk, of a chunk
		// the manifest doesn't list, shows nothing of it: it isn't judged as
		// a direct file, by the file's size.
		{name: "another upload's manifest under the rooted root that names V's chunk only as a file's chunk", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"), chunk: vBytes,
				"/p/uploads/V/manifest.json": manifestNamingFiles("A", "/p",
					manifest.FileEntry{Path: "/src/a.txt", S3Key: predictable, Size: int64(len(vBytes))})},
			want: []string{"(\"s3://b/" + chunk + "\", which the manifest of upload \"A\" names only as a chunk it doesn't list)",
				"Nothing was deleted", checkV("manifest.json")},
			notWant: []string{"delete-object", scuttleV}},
		// #2713 review round 4: a copy of an upload before format 2.1, whose
		// chunks' entries don't show their writer wrote the size they record,
		// is judged by that size: credited at it, held at another.
		{name: "a copy of another upload under the rooted root, of a manifest before format 2.1", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"), chunk: vBytes,
				"/p/uploads/V/manifest.json": manifestBefore21("A", "/p",
					manifest.ChunkEntry{S3Key: predictable, CompressedSize: int64(len(vBytes)), Checksum: vSum})}},
		{name: "a copy of another upload under the rooted root, of a manifest before format 2.1, at another size", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"), chunk: vBytes,
				"/p/uploads/V/manifest.json": manifestBefore21("A", "/p",
					manifest.ChunkEntry{S3Key: predictable, CompressedSize: int64(len(vBytes)) + 1, Checksum: vSum})},
			want: []string{fmt.Sprintf("(\"s3://b/%s\", which the manifest of upload \"A\" records at %d bytes, where S3 lists %d)", chunk,
				len(vBytes)+1, len(vBytes)), "Nothing was deleted", checkV("manifest.json")},
			notWant: []string{"delete-object", scuttleV}},
		{name: "another upload's manifest under the rooted root that names V's chunk by its name, at another size", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"), chunk: vBytes,
				"/p/uploads/V/manifest.json": manifestAsRecording("A", "/p",
					manifest.ChunkEntry{S3Key: predictable, CompressedSize: int64(len(vBytes)) + 1, Checksum: vSum})},
			want: []string{fmt.Sprintf("(\"s3://b/%s\", which the manifest of upload \"A\" records at %d bytes, where S3 lists %d)", chunk,
				len(vBytes)+1, len(vBytes)), "Nothing was deleted", checkV("manifest.json")},
			notWant: []string{"delete-object", scuttleV}},
		// The residual: one who may list, HEAD or GET V's chunk, or who knows
		// its size, can record its size. The
		// root is cleared, which leaves V's chunk billed with nothing naming
		// it, as #2713 did, but deletes nothing of it.
		{name: "another upload's manifest under the rooted root that names V's chunk by its name, at its size, with another checksum",
			sweep:  "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"), chunk: vBytes,
				"/p/uploads/V/manifest.json": manifestAsRecording("A", "/p",
					manifest.ChunkEntry{S3Key: predictable, CompressedSize: int64(len(vBytes)), Checksum: otherSum})}},
		{name: "another upload's manifest under the rooted root that names V's chunk by its name, at its size and checksum",
			sweep:  "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"), chunk: vBytes,
				"/p/uploads/V/manifest.json": manifestAsRecording("A", "/p",
					manifest.ChunkEntry{S3Key: predictable, CompressedSize: int64(len(vBytes)), Checksum: vSum})}},
		// #2713 review round 2: a genuine copy is credited whether or not its
		// entries record a checksum, and whatever class its objects are in,
		// since none is read: a chunk with a frame index and no whole-object
		// checksum, and one in GLACIER, which S3 refuses a GET of.
		{name: "a copy of another upload under the rooted root whose chunk records frames and no checksum", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"), chunk: vBytes,
				"/p/uploads/V/manifest.json": manifestAsRecording("A", "/p", manifest.ChunkEntry{S3Key: predictable,
					CompressedSize: int64(len(vBytes)), Frames: []manifest.FrameEntry{{CompressedSize: int64(len(vBytes)),
						UncompressedSize: 1}}})}},
		{name: "a copy of another upload under the rooted root whose chunk is in GLACIER", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"), chunk: vBytes,
				"/p/uploads/V/manifest.json": manifestAsRecording("A", "/p",
					manifest.ChunkEntry{S3Key: predictable, CompressedSize: int64(len(vBytes)), Checksum: vSum})},
			glacier: []string{chunk}},
		// #2713 review round 3: the upload ID a manifest there records is
		// anyone's to write. One of a real upload, W, at p: the way forward
		// names no prefix to move the copy to, as a move to W's root would
		// overwrite W.
		{name: "another upload's manifest under the rooted root that records the ID of an upload at p", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json", "p/uploads/W/manifest.json",
				"p/uploads/W/shard-0/chunk-0.tar.zst"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"), "/p/uploads/V/manifest.json": manifestAs("W", "/p"),
				"p/uploads/W/manifest.json": manifestAs("W", "p"), chunk: vBytes},
			want:    []string{"(\"s3://b//p/uploads/V/manifest.json\", of upload \"W\")", checkVOf("manifest.json", "W")},
			notWant: []string{"s3://b//p/uploads/W", "s3://b/p/uploads/W", "for example", "delete-object", scuttleV}},
		// An ID no upload has (resume.ValidateUploadID) shows the manifest
		// isn't a genuine upload's, and none of the objects there its, and
		// the refusal says so. Each ID is quoted.
		{name: "another upload's manifest under the rooted root that records an ID with ../ in it", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"), chunk: chunkBytes2713,
				"/p/uploads/V/manifest.json": manifestAsNaming("../x", "/p", "uploads/V/shard-0/chunk-0.tar.zst")},
			want: []string{"(\"s3://b//p/uploads/V/manifest.json\", which records the upload ID \"../x\", which isn't valid)",
				"(\"s3://b/" + chunk + "\", which no other upload's manifest there names)",
				"Check whose the objects held under \"s3://b//p/uploads/V/\" are, and don't scuttle that root: it holds the manifest " +
					"of another upload. \"s3://b//p/uploads/V/manifest.json\" records the upload ID \"../x\", which isn't valid, so it " +
					"isn't a genuine upload's manifest: delete it. Then scuttle this prefix again"},
			notWant: []string{"If it is", "for example", "delete-object", scuttleV}},
		{name: "another upload's manifest under the rooted root that records an ID with a control character in it", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"), chunk: vBytes,
				"/p/uploads/V/manifest.json": manifestAs("W\x1b[2J", "/p")},
			want:    []string{"(\"s3://b//p/uploads/V/manifest.json\", of upload \"W\\x1b[2J\")", checkVOf("manifest.json", "W\x1b[2J")},
			notWant: []string{"\x1b", "for example", "delete-object", scuttleV}},
		// #2667 review round 5, B9: upload V's own manifest under its rooted
		// root, which records "/p", shows the objects there V's: that is what
		// the root holds of an upload a release before v0.44.0 stored for
		// s3://b//p, whatever the manifest under p records.
		{name: "a manifest that records p, and its own manifest under the rooted root that records /p", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"), "/p/uploads/V/manifest.json": manifestOf("/p")},
			want: []string{"upload \"V\", whose manifest records the prefix \"p\" and names nothing under its rooted roots, but objects " +
				"are there, and no other upload's manifest", scuttleV}},
		{name: "a manifest that records p, and its own compressed manifest under the rooted root that records /p", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json.gz"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"),
				"/p/uploads/V/manifest.json.gz": gzipped2667(t, manifestOf("/p"))},
			want: []string{"upload \"V\", whose manifest records the prefix \"p\" and names nothing under its rooted roots", scuttleV}},
		// #2667 review round 4, finding 8: only a final manifest that can be
		// read and records "/p" shows the objects another upload's. Any other
		// manifest-named object there, which anyone who may store objects
		// under the prefix can store, shows nothing. The #2774 review,
		// finding 1: but it may be another upload's, so the way on deletes
		// nothing there.
		{name: "a manifest that records p, and a partial manifest under the rooted root", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.partial.json.gz"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"),
				"/p/uploads/V/manifest.partial.json.gz": gzipped2667(t, manifestAs("A", "/p"))},
			want: []string{"upload \"V\", whose manifest records the prefix \"p\" and names nothing under its rooted roots",
				unknownAt("/p/uploads/V/", "/p/uploads/V/manifest.partial.json.gz", unreadManifest)},
			notWant: []string{scuttleV, "delete-object"}},
		// The #2774 review round 2, finding 2: the upload's own manifest
		// there, such as the partial manifest an interrupted run before
		// v0.44.0 stored, which a resume finished under p/uploads/V/, records
		// V: it is the upload's, in every path, and the way on is a scuttle
		// of the root, as before #2774. It was taken for one that may be
		// another's, and no way on was named.
		{name: "a manifest that records p, and its own partial manifest under the rooted root", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.partial.json.gz"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"),
				"/p/uploads/V/manifest.partial.json.gz": gzipped2667(t, manifestOf("/p"))},
			want:    []string{"upload \"V\", whose manifest records the prefix \"p\" and names nothing under its rooted roots", scuttleV},
			notWant: []string{"Find out whose"}},
		{name: "a manifest that records p and names a key under the rooted root, and its own partial manifest there", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", chunk, "/p/uploads/V/manifest.partial.json.gz"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestNaming("p", chunk),
				"/p/uploads/V/manifest.partial.json.gz": gzipped2667(t, manifestOf("/p"))},
			want:    []string{"upload \"V\", whose manifest records the prefix \"p\" but names \"s3://b/" + chunk + "\"", scuttleV},
			notWant: []string{"Find out whose"}},
		{name: "only a prune's backup under the prefix, and its own partial manifest under the rooted root", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json.gz.pre-compact.bak", ownChunk, chunk,
				"/p/uploads/V/manifest.partial.json.gz"},
			bodies:  map[string][]byte{"/p/uploads/V/manifest.partial.json.gz": gzipped2667(t, manifestOf("/p"))},
			want:    []string{"upload \"V\", of which no manifest or partial manifest under the prefix can be read", scuttleV},
			notWant: []string{"Find out whose"}},
		{name: "a manifest that records p and names a key under the rooted root, and its own manifest there that can't be read",
			sweep:   "p/",
			stored:  []string{"p/uploads/V/manifest.json", chunk, "/p/uploads/V/manifest.json"},
			bodies:  map[string][]byte{"p/uploads/V/manifest.json": manifestNaming("p", chunk), "/p/uploads/V/manifest.json": []byte("sealed")},
			want:    []string{unknownAt("/p/uploads/V/", "/p/uploads/V/manifest.json", unreadManifest)},
			notWant: []string{scuttleV, "cargoship delete", "delete-object"}},
		{name: "a manifest that records p, and a prune's backup under the rooted root", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json.gz.pre-compact.bak"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"),
				"/p/uploads/V/manifest.json.gz.pre-compact.bak": gzipped2667(t, manifestAs("A", "/p"))},
			want: []string{"upload \"V\", whose manifest records the prefix \"p\" and names nothing under its rooted roots",
				unknownAt("/p/uploads/V/", "/p/uploads/V/manifest.json.gz.pre-compact.bak", unreadManifest)},
			notWant: []string{scuttleV, "delete-object"}},
		{name: "a manifest that records p, and an encrypted manifest under the rooted root", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.encrypted.json.gz"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p")},
			want: []string{"upload \"V\", whose manifest records the prefix \"p\" and names nothing under its rooted roots",
				unknownAt("/p/uploads/V/", "/p/uploads/V/manifest.encrypted.json.gz", unreadManifest)},
			notWant: []string{scuttleV, "delete-object"}},
		// #2780: an encrypted manifest there that decrypts, with the
		// caller's own KMS access, as one of the upload whose root it is
		// (CSH-SEC-004) is that upload's. It was taken for one that may be
		// another upload's, and no way on was named. One that doesn't
		// decrypt so names why, and, where KMS denied the decrypt, the grant
		// that tells.
		{name: "a manifest that records p, and its own encrypted manifest under the rooted root", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.encrypted.json.gz"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"),
				"/p/uploads/V/manifest.encrypted.json.gz": sealed2780(manifestOf("/p"))},
			want:    []string{"upload \"V\", whose manifest records the prefix \"p\" and names nothing under its rooted roots", scuttleV},
			notWant: []string{"Find out whose"}},
		{name: "a manifest that records p and names a key under the rooted root, and its own encrypted partial manifest there",
			sweep:  "p/",
			stored: []string{"p/uploads/V/manifest.json", chunk, "/p/uploads/V/manifest.partial.encrypted.json.gz"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestNaming("p", chunk),
				"/p/uploads/V/manifest.partial.encrypted.json.gz": sealed2780(manifestOf("/p"))},
			want:    []string{"upload \"V\", whose manifest records the prefix \"p\" but names", scuttleV},
			notWant: []string{"Find out whose"}},
		{name: "a manifest that records p, and an encrypted manifest under the rooted root sealed for another upload", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.encrypted.json.gz"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"),
				"/p/uploads/V/manifest.encrypted.json.gz": sealed2780(manifestAs("A", "/p"))},
			want: []string{"Find out whose each object under \"s3://b//p/uploads/V/\" is before you remove any",
				"\"s3://b//p/uploads/V/manifest.encrypted.json.gz\", an encrypted manifest that doesn't decrypt here as one of " +
					"upload \"V\" (", "InvalidCiphertextException"},
			notWant: []string{scuttleV, "cargoship delete", "delete-object", "Allow kms:Decrypt"}},
		{name: "a manifest that records p, and its own encrypted manifest under the rooted root that KMS won't decrypt", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.encrypted.json.gz"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"),
				"/p/uploads/V/manifest.encrypted.json.gz": sealed2780(manifestOf("/p"))},
			kms: []string{"/p/uploads/V/manifest.encrypted.json.gz"},
			want: []string{"\"s3://b//p/uploads/V/manifest.encrypted.json.gz\", an encrypted manifest that doesn't decrypt here as one " +
				"of upload \"V\" (", "AccessDeniedException", "may be another upload's or another tool's. Allow kms:Decrypt on the KMS " +
				"key it is sealed under, and this scuttle tells whether it is the upload's. Move each that isn't the upload's out"},
			notWant: []string{scuttleV, "cargoship delete", "delete-object"}},
		{name: "a manifest that records p, and a manifest that can't be read under the rooted root", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"), "/p/uploads/V/manifest.json": []byte("not json")},
			want: []string{"upload \"V\", whose manifest records the prefix \"p\" and names nothing under its rooted roots",
				unknownAt("/p/uploads/V/", "/p/uploads/V/manifest.json", unreadManifest)},
			notWant: []string{scuttleV, "delete-object"}},
		{name: "a manifest that records p, and one under the rooted root that records p too", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, chunk, "/p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"), "/p/uploads/V/manifest.json": manifestOf("p")},
			want:   []string{"upload \"V\", whose manifest records the prefix \"p\" and names nothing under its rooted roots", scuttleV}},
		// #2696: held, as a file a release from v0.31.0 to v0.43.x stored at
		// uploads/<id>/<path> may be.
		{name: "a manifest that records p, and an object of no chunk's shape under the rooted root", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, "/p/uploads/V/other-tool.bin"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p")},
			want: []string{"upload \"V\", whose manifest records the prefix \"p\" and names nothing under its rooted roots, but objects " +
				"are there", "\"s3://b//p/uploads/V/other-tool.bin\"", unknownAt("/p/uploads/V/", "/p/uploads/V/other-tool.bin", noChunkShape)},
			notWant: []string{scuttleV, "delete-object"}},
		// The #2774 review, finding 1: a manifest there that can't be read as
		// one, encrypted under a key this caller can't use, or a partial
		// manifest, may be another upload's, whose files are there too. A
		// scuttle of the root, which the way on named, deleted them.
		{name: "a manifest that records p, and an encrypted manifest under the rooted root, with files", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, "/p/uploads/V/manifest.encrypted.json.gz", "/p/uploads/V/files/a.txt"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p")},
			want: []string{"Nothing was deleted",
				unknownAt("/p/uploads/V/", "/p/uploads/V/manifest.encrypted.json.gz", unreadManifest)},
			notWant: []string{scuttleV, "cargoship delete", "delete-object"}},
		{name: "a manifest that records p, and a manifest.json under the rooted root that can't be read, with files", sweep: "p/",
			stored:  []string{"p/uploads/V/manifest.json", ownChunk, "/p/uploads/V/files/a.txt", "/p/uploads/V/manifest.json"},
			bodies:  map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"), "/p/uploads/V/manifest.json": []byte("sealed")},
			want:    []string{"Nothing was deleted", unknownAt("/p/uploads/V/", "/p/uploads/V/manifest.json", unreadManifest)},
			notWant: []string{scuttleV, "cargoship delete", "delete-object"}},
		// #2696: a file a release from v0.31.0 to v0.43.x stored at
		// uploads/<id>/<path>, which another upload's manifest there names at
		// the size S3 lists, is that upload's, as a chunk is; at another
		// size, it is held.
		{name: "another upload's manifest under the rooted root that names a file there, where a release before v0.44.0 stored it",
			sweep:  "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, "/p/uploads/V/a.txt", "/p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"), "/p/uploads/V/a.txt": vBytes,
				"/p/uploads/V/manifest.json": manifestNamingFiles("A", "/p",
					manifest.FileEntry{Path: "/src/a.txt", S3Key: "uploads/A/a.txt", Size: int64(len(vBytes))})}},
		{name: "the same, at another size", sweep: "p/",
			stored: []string{"p/uploads/V/manifest.json", ownChunk, "/p/uploads/V/a.txt", "/p/uploads/V/manifest.json"},
			bodies: map[string][]byte{"p/uploads/V/manifest.json": manifestOf("p"), "/p/uploads/V/a.txt": vBytes,
				"/p/uploads/V/manifest.json": manifestNamingFiles("A", "/p",
					manifest.FileEntry{Path: "/src/a.txt", S3Key: "uploads/A/a.txt", Size: int64(len(vBytes)) + 1})},
			want: []string{fmt.Sprintf("(\"s3://b//p/uploads/V/a.txt\", which the manifest of upload \"A\" records at %d bytes, "+
				"where S3 lists %d)", len(vBytes)+1, len(vBytes)), "Nothing was deleted", checkV("manifest.json")},
			notWant: []string{"delete-object", scuttleV}},
		{name: "a sweep of /p/, which holds the rooted root", sweep: "/p/",
			stored: []string{"/p/uploads/V/manifest.json", chunk}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeBuckets{pageSize: 100, deniedPrefixes: map[string]bool{}, bodies: map[string]map[string][]byte{"b": tc.bodies}}
			for _, k := range tc.stored {
				size := int64(1)
				if body, ok := tc.bodies[k]; ok {
					size = int64(len(body)) // #2713 review: as a copy's manifest records it
				}
				class := s3types.ObjectStorageClassStandard
				if slices.Contains(tc.glacier, k) {
					class = s3types.ObjectStorageClassGlacier
				}
				f.put("b", k, size, class, cleanedAt)
			}
			ctx := context.Background()
			before, err := listObjectsUnder(ctx, f, "b", []string{tc.sweep})
			require.NoError(t, err)
			for _, d := range tc.denied {
				f.deniedPrefixes[d] = true
			}
			var c reconcileClient = f
			if tc.glacier != nil {
				c = archivedGetter{f, tc.glacier}
			}
			if tc.scopedAll {
				c = rootedDeniedLister{f}
			}
			if tc.throttled != nil {
				c = throttlingLister{f, tc.throttled}
			}
			_, err = refuseRootedSweep(ctx, c, fakeSweepManifestsDenying(f, tc.kms, tc.s3), "b", tc.sweep, maps.Keys(before))
			for _, p := range tc.notListed {
				assert.NotContains(t, f.listed, p, "never listed")
			}
			// #2713 review round 2: only manifests are read; an object there
			// is judged by the listing.
			for _, k := range f.got {
				assert.True(t, manifest.IsManifestObjectName(path.Base(k)), "%s is read", k)
			}
			if tc.want == nil {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, w := range tc.want {
				assert.Contains(t, err.Error(), w)
			}
			for _, w := range tc.notWant {
				assert.NotContains(t, err.Error(), w)
			}
		})
	}
}

// unknownAt is how a refusal says to go on from objects held under the
// rooted root root in bucket b, among them key, which may be another
// upload's or another tool's, what says why (the #2774 review, finding 1):
// no scuttle of the root, which deletes every object there.
func unknownAt(root, key, what string) string {
	return "Find out whose each object under \"s3://b/" + root + "\" is before you remove any, and don't scuttle that root, " +
		"which deletes every object there: \"s3://b/" + key + "\", " + what + ", may be another upload's or another tool's. " +
		"Move each that isn't the upload's out of that root, to a prefix where no upload is stored, and remove the upload's own"
}

// unlistedAt is how a refusal says to go on from the rooted root root in
// bucket b, whose listing failed, in two parts, around why it failed: by
// what lets S3 list it, the grant of s3:ListBucket on the prefix base, or
// with base "", a listing that S3 answers, after which the scuttle judges
// each object there; no scuttle of the root, which deletes every object
// there unjudged (#2780).
func unlistedAt(root, base string) []string {
	how := "Once S3 lists it, this scuttle judges whose each object there is"
	if base != "" {
		how = "Allow s3:ListBucket on the prefix " + base + ", so that S3 lists it, and this scuttle judges whose each object there is"
	}
	return []string{"Don't scuttle \"s3://b/" + root + "\", which deletes every object there unjudged: the listing of it failed (",
		"), so whose each object there is can't be told. " + how + ". Where it can't be listed, find out whose each object " +
			"there is before you remove any. Move each that isn't the upload's out of that root, to a prefix where no upload is " +
			"stored, and remove the upload's own"}
}

// Why unknownAt's object may be another upload's or another tool's.
const (
	unreadManifest = "a manifest that can't be read here"
	noChunkShape   = "which is neither a chunk nor under files/"
)

// checkV is how a refusal says to go on from objects held under upload V's
// rooted root /p/uploads/V/ in bucket b, which holds upload A's manifest
// there, named name (#2713 review): no scuttle of the root, and no delete
// there by an object's key.
func checkV(name string) string {
	return checkVOf(name, "A")
}

// checkVOf is checkV for a manifest that records upload id, quoted, as
// anyone may write it. Round 3: it names no prefix to move the copy to,
// since that of the ID it records may hold that upload.
func checkVOf(name, id string) string {
	return "Check whose the objects held under \"s3://b//p/uploads/V/\" are, and don't scuttle that root: it holds the manifest " +
		"of another upload. If " + strconv.Quote("s3://b//p/uploads/V/"+name) + ", of upload " + strconv.Quote(id) + ", isn't a " +
		"genuine upload's manifest, delete it. If it is, move that upload's copy out of \"s3://b//p/uploads/V/\" first, its " +
		"manifest and every " +
		"object it names, held or not, to a prefix where no upload is stored: list that prefix first, to check that it is " +
		"empty. Then scuttle this prefix again"
}

// chunkBytes2713 is a chunk a copy of another upload stores under a rooted
// root, and chunkSum2713 its checksum, as that upload's manifest records it
// (#2713 review).
var (
	chunkBytes2713 = []byte("cargoship-test 2713 a copy's chunk")
	chunkSum2713   = sha256Hex2713(chunkBytes2713)
)

// sha256Hex2713 is the SHA-256 of b, in hex, as a manifest records it.
func sha256Hex2713(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// rootedDeniedLister is f under a role whose s3:ListBucket has the
// condition s3:prefix p/*, as the #2141 (c) review probed it: S3 denies a
// listing of any prefix that starts with "/", each rooted base and each
// root under one.
type rootedDeniedLister struct{ *fakeBuckets }

func (r rootedDeniedLister) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (
	*s3.ListObjectsV2Output, error) {
	if strings.HasPrefix(aws.ToString(in.Prefix), "/") {
		r.listed = append(r.listed, aws.ToString(in.Bucket)+"/"+aws.ToString(in.Prefix))
		return nil, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	}
	return r.fakeBuckets.ListObjectsV2(ctx, in, opts...)
}

// throttlingLister is f with S3 throttling a listing of each of throttled,
// "bucket/prefix" (SlowDown): a failure that is no denial.
// archivedGetter is f with each GET of an object in archived refused, as S3
// refuses that of a GLACIER object that isn't restored: InvalidObjectState
// (#2713 review round 2).
type archivedGetter struct {
	*fakeBuckets
	archived []string
}

func (a archivedGetter) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput,
	error) {
	if k := aws.ToString(in.Key); slices.Contains(a.archived, k) {
		a.got = append(a.got, k)
		return nil, &s3types.InvalidObjectState{Message: aws.String("The operation is not valid for the object's storage class"),
			StorageClass: s3types.StorageClassGlacier}
	}
	return a.fakeBuckets.GetObject(ctx, in, opts...)
}

type throttlingLister struct {
	*fakeBuckets
	throttled []string
}

func (r throttlingLister) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (
	*s3.ListObjectsV2Output, error) {
	if where := aws.ToString(in.Bucket) + "/" + aws.ToString(in.Prefix); slices.Contains(r.throttled, where) {
		r.listed = append(r.listed, where)
		return nil, &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate."}
	}
	return r.fakeBuckets.ListObjectsV2(ctx, in, opts...)
}

// TestRefuseRootedSweep_ABaseListingCutShortListsEachRoot pins the #2141
// (c) review's N3. listRootedSweepBase trusted the paginator: a page of the
// listing of /p/uploads/ truncated with no token to go on ended it, so an
// upload whose ID was on a later page had its root never listed, and the
// scuttle went on though that root held its data, which errs low. Such a
// page fails the listing now (checkPageToken), and each root under that
// base is listed alone.
func TestRefuseRootedSweep_ABaseListingCutShortListsEachRoot(t *testing.T) {
	f := &fakeBuckets{pageSize: 100, bodies: map[string]map[string][]byte{"b": {}}}
	for _, id := range []string{"A", "B"} {
		m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: "b", Prefix: "/p", SourcePath: "/src"}
		data, err := m.ToJSON()
		require.NoError(t, err)
		f.bodies["b"]["p/uploads/"+id+"/manifest.json"] = data
		f.put("b", "p/uploads/"+id+"/manifest.json", 1, s3types.ObjectStorageClassStandard, cleanedAt)
		f.put("b", "/p/uploads/"+id+"/data.bin", 1, s3types.ObjectStorageClassStandard, cleanedAt)
	}
	ctx := context.Background()
	before, err := listObjectsUnder(ctx, f, "b", []string{"p/"})
	require.NoError(t, err)
	f.pageSize, f.pages = 1, "no-token"
	_, err = refuseRootedSweep(ctx, f, fakeSweepManifests(f), "b", "p/", maps.Keys(before))
	require.Error(t, err)
	for _, id := range []string{"A", "B"} {
		assert.Contains(t, err.Error(), "upload \""+id+"\", whose manifest records the prefix \"/p\"")
		assert.Contains(t, err.Error(), "s3://b//p/uploads/"+id+"/data.bin")
	}
}

// TestRefuseRootedSweep_ListsEachRootedBaseOnce pins the cost of #2141 (c)'s
// listings. Listing each upload's rooted roots, /p/uploads/<id>/ and
// /p//uploads/<id>/, made a sweep of a prefix with N uploads 2N LISTs more,
// for roots nearly always empty. Each base is listed once now, and only an
// upload found there has its root listed.
//
// #2141 (c) review, I2: under a role whose s3:ListBucket is limited to p/*,
// each base is denied, and each upload's root was listed alone, which the
// same condition denies: 2N+2 LISTs, all denied, before the scuttle's
// warning and in a dry run too. One root under a denied base is listed
// alone now, and when S3 denies that too, every other root there is taken
// as denied. Each upload is still judged by its manifest, one GET each.
//
// #2656 (maintainer decision D1): under that role each upload is refused,
// whatever its manifest records, and the refusal names the grant. The
// listings and GETs are as they were.
func TestRefuseRootedSweep_ListsEachRootedBaseOnce(t *testing.T) {
	const n = 40
	for _, tc := range []struct {
		name   string
		rooted bool // and another tool has an object under /p/uploads/U00/
		scoped bool // under a role whose s3:ListBucket is limited to p/*
		want   []string
	}{
		{name: "nothing rooted", want: []string{"b//p/uploads/", "b//p//uploads/"}},
		{name: "one upload's data at its rooted root", rooted: true,
			want: []string{"b//p/uploads/", "b//p/uploads/U00/", "b//p//uploads/"}},
		{name: "a p/*-scoped role", scoped: true,
			want: []string{"b//p/uploads/", "b//p/uploads/U00/", "b//p//uploads/", "b//p//uploads/U00/"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeBuckets{pageSize: 1000, bodies: map[string]map[string][]byte{"b": {}}}
			var keys []string
			for i := range n {
				id := fmt.Sprintf("U%02d", i)
				// #2656: each names its own chunk, stored, as a genuine
				// upload that records p does.
				own := "uploads/" + id + "/shard-0/chunk-0.tar.zst"
				m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: "b", Prefix: "p", SourcePath: "/src",
					TotalChunks: 1, Chunks: []manifest.ChunkEntry{{S3Key: own, CompressedSize: 1}}}
				data, err := m.ToJSON()
				require.NoError(t, err)
				k := "p/uploads/" + id + "/manifest.json"
				f.bodies["b"][k], keys = data, append(keys, k)
				f.put("b", k, int64(len(data)), s3types.ObjectStorageClassStandard, cleanedAt)
				f.put("b", "p/"+own, 1, s3types.ObjectStorageClassStandard, cleanedAt)
			}
			if tc.rooted {
				f.put("b", "/p/uploads/U00/other-tool.bin", 1, s3types.ObjectStorageClassStandard, cleanedAt)
			}
			var c reconcileClient = f
			if tc.scoped {
				c = rootedDeniedLister{f}
			}
			_, err := refuseRootedSweep(context.Background(), c, fakeSweepManifests(f), "b", "p/", slices.Values(keys))
			switch {
			case tc.scoped:
				require.Error(t, err)
				assert.Contains(t, err.Error(), "upload \"U39\", whose manifest records the prefix \"p\" and names nothing under its "+
					"rooted roots, but no manifest shows what that listing would")
				assert.Contains(t, err.Error(), "(allow s3:ListBucket on the prefix /p/uploads/, to tell)")
			case tc.rooted:
				// #2696: what is there may be U00's own, a file a release from
				// v0.31.0 to v0.43.x stored at uploads/<id>/<path>.
				require.Error(t, err)
				assert.Contains(t, err.Error(), "upload \"U00\", whose manifest records the prefix \"p\" and names nothing under its "+
					"rooted roots, but objects are there")
			default:
				require.NoError(t, err, "each manifest records p, and nothing is under its rooted roots")
			}
			var rooted []string
			for _, l := range f.listed {
				if strings.HasPrefix(l, "b//") {
					rooted = append(rooted, l)
				}
			}
			assert.Equal(t, tc.want, rooted, "the listings of the rooted roots")
			if tc.scoped {
				assert.Len(t, f.got, n, "each upload is judged by its manifest")
			}
		})
	}
}

// fakeSweepManifests is sweepManifests over f's bodies, as
// s3SweepManifests reads S3: a manifest there under an encrypted name stands
// for one sealed under a KMS key, and is read as the plaintext stored,
// unless denied names it: KMS denies its Decrypt. One that isn't there is
// S3's NoSuchKey.
func fakeSweepManifests(f *fakeBuckets, denied ...string) sweepManifests {
	return fakeSweepManifestsDenying(f, denied, nil)
}

// fakeSweepManifestsDenying is fakeSweepManifests, with S3 denying the GET
// of each sealed manifest s3Denied names, as it denies one to a caller with
// no s3:GetObject on it.
func fakeSweepManifestsDenying(f *fakeBuckets, denied, s3Denied []string) sweepManifests {
	read := func(names ...string) func(context.Context, string, uploadAt) (*manifest.Manifest, error) {
		return func(_ context.Context, bucket string, u uploadAt) (*manifest.Manifest, error) {
			for _, lp := range manifest.UploadsPrefixes(u.prefix) {
				for _, name := range names {
					k := lp + u.id + "/" + name
					if slices.Contains(s3Denied, k) {
						return nil, fmt.Errorf("download encrypted manifest s3://%s/%s: %w", bucket, k,
							&smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"})
					}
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
	final := read(manifest.EncryptedManifestFileNameGZ, manifest.EncryptedManifestFileName, manifest.ManifestFileNameGZ,
		manifest.ManifestFileName)
	return sweepManifests{
		// As restore reads one with AllowRelocated: a copy's re-keyed.
		final: func(ctx context.Context, bucket string, u uploadAt) (*manifest.Manifest, string, error) {
			m, err := final(ctx, bucket, u)
			if err != nil || m.UploadID == u.id {
				return m, "", err
			}
			from := m.UploadID
			manifest.RelocateUploadID(m, u.id)
			return m, from, nil
		},
		partial: read(manifest.PartialEncryptedManifestFileNameGZ, manifest.PartialManifestFileNameGZ),
		// #2780: an encrypted manifest by its key, as a plaintext one, bound
		// to id: one KMS won't decrypt, or one that records another upload
		// ID, as the identity binding (CSH-SEC-004) refuses it, fails.
		sealed: func(_ context.Context, key string, data []byte, id string) (*manifest.Manifest, error) {
			if slices.Contains(denied, key) {
				return nil, fmt.Errorf("decrypt %s: %w", key, &smithy.GenericAPIError{Code: "AccessDeniedException",
					Message: "not authorized to perform: kms:Decrypt"})
			}
			plain, ok := bytes.CutPrefix(data, []byte(sealedAs2780))
			if !ok {
				return nil, errors.New("not sealed")
			}
			m, err := manifest.FromJSONAuto(plain)
			if err == nil && m.UploadID != id {
				err = &smithy.GenericAPIError{Code: "InvalidCiphertextException", Message: "sealed for another upload"}
			}
			return m, err
		},
	}
}

// sealedAs2780 starts what sealed2780 stores.
const sealedAs2780 = "sealed:"

// sealed2780 is data as fakeSweepManifestsDenying's sealed reader decrypts
// it, and no plaintext read reads it: an encrypted manifest stored in a
// rooted root, found by its key (#2780).
func sealed2780(data []byte) []byte {
	return append([]byte(sealedAs2780), data...)
}

// gzipped2667 is data gzip-compressed, as a manifest.json.gz is stored.
func gzipped2667(t *testing.T, data []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	_, err := w.Write(data)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return b.Bytes()
}

// TestRefuseRootedSweep_ARootListingCutShortNamesNoScuttle pins the #2774
// review round 2, finding 1. A rooted root of an upload whose manifest
// records p and names nothing there, whose first page shows more objects,
// is listed whole to tell whose they are (rootedRootUnclaimed). When a later
// page of that listing failed, the claim held no object, so none was found
// that may be another upload's or another tool's, and the way on was a
// scuttle of the root, which deletes every object there, those never listed
// too. It names no command that deletes anything there now.
func TestRefuseRootedSweep_ARootListingCutShortNamesNoScuttle(t *testing.T) {
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "p", SourcePath: "/src",
		TotalChunks: 1, Chunks: []manifest.ChunkEntry{{S3Key: "uploads/V/shard-0/chunk-0.tar.zst", CompressedSize: 1}}}
	data, err := m.ToJSON()
	require.NoError(t, err)
	f := &fakeBuckets{pageSize: 100, bodies: map[string]map[string][]byte{"b": {"p/uploads/V/manifest.json": data}}}
	for _, k := range []string{"p/uploads/V/manifest.json", "p/uploads/V/shard-0/chunk-0.tar.zst",
		"/p/uploads/V/shard-0/chunk-0.tar.zst", "/p/uploads/V/shard-0/chunk-1.tar.zst", "/p/uploads/V/shard-0/chunk-2.tar.zst"} {
		f.put("b", k, 1, s3types.ObjectStorageClassStandard, cleanedAt)
	}
	ctx := context.Background()
	before, err := listObjectsUnder(ctx, f, "b", []string{"p/"})
	require.NoError(t, err)
	f.pageSize = 2
	c := &requestLog{fakeBuckets: f, deniedPages: "/p/uploads/V/"}
	_, err = refuseRootedSweep(ctx, c, fakeSweepManifests(f), "b", "p/", maps.Keys(before))
	require.Error(t, err)
	assert.Contains(t, c.log, "LIST /p/uploads/V/ after /p/uploads/V/shard-0/chunk-1.tar.zst", "its second page is asked for")
	assert.Contains(t, err.Error(), "whose objects are there can't be told: the listing of \"s3://b//p/uploads/V/\" failed (")
	for _, w := range unlistedAt("/p/uploads/V/", "/p/uploads/") {
		assert.Contains(t, err.Error(), w)
	}
	assert.NotContains(t, err.Error(), "cargoship scuttle")
	assert.NotContains(t, err.Error(), "cargoship delete")
}
