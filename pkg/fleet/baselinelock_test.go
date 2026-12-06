package fleet

import (
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// TestBaselineStore_Lock pins #1614 item 5 (b): one lock per writer and
// control location, refused to a second holder with the first one's pid, and
// free again once released. A flock and a LockFileEx lock both belong to the
// open file, so a second open in this process stands in for a second agent,
// on Linux, macOS and Windows alike.
func TestBaselineStore_Lock(t *testing.T) {
	s, err := NewBaselineStore(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	c1 := ControlLocation("bucket", ControlPrefix("nas", "w1"))
	c2 := ControlLocation("bucket", ControlPrefix("other", "w1"))

	held, err := s.Lock(c1, "w1")
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	defer func() { _ = held.Close() }()

	_, err = s.Lock(c1, "w1")
	var locked *BaselineLockedError
	if !errors.As(err, &locked) {
		t.Fatalf("second Lock = %v, want a BaselineLockedError", err)
	}
	if locked.PID != os.Getpid() || locked.Path != s.LockPath(c1, "w1") {
		t.Errorf("locked = %+v, want pid %d and path %s", locked, os.Getpid(), s.LockPath(c1, "w1"))
	}
	for _, want := range []string{"pid", "w1", c1, s.LockPath(c1, "w1")} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q doesn't name %q", err, want)
		}
	}

	// Another writer, or the same one at another control location, has its own lock.
	for _, other := range []struct{ control, writer string }{{c1, "w2"}, {c2, "w1"}} {
		l, err := s.Lock(other.control, other.writer)
		if err != nil {
			t.Errorf("Lock(%s, %s): %v, want its own lock", other.control, other.writer, err)
			continue
		}
		_ = l.Close()
	}

	if err := held.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	again, err := s.Lock(c1, "w1")
	if err != nil {
		t.Fatalf("Lock after Close: %v", err)
	}
	_ = again.Close()
}

// TestBaselineStore_LockUnwritable: a baseline directory that can't be
// written gives ErrBaselineDirUnwritable when there is no lock file to open,
// as Save can't write there either (#1419 refuses the config then). A lock
// file that can't be written is still locked, opened for reading.
func TestBaselineStore_LockUnwritable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a read-only mode doesn't stop file creation or writes on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can write whatever the mode")
	}
	control := ControlLocation("bucket", ControlPrefix("nas", "w1"))

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil { // #nosec G302 -- the test needs a directory it can't write
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) // #nosec G302 -- restores the test's own directory
	s, _ := NewBaselineStore(dir)
	if _, err := s.Lock(control, "w1"); !errors.Is(err, ErrBaselineDirUnwritable) {
		t.Errorf("Lock in a read-only directory = %v, want ErrBaselineDirUnwritable", err)
	}
	s, _ = NewBaselineStore(filepath.Join(dir, "missing"))
	if _, err := s.Lock(control, "w1"); !errors.Is(err, ErrBaselineDirUnwritable) {
		t.Errorf("Lock under a read-only directory = %v, want ErrBaselineDirUnwritable", err)
	}

	s, _ = NewBaselineStore(t.TempDir())
	first, err := s.Lock(control, "w1")
	if err != nil {
		t.Fatal(err)
	}
	_ = first.Close()
	if err := os.Chmod(s.LockPath(control, "w1"), 0o400); err != nil {
		t.Fatal(err)
	}
	held, err := s.Lock(control, "w1")
	if err != nil {
		t.Fatalf("Lock on a read-only lock file = %v, want it locked for reading", err)
	}
	defer func() { _ = held.Close() }()
	var locked *BaselineLockedError
	if _, err := s.Lock(control, "w1"); !errors.As(err, &locked) {
		t.Errorf("second Lock on a read-only lock file = %v, want a BaselineLockedError", err)
	}
}

// TestBaselineLockedError_UnknownPID: a lock file that names no process (the
// holder hasn't written it yet) still gives a refusal, without a pid.
func TestBaselineLockedError_UnknownPID(t *testing.T) {
	e := &BaselineLockedError{Path: "/x/a.lock", WriterID: "w1", Control: "s3://b/fleet/w1/"}
	if got := e.Error(); strings.Contains(got, "pid") || !strings.Contains(got, "another process holds") {
		t.Errorf("Error() = %q", got)
	}
	dir := t.TempDir()
	for name, body := range map[string]string{"empty": "", "junk": "x\n", "negative": "-4\n"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if pid := lockHolder(path); pid != 0 {
			t.Errorf("lockHolder(%s) = %d, want 0", name, pid)
		}
	}
	if pid := lockHolder(filepath.Join(dir, "missing")); pid != 0 {
		t.Errorf("lockHolder(missing) = %d, want 0", pid)
	}
}

// TestBaselineStore_SaveKeepsANewerBaseline pins #1614 item 5 (a) at the
// store: a verified baseline of a higher version isn't replaced. One that no
// longer verifies (a rotated key) is, as the caller already decided what it
// records.
func TestBaselineStore_SaveKeepsANewerBaseline(t *testing.T) {
	privPEM, pubPEM, _ := GenerateConfigKeypair()
	priv, _ := LoadConfigPrivateKey(privPEM)
	pub, _ := LoadConfigPublicKey(pubPEM)
	oldPEM, _, _ := GenerateConfigKeypair()
	oldPriv, _ := LoadConfigPrivateKey(oldPEM)
	control := ControlLocation("bucket", ControlPrefix("nas", "w1"))
	baseline := func(version int, key ed25519.PrivateKey) Baseline {
		raw := []byte("id: box\nversion: " + strconv.Itoa(version) + "\n")
		return Baseline{Control: control, WriterID: "w1", Version: version, Config: raw, Signature: SignBoundConfig(key, raw, "w1", control)}
	}
	s, _ := NewBaselineStore(t.TempDir())

	if err := s.Save(baseline(6, priv), pub); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(baseline(5, priv), pub); !errors.Is(err, ErrBaselineSuperseded) || !strings.Contains(err.Error(), "version 6") {
		t.Errorf("Save(5) over 6 = %v, want ErrBaselineSuperseded naming version 6", err)
	}
	if b, err := s.Load(control, "w1", pub); err != nil || b.Version != 6 {
		t.Errorf("Load = %+v, %v, want version 6 kept", b, err)
	}

	// Signed by a rotated key: it no longer verifies, so it doesn't block.
	if err := s.Save(baseline(8, oldPriv), pub); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(baseline(7, priv), pub); err != nil {
		t.Errorf("Save(7) over an unverified 8 = %v, want it saved", err)
	}
}
