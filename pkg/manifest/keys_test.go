package manifest

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestUploadKeyNormalizesThePrefix(t *testing.T) {
	for _, tc := range []struct{ prefix, want, legacy string }{
		{"", "uploads/u/manifest.json.gz", "/uploads/u/manifest.json.gz"},
		{"/", "uploads/u/manifest.json.gz", "/uploads/u/manifest.json.gz"},
		{"p", "p/uploads/u/manifest.json.gz", "p//uploads/u/manifest.json.gz"},
		{"p/", "p/uploads/u/manifest.json.gz", "p//uploads/u/manifest.json.gz"},
		{"/p/q/", "p/q/uploads/u/manifest.json.gz", "p/q//uploads/u/manifest.json.gz"},
	} {
		if got := UploadKey(tc.prefix, "u", ManifestFileNameGZ); got != tc.want {
			t.Errorf("UploadKey(%q) = %q, want %q", tc.prefix, got, tc.want)
		}
		if got := uploadKeyCandidates(tc.prefix, "u", ManifestFileNameGZ); !slices.Equal(got, []string{tc.want, tc.legacy}) {
			t.Errorf("uploadKeyCandidates(%q) = %q, want [%q %q]", tc.prefix, got, tc.want, tc.legacy)
		}
	}
}

func TestManifestObjectKeysCoversEveryName(t *testing.T) {
	keys := ManifestObjectKeys("", "u")
	for _, want := range []string{
		"uploads/u/manifest.json.gz", "uploads/u/manifest.json",
		"uploads/u/manifest.encrypted.json.gz", "uploads/u/manifest.encrypted.json",
		"/uploads/u/manifest.json.gz", "/uploads/u/manifest.encrypted.json.gz",
	} {
		if !slices.Contains(keys, want) {
			t.Errorf("ManifestObjectKeys lacks %q: %q", want, keys)
		}
	}
	if len(keys) != 8 {
		t.Errorf("want 4 names x 2 locations, got %d: %q", len(keys), keys)
	}
}

func TestUploadIDFromKey(t *testing.T) {
	for _, tc := range []struct {
		listPrefix, key, id, name string
		ok                        bool
	}{
		{"uploads/", "uploads/u1/manifest.json.gz", "u1", "manifest.json.gz", true},
		{"team/uploads/uploads/", "team/uploads/uploads/u2/manifest.json", "u2", "manifest.json", true},
		{"p/uploads/", "p/uploads/u3/files/sub/manifest.json.gz", "u3", "files/sub/manifest.json.gz", true},
		{"p/uploads/", "q/uploads/u4/manifest.json.gz", "", "", false},
		{"p/uploads/", "p/uploads/u5", "", "", false},
		{"p/uploads/", "p/uploads//manifest.json.gz", "", "", false},
	} {
		id, name, ok := UploadIDFromKey(tc.listPrefix, tc.key)
		if id != tc.id || name != tc.name || ok != tc.ok {
			t.Errorf("UploadIDFromKey(%q, %q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.listPrefix, tc.key, id, name, ok, tc.id, tc.name, tc.ok)
		}
	}
}

func TestHasUnreachableLegacyChunks(t *testing.T) {
	chunked := []ChunkEntry{{S3Key: "uploads/u/shard-0/chunk-0.tar.zst"}}
	for _, tc := range []struct {
		name string
		m    *Manifest
		want bool
	}{
		{"nil", nil, false},
		{"normalized chunked", &Manifest{Prefix: "p", Chunks: chunked}, false},
		{"root chunked", &Manifest{Prefix: "", Chunks: chunked}, false},
		{"trailing-slash chunked", &Manifest{Prefix: "p/", Chunks: chunked}, true},
		{"leading-slash chunked", &Manifest{Prefix: "/p", Chunks: chunked}, true},
		{"trailing-slash direct", &Manifest{Prefix: "p/"}, false},
	} {
		if got := HasUnreachableLegacyChunks(tc.m); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestRelocateUploadID pins the re-rooting of #1426: every key a copy's
// manifest names under the recorded upload, in each of the shapes S3Key takes,
// is re-rooted at the upload it is stored as; a key outside it is left alone.
func TestRelocateUploadID(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, key, want string
	}{
		{"prefix-relative", "p", "uploads/A/shard-0/chunk-0.tar.zst", "p/uploads/B/shard-0/chunk-0.tar.zst"},
		{"prefix-scoped", "p", "p/uploads/A/shard-0/chunk-0.tar.zst", "p/uploads/B/shard-0/chunk-0.tar.zst"},
		{"URL (pre-v0.16)", "p", "http://127.0.0.1:9000/bkt/p/uploads/A/shard-0/chunk-0.tar.zst", "p/uploads/B/shard-0/chunk-0.tar.zst"},
		{"bucket-qualified", "p", "bkt/p/uploads/A/shard-0/chunk-0.tar.zst", "p/uploads/B/shard-0/chunk-0.tar.zst"},
		{"bucket root", "", "uploads/A/files/a.txt", "uploads/B/files/a.txt"},
		{"slashed prefix", "p/", "uploads/A/shard-0/chunk-0.tar.zst", "p/uploads/B/shard-0/chunk-0.tar.zst"},
		{"another upload's object", "p", "uploads/A0/shard-0/chunk-0.tar.zst", "uploads/A0/shard-0/chunk-0.tar.zst"},
		{"legacy direct object", "p", "p/data.bin", "p/data.bin"},
		{"empty", "p", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Manifest{
				UploadID: "A", Bucket: "bkt", Prefix: tc.prefix,
				Chunks: []ChunkEntry{{S3Key: tc.key}},
				Files:  []FileEntry{{S3Key: tc.key, OriginalS3Key: tc.key}},
				Shards: []ShardEntry{{Prefix: tc.key, ChunkKeys: []string{tc.key}}},
			}
			RelocateUploadID(m, "B")
			if m.UploadID != "B" {
				t.Errorf("UploadID = %q, want B", m.UploadID)
			}
			for what, got := range map[string]string{
				"chunk": m.Chunks[0].S3Key, "file": m.Files[0].S3Key, "original": m.Files[0].OriginalS3Key,
				"shard prefix": m.Shards[0].Prefix, "shard chunk key": m.Shards[0].ChunkKeys[0],
			} {
				if got != tc.want {
					t.Errorf("%s key = %q, want %q", what, got, tc.want)
				}
			}
			// A re-rooted key resolves, where the copy is read, to the copy's object.
			if tc.want != tc.key {
				if got := ResolveObjectKeyAt(m.Prefix, tc.prefix, m.Bucket, m.Chunks[0].S3Key); got != tc.want {
					t.Errorf("resolves to %q, want %q", got, tc.want)
				}
			}
		})
	}
}

// TestDownloadOptions_RefusesAnotherUploadID pins the error #1426 returns:
// it names both upload IDs and is ErrUploadIDMismatch.
func TestDownloadOptions_RefusesAnotherUploadID(t *testing.T) {
	err := checkUploadID(&Manifest{UploadID: "A"}, "B", "s3://bkt/p/uploads/B/manifest.json.gz")
	if !errors.Is(err, ErrUploadIDMismatch) {
		t.Fatalf("err = %v, want ErrUploadIDMismatch", err)
	}
	for _, s := range []string{"upload B", "records upload ID A", "s3://bkt/p/uploads/B/manifest.json.gz"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("err %q does not say %q", err, s)
		}
	}
	if err := checkUploadID(&Manifest{UploadID: "B"}, "B", ""); err != nil {
		t.Errorf("a manifest recording its own upload ID was refused: %v", err)
	}
}
