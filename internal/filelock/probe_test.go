package filelock

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestProbe pins #3155 review, round 4: Probe tells a held lock from a free
// one as TryLock finds it, and creates, writes and removes nothing.
func TestProbe(t *testing.T) {
	const left = "host=elsewhere pid=4242 started=2026-12-30T10:00:00Z\n"
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, path string) // what is at path before the look
		held  bool
		pid   int // the holder's, as the lock file records it
	}{
		{name: "no lock file", setup: func(*testing.T, string) {}},
		{name: "a lock file a crashed holder left", setup: func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte(left), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		// #3155 review, round 5: as a holder that crashed between creating
		// its lock file and writing its record leaves it.
		{name: "an empty lock file a crashed holder left", setup: func(t *testing.T, path string) {
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a held lock file that records no holder yet", held: true, setup: func(t *testing.T, path string) {
			l, err := TryLock(path, testOptions)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = l.Close() })
			if err := l.f.Truncate(0); err != nil { // as between the holder's lock and its record
				t.Fatal(err)
			}
		}},
		{name: "a held lock", held: true, pid: os.Getpid(), setup: func(t *testing.T, path string) {
			l, err := TryLock(path, testOptions)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = l.Close() })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "a.lock")
			tc.setup(t, path)
			before, beforeErr := os.ReadFile(path)
			held, err := Probe(path, testOptions)
			if err != nil {
				t.Fatalf("Probe: %v", err)
			}
			if (held != nil) != tc.held {
				t.Fatalf("Probe = %+v, want held %v", held, tc.held)
			}
			if held != nil && held.Holder.PID != tc.pid {
				t.Errorf("holder pid = %d, want %d", held.Holder.PID, tc.pid)
			}
			after, afterErr := os.ReadFile(path)
			if string(after) != string(before) || errors.Is(afterErr, os.ErrNotExist) != errors.Is(beforeErr, os.ErrNotExist) {
				t.Errorf("Probe changed what is at the path: %q (%v), was %q (%v)", after, afterErr, before, beforeErr)
			}
		})
	}
}

// TestProbe_RefusesWhatTryLockRefuses: a symbolic link at the lock path is
// refused, not followed, as TryLock refuses it.
func TestProbe_RefusesWhatTryLockRefuses(t *testing.T) {
	dir := t.TempDir()
	path, target := filepath.Join(dir, "a.lock"), filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("can't make a symbolic link here: %v", err)
	}
	if _, err := Probe(path, testOptions); !errors.Is(err, ErrNotRegular) {
		t.Errorf("Probe of a symbolic link = %v, want ErrNotRegular", err)
	}
}
