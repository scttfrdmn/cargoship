package manifest

import (
	"slices"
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
