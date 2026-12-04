package manifestcache

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestLoad_TellsAnEntryANewerCargoshipWrote pins #1582: Load and LoadIdentity
// report an entry a newer cargoship wrote, a newer schema or a manifest
// needing a format feature this build doesn't know, as
// ErrWrittenByNewerCargoship, which a caller must not answer with a full sync.
// Every other refusal (corrupt, an older schema, another destination's) is
// not one, and still means a full sync. Load refuses an expired entry for its
// age first; LoadIdentity, which skips the age, still finds it too new.
func TestLoad_TellsAnEntryANewerCargoshipWrote(t *testing.T) {
	future := func(e *Entry) {
		m := testManifest()
		m.Version, m.RequiredFeatures = "2.3", []string{"cargoship-test-future-layout-1582"}
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		e.Manifest, e.ManifestSHA256, e.CargoshipVersion = raw, sha256Hex(raw), "0.99.0"
	}
	expired := func(e *Entry) { e.CachedAt = time.Now().UTC().Add(-DefaultMaxAge - time.Hour) }
	for _, tc := range []struct {
		name               string
		mutate             func(*Entry)
		loadNewer, idNewer bool
		want               string // in LoadIdentity's error
	}{
		{"its manifest needs an unknown feature", future, true, true,
			`written by a newer cargoship (0.99.0): this archive needs a newer cargoship: its manifest requires the format feature(s) "cargoship-test-future-layout-1582"`},
		{"its manifest is a newer major format version", func(e *Entry) {
			m := testManifest()
			m.Version = "3.0"
			raw, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			e.Manifest, e.ManifestSHA256 = raw, sha256Hex(raw)
		}, true, true, "written by a newer cargoship: this archive needs a newer cargoship: manifest format version 3.0 is newer than this cargoship reads (2.x)"},
		{"its schema is newer", func(e *Entry) { e.SchemaVersion = SchemaVersion + 1 }, true, true,
			"written by a newer cargoship: its schema 3 is newer than this cargoship's 2"},
		{"expired, and its manifest needs an unknown feature", func(e *Entry) { future(e); expired(e) }, false, true,
			"this archive needs a newer cargoship"},
		{"its schema is older", func(e *Entry) { e.SchemaVersion = SchemaVersion - 1 }, false, false, "entry schema 1, want 2"},
		{"corrupt", func(e *Entry) { e.ManifestSHA256 = "cargoship-test-not-the-digest" }, false, false, "checksum mismatch"},
		{"corrupt, and its manifest needs an unknown feature", func(e *Entry) {
			future(e)
			e.ManifestSHA256 = "cargoship-test-not-the-digest"
		}, false, false, "checksum mismatch"},
		{"another destination's", func(e *Entry) { e.Key.WriterID = "cargoship-test-other" }, false, false, "different destination"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			k := testKey()
			writeRawEntry(t, s, k, tc.mutate)
			_, loadErr := s.Load(k, 0)
			_, idErr := s.LoadIdentity(k)
			if loadErr == nil || idErr == nil {
				t.Fatalf("an entry was accepted: Load %v, LoadIdentity %v", loadErr, idErr)
			}
			if got := errors.Is(loadErr, ErrWrittenByNewerCargoship); got != tc.loadNewer {
				t.Errorf("Load: errors.Is(%q, ErrWrittenByNewerCargoship) = %v, want %v", loadErr, got, tc.loadNewer)
			}
			if got := errors.Is(idErr, ErrWrittenByNewerCargoship); got != tc.idNewer {
				t.Errorf("LoadIdentity: errors.Is(%q, ErrWrittenByNewerCargoship) = %v, want %v", idErr, got, tc.idNewer)
			}
			if !strings.Contains(idErr.Error(), tc.want) {
				t.Errorf("LoadIdentity: error %q doesn't say %q", idErr, tc.want)
			}
		})
	}
}
