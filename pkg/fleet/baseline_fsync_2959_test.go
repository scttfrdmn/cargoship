package fleet

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/internal/fsync"
	"github.com/scttfrdmn/cargoship/internal/fsync/fsynctest"
)

// TestBaselineStore_SaveFsyncsBeforeAndAfterTheRename pins #2959 for the
// writer's config baseline: Save synced the temp file but not the directory
// after the rename, so a power loss could bring back the baseline before it,
// and the writer then took the config it had just adopted for a new one. The
// directory is synced after the rename now, and a failed sync of either
// fails the save.
func TestBaselineStore_SaveFsyncsBeforeAndAfterTheRename(t *testing.T) {
	privPEM, pubPEM, err := GenerateConfigKeypair()
	if err != nil {
		t.Fatal(err)
	}
	priv, _ := LoadConfigPrivateKey(privPEM)
	pub, _ := LoadConfigPublicKey(pubPEM)
	baseline := func(writer string) Baseline {
		control := ControlLocation("bucket", ControlPrefix("nas", writer))
		raw := []byte("id: box\nversion: 4\n")
		return Baseline{Control: control, WriterID: writer, Version: 4, Config: raw,
			Signature: SignBoundConfig(priv, raw, writer, control), AdoptedAt: time.Now().UTC()}
	}
	s, err := NewBaselineStore(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	b := baseline("w1")
	r, ops := fsynctest.Watch(t, s.Path(b.Control, b.WriterID))
	s.fsync = ops
	if err := s.Save(b, pub); err != nil {
		t.Fatalf("Save: %v", err)
	}
	r.Check()

	boom := errors.New("injected fsync failure")
	b2 := baseline("w2")
	s.fsync = fsync.Ops{File: func(*os.File) error { return boom }}
	if err := s.Save(b2, pub); !errors.Is(err, boom) {
		t.Fatalf("Save with a failed file sync = %v, want it to fail with it", err)
	}
	if _, err := os.Stat(s.Path(b2.Control, b2.WriterID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a temp file that wasn't synced is renamed into place (stat: %v)", err)
	}
	// #2960 review round 2: once the baseline is renamed into place, a
	// directory sync that fails doesn't fail the save.
	s.fsync = fsync.Ops{Dir: func(string) error { return boom }}
	if err := s.Save(b2, pub); err != nil {
		t.Fatalf("Save with a directory sync that fails after the rename = %v, want no error", err)
	}
	if got, err := s.Load(b2.Control, b2.WriterID, pub); err != nil || got.Version != b2.Version {
		t.Errorf("Load = %+v, %v; want the baseline saved", got, err)
	}
}
