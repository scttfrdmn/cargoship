package manifestcache

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestLoadIdentity_OlderSchemaNamesTheDataset pins #1586: once SchemaVersion
// is bumped, every entry on disk is at an older schema. Load refuses one for
// the delta, so the writer uploads a full version, but LoadIdentity refused it
// too, so a write-only writer, whose entry is its only record of the dataset,
// started a new one. LoadIdentity now reads the dataset identity from it, and
// nothing else: no files, no upload ID. An entry whose identity can't be read,
// or that fails the checks every entry gets, still names nothing. A newer
// schema still refuses (#1582).
func TestLoadIdentity_OlderSchemaNamesTheDataset(t *testing.T) {
	older := func(e *Entry) { e.SchemaVersion = SchemaVersion - 1 }
	withManifest := func(raw string) func(*Entry) {
		return func(e *Entry) {
			older(e)
			e.Manifest, e.ManifestSHA256 = json.RawMessage(raw), sha256Hex([]byte(raw))
		}
	}

	t.Run("it names the dataset, and only that", func(t *testing.T) {
		s := newTestStore(t)
		k := testKey()
		writeRawEntry(t, s, k, func(e *Entry) { older(e); e.CachedAt = time.Now().UTC().Add(-DefaultMaxAge - time.Hour) })
		if _, err := s.Load(k, 0); err == nil || !strings.Contains(err.Error(), "entry schema 1, want 2") ||
			errors.Is(err, ErrWrittenByNewerCargoship) {
			t.Fatalf("Load: err = %v, want the older schema refused for the delta, and not as newer", err)
		}
		id, err := s.LoadIdentity(k)
		if err != nil {
			t.Fatalf("LoadIdentity: %v; the full sync would start a new dataset", err)
		}
		want := testManifest()
		if id.DatasetID != want.DatasetID || id.VersionOrdinal != want.VersionOrdinal {
			t.Errorf("identity = %s v%d, want %s v%d", id.DatasetID, id.VersionOrdinal, want.DatasetID, want.VersionOrdinal)
		}
		if len(id.Files) != 0 || id.UploadID != "" || id.SourcePath != "" {
			t.Errorf("an older entry gave more than its identity: %d files, upload %q, source %q", len(id.Files), id.UploadID, id.SourcePath)
		}
	})

	for _, tc := range []struct {
		name   string
		mutate func(*Entry)
		want   string // in LoadIdentity's error, if set
	}{
		{"no dataset_id", withManifest(`{"version_ordinal":4}`), "entry schema 1, want 2"},
		{"an empty dataset_id", withManifest(`{"dataset_id":"","version_ordinal":4}`), "entry schema 1, want 2"},
		{"no version_ordinal", withManifest(`{"dataset_id":"ds"}`), "entry schema 1, want 2"},
		{"a version_ordinal that isn't a number", withManifest(`{"dataset_id":"ds","version_ordinal":"4"}`), "entry schema 1, want 2"},
		{"a dataset_id that isn't a string", withManifest(`{"dataset_id":7,"version_ordinal":4}`), "entry schema 1, want 2"},
		{"a manifest that isn't an object", withManifest(`["ds",4]`), "entry schema 1, want 2"},
		{"a digest that doesn't match", func(e *Entry) { older(e); e.ManifestSHA256 = "cargoship-test-not-the-digest" }, ""},
		{"another destination's key", func(e *Entry) { older(e); e.Key.WriterID = "cargoship-test-other" }, ""},
	} {
		t.Run("an older entry with "+tc.name+" names nothing", func(t *testing.T) {
			s := newTestStore(t)
			k := testKey()
			writeRawEntry(t, s, k, tc.mutate)
			id, err := s.LoadIdentity(k)
			if err == nil {
				t.Fatalf("LoadIdentity named %s v%d", id.DatasetID, id.VersionOrdinal)
			}
			if tc.want != "" && !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q doesn't say %q", err, tc.want)
			}
			if errors.Is(err, ErrWrittenByNewerCargoship) {
				t.Errorf("an older entry was called newer: %v", err)
			}
		})
	}

	t.Run("a newer schema still refuses", func(t *testing.T) {
		s := newTestStore(t)
		k := testKey()
		writeRawEntry(t, s, k, func(e *Entry) { e.SchemaVersion = SchemaVersion + 1 })
		if _, err := s.LoadIdentity(k); !errors.Is(err, ErrWrittenByNewerCargoship) {
			t.Fatalf("LoadIdentity: err = %v, want ErrWrittenByNewerCargoship", err)
		}
	})
}
