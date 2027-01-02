package manifestcache

import (
	"errors"
	"os"
	"testing"
	"time"
)

// keysAsWrittenAndAbsolute are the key an agent before v0.52.0 gave the
// entry of a watch path given relative, "data", and the key one now gives it,
// by its absolute path (#1939).
func keysAsWrittenAndAbsolute() (asWritten, abs Key) {
	abs = testKey()
	asWritten = abs
	asWritten.SourcePath = "data"
	return asWritten, abs
}

// TestAdopt_MovesTheEntryOnce pins #1939: the entry under the key as written
// is moved to the absolute key, with its manifest, its record of the chain,
// and its age, so it is trusted for no longer than it was.
func TestAdopt_MovesTheEntryOnce(t *testing.T) {
	s := newTestStore(t)
	from, to := keysAsWrittenAndAbsolute()
	cachedAt := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	writeRawEntry(t, s, from, func(e *Entry) {
		e.CachedAt = cachedAt
		e.CargoshipVersion = "0.51.1"
		e.Chain = []string{e.UploadID}
	})

	moved, err := s.Adopt(from, to)
	if err != nil || !moved {
		t.Fatalf("Adopt = %v, %v; want the entry moved", moved, err)
	}
	m, err := s.Load(to, 0)
	if err != nil {
		t.Fatalf("Load under the absolute key: %v", err)
	}
	if want := testManifest(); m.UploadID != want.UploadID || m.DatasetID != want.DatasetID || len(m.Files) != len(want.Files) {
		t.Errorf("Load = %+v, want the manifest the entry held", m)
	}
	e, err := s.entry(to)
	if err != nil {
		t.Fatalf("entry: %v", err)
	}
	if !e.CachedAt.Equal(cachedAt) || e.CargoshipVersion != "0.51.1" || len(e.Chain) != 1 {
		t.Errorf("entry = cached %v by %q, chain %v; want it as it was", e.CachedAt, e.CargoshipVersion, e.Chain)
	}
	if _, err := s.Load(from, 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("Load under the key as written = %v, want ErrNotFound: the entry is moved, not copied", err)
	}
	if _, err := s.Load(to, time.Hour); !errors.Is(err, ErrExpired) {
		t.Errorf("Load with a limit below its age = %v, want ErrExpired: the move doesn't make it newer", err)
	}

	moved, err = s.Adopt(from, to)
	if err != nil || moved {
		t.Errorf("a second Adopt = %v, %v; want nothing to move", moved, err)
	}
}

// TestAdopt_NeverReplacesAnEntry pins #1939: an entry already under the
// absolute key is a cycle's since, and the newer record. Adopt leaves both.
func TestAdopt_NeverReplacesAnEntry(t *testing.T) {
	s := newTestStore(t)
	from, to := keysAsWrittenAndAbsolute()
	writeRawEntry(t, s, from, func(e *Entry) { e.UploadID = "as-written" })
	writeRawEntry(t, s, to, func(e *Entry) { e.UploadID = "absolute" })

	moved, err := s.Adopt(from, to)
	if err != nil || moved {
		t.Fatalf("Adopt = %v, %v; want nothing moved", moved, err)
	}
	for k, want := range map[Key]string{from: "as-written", to: "absolute"} {
		if e, err := s.entry(k); err != nil || e.UploadID != want {
			t.Errorf("entry %q = %q, %v; want %q, as it was", k.SourcePath, e.UploadID, err, want)
		}
	}
}

// TestAdopt_RefusesAFileThatIsntTheEntry pins #1939: a file under the key as
// written that isn't an entry for it, as a hand edit leaves, is left where it
// is, and named, since Adopt would otherwise make it the entry of the key it
// gives it.
func TestAdopt_RefusesAFileThatIsntTheEntry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(t *testing.T, s *Store, from Key)
	}{
		{"another key", func(t *testing.T, s *Store, from Key) {
			writeRawEntry(t, s, from, func(e *Entry) { e.Key.WriterID = "someone-else" })
		}},
		{"not JSON", func(t *testing.T, s *Store, from Key) {
			if err := os.WriteFile(s.EntryPath(from), []byte("{truncated"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"no key", func(t *testing.T, s *Store, from Key) {
			// #3166: with the format floor, so Adopt reads it as far as its key.
			if err := os.WriteFile(s.EntryPath(from), []byte(`{"format_floor":"v0.58","schema_version":2}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			from, to := keysAsWrittenAndAbsolute()
			tc.write(t, s, from)
			before, err := os.ReadFile(s.EntryPath(from))
			if err != nil {
				t.Fatal(err)
			}

			moved, err := s.Adopt(from, to)
			if !errors.Is(err, ErrNotAnEntry) || moved {
				t.Fatalf("Adopt = %v, %v; want ErrNotAnEntry", moved, err)
			}
			if _, err := os.Stat(s.EntryPath(to)); !os.IsNotExist(err) {
				t.Errorf("an entry was installed under the absolute key: %v", err)
			}
			if after, err := os.ReadFile(s.EntryPath(from)); err != nil || string(after) != string(before) {
				t.Errorf("the file under the key as written = %q, %v; want it left as it was", after, err)
			}
		})
	}
}

// TestAdopt_NothingToMove pins #1939: no entry under the key as written, or
// the two keys alike, moves nothing.
func TestAdopt_NothingToMove(t *testing.T) {
	s := newTestStore(t)
	from, to := keysAsWrittenAndAbsolute()
	if moved, err := s.Adopt(from, to); err != nil || moved {
		t.Errorf("Adopt with no entry = %v, %v", moved, err)
	}
	writeRawEntry(t, s, to, nil)
	if moved, err := s.Adopt(to, to); err != nil || moved {
		t.Errorf("Adopt of a key to itself = %v, %v", moved, err)
	}
	if _, err := s.Load(to, 0); err != nil {
		t.Errorf("the entry is still there: %v", err)
	}
}
