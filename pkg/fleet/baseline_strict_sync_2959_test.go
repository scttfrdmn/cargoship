package fleet

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/internal/fsync"
)

// TestBaselineStore_AnUnsupportedFileSyncStillFailsTheSave pins the
// baseline's file sync as v0.55.0 had it: any error syncing the temp file
// failed the save. #2960 let Ops.SyncFile take EINVAL, ENOTSUP, EOPNOTSUPP
// and ENOSYS as success, which the sites that made no sync needed, but the
// baseline is the fleet's reference for scope widenings and rollbacks, so a
// filesystem that can't sync it still fails the save, and the baseline
// before it stays.
func TestBaselineStore_AnUnsupportedFileSyncStillFailsTheSave(t *testing.T) {
	privPEM, pubPEM, err := GenerateConfigKeypair()
	if err != nil {
		t.Fatal(err)
	}
	priv, _ := LoadConfigPrivateKey(privPEM)
	pub, _ := LoadConfigPublicKey(pubPEM)
	control := ControlLocation("bucket", ControlPrefix("nas", "w1"))
	baseline := func(version int) Baseline {
		raw := []byte(fmt.Sprintf("id: box\nversion: %d\n", version))
		return Baseline{Control: control, WriterID: "w1", Version: version, Config: raw,
			Signature: SignBoundConfig(priv, raw, "w1", control), AdoptedAt: time.Now().UTC()}
	}
	for _, errno := range []syscall.Errno{syscall.EINVAL, syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.ENOSYS} {
		t.Run(errno.Error(), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "state")
			s, err := NewBaselineStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Save(baseline(4), pub); err != nil {
				t.Fatalf("Save version 4: %v", err)
			}
			s.fsync = fsync.Ops{File: func(*os.File) error { return errno }}
			if err := s.Save(baseline(5), pub); !errors.Is(err, errno) {
				t.Errorf("Save version 5 with a file sync answering %v = %v, want it to fail with it", errno, err)
			}
			got, err := s.Load(control, "w1", pub)
			if err != nil || got.Version != 4 {
				t.Errorf("Load = version %d, %v; want version 4, the baseline before it, kept", got.Version, err)
			}
			if left, _ := filepath.Glob(filepath.Join(dir, ".baseline-*.tmp")); len(left) > 0 {
				t.Errorf("temp files left: %v", left)
			}
		})
	}
}
