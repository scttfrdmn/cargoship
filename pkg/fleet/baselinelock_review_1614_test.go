package fleet

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// lockWithin runs s.Lock, failing the test if it hasn't returned in 10s: a
// lock file that is a FIFO could block the open.
func lockWithin(t *testing.T, s *BaselineStore, control, writerID string) (*BaselineLock, error) {
	t.Helper()
	type result struct {
		l   *BaselineLock
		err error
	}
	done := make(chan result, 1)
	go func() {
		l, err := s.Lock(control, writerID)
		done <- result{l, err}
	}()
	select {
	case r := <-done:
		return r.l, r.err
	case <-time.After(10 * time.Second):
		// Release a lock the blocked Lock takes after the test has failed.
		t.Cleanup(func() {
			select {
			case r := <-done:
				_ = r.l.Close()
			default:
			}
		})
		t.Fatal("Lock didn't return within 10s")
		return nil, nil
	}
}

// TestBaselineStore_LockRefusesWhatIsntARegularFile pins review round 2 of
// #1614: the lock file was opened following a symbolic link and then
// truncated and written, so a link planted at the lock path had the agent
// truncate whatever it named, or create it, and a directory was "locked".
// Lock now refuses anything at the lock path that isn't a regular file, and
// leaves it as it is.
func TestBaselineStore_LockRefusesWhatIsntARegularFile(t *testing.T) {
	control := ControlLocation("bucket", ControlPrefix("nas", "w1"))
	const precious = "precious data\n"
	tests := []struct {
		name  string
		plant func(t *testing.T, lockPath, dir string) (check func(t *testing.T))
	}{
		{"a symbolic link to a file", func(t *testing.T, lockPath, dir string) func(*testing.T) {
			target := filepath.Join(dir, "target")
			if err := os.WriteFile(target, []byte(precious), 0o600); err != nil {
				t.Fatal(err)
			}
			symlinkOrSkip(t, target, lockPath)
			return func(t *testing.T) {
				if b, err := os.ReadFile(target); err != nil || string(b) != precious { // #nosec G304 -- the test's own file
					t.Errorf("the link's target = %q, %v; want it unchanged", b, err)
				}
			}
		}},
		{"a symbolic link to nothing", func(t *testing.T, lockPath, dir string) func(*testing.T) {
			target := filepath.Join(dir, "missing")
			symlinkOrSkip(t, target, lockPath)
			return func(t *testing.T) {
				if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("Lstat(the link's target) = %v; want it not created", err)
				}
			}
		}},
		// The #1719 follow-up: a hard link is a regular file, and opening it
		// without following a symbolic link opens it all the same.
		{"a hard link to a file", func(t *testing.T, lockPath, dir string) func(*testing.T) {
			target := filepath.Join(dir, "target")
			if err := os.WriteFile(target, []byte(precious), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(target, lockPath); err != nil {
				t.Skipf("can't make a hard link here: %v", err)
			}
			return func(t *testing.T) {
				if b, err := os.ReadFile(target); err != nil || string(b) != precious { // #nosec G304 -- the test's own file
					t.Errorf("the link's other name = %q, %v; want it unchanged", b, err)
				}
			}
		}},
		{"a directory", func(t *testing.T, lockPath, _ string) func(*testing.T) {
			if err := os.Mkdir(lockPath, 0o700); err != nil {
				t.Fatal(err)
			}
			return func(*testing.T) {}
		}},
		{"a named pipe", func(t *testing.T, lockPath, _ string) func(*testing.T) {
			if err := makeFIFO(lockPath); err != nil {
				t.Skipf("can't make a named pipe here: %v", err)
			}
			return func(*testing.T) {}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			s, err := NewBaselineStore(filepath.Join(dir, "state"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(dir, "state"), 0o700); err != nil {
				t.Fatal(err)
			}
			lockPath := s.LockPath(control, "w1")
			check := tt.plant(t, lockPath, dir)

			l, err := lockWithin(t, s, control, "w1")
			if err == nil {
				_ = l.Close()
			}
			check(t)
			if err == nil {
				t.Fatalf("Lock with %s at the lock path succeeded; want it refused", tt.name)
			}
			if !errors.Is(err, ErrBaselineLockNotRegular) || !strings.Contains(err.Error(), lockPath) {
				t.Errorf("Lock = %v; want ErrBaselineLockNotRegular naming %s", err, lockPath)
			}
		})
	}
}

// TestBaselineStore_LockRecordsHostPIDAndStart pins review round 2 of #1614:
// the lock file recorded only a pid, which names nothing on another host and
// nothing once the process is gone. It records host=<hostname> pid=<n>
// started=<RFC3339>, and a second Lock quotes all three.
func TestBaselineStore_LockRecordsHostPIDAndStart(t *testing.T) {
	s, err := NewBaselineStore(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	control := ControlLocation("bucket", ControlPrefix("nas", "w1"))
	before := time.Now().Add(-time.Second)
	held, err := s.Lock(control, "w1")
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	defer func() { _ = held.Close() }()

	host, err := os.Hostname()
	if err != nil {
		t.Skipf("no hostname: %v", err)
	}
	data, err := os.ReadFile(s.LockPath(control, "w1"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`^host=(\S+) pid=(\d+) started=(\S+)\n$`).FindStringSubmatch(string(data))
	if m == nil {
		t.Fatalf("lock file = %q; want host=<hostname> pid=<n> started=<RFC3339>", data)
	}
	started, err := time.Parse(time.RFC3339, m[3])
	if m[1] != host || m[2] != strconv.Itoa(os.Getpid()) || err != nil || started.Before(before.Truncate(time.Second)) ||
		started.After(time.Now()) {
		t.Errorf("lock file = %q; want host %s, pid %d, started now (%v)", data, host, os.Getpid(), err)
	}

	_, err = s.Lock(control, "w1")
	var locked *BaselineLockedError
	if !errors.As(err, &locked) {
		t.Fatalf("second Lock = %v, want a BaselineLockedError", err)
	}
	if locked.PID != os.Getpid() {
		t.Errorf("locked = %+v; want pid %d", locked, os.Getpid())
	}
	for _, want := range []string{"pid " + m[2], "on host " + host, "started " + m[3]} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q doesn't say %q", err, want)
		}
	}
}

// TestBaselineStore_ReadOnlyLockQuotesNoHolder pins review round 2 of #1614:
// a lock file that can't be written is locked opened for reading, so its
// holder couldn't write its record either, and what the file says was left
// by an earlier holder. The refusal quoted that pid as the holder's.
//
// #2257: the check looked for the record's pid and host anywhere in the
// refusal, which also names the lock file. That is under the test's
// temporary directory, whose name ends in a random number, so a run whose
// number held 99999 failed, with no holder quoted. The refusal is compared
// whole now, and its holder field by field, and the store sits under a
// directory named for the record's pid, so the old check fails every time.
// The holder isn't judged by whether its pid is live: a record of this
// process, as it would write it, is quoted no more than one of a pid that
// can't be.
func TestBaselineStore_ReadOnlyLockQuotesNoHolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write whatever the mode")
	}
	control := ControlLocation("bucket", ControlPrefix("nas", "w1"))
	for name, record := range map[string]string{
		"a bare pid":    "99999\n",
		"a full record": "host=elsewhere pid=99999 started=2026-01-01T00:00:00Z\n",
		"a live pid":    string(lockRecord(time.Now())), // this process's own
	} {
		t.Run(name, func(t *testing.T) {
			s, err := NewBaselineStore(filepath.Join(t.TempDir(), "99999"))
			if err != nil {
				t.Fatal(err)
			}
			path := s.LockPath(control, "w1")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(record), 0o400); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(path, 0o600) }) // #nosec G302 -- restores the test's own file
			if f, err := os.OpenFile(path, os.O_RDWR, 0); err == nil {
				_ = f.Close()
				t.Skip("a read-only mode doesn't stop writes here")
			}
			held, err := s.Lock(control, "w1")
			if err != nil {
				t.Fatalf("Lock on a read-only lock file = %v, want it locked for reading", err)
			}
			defer func() { _ = held.Close() }()

			_, err = s.Lock(control, "w1")
			var locked *BaselineLockedError
			if !errors.As(err, &locked) {
				t.Fatalf("second Lock = %v, want a BaselineLockedError", err)
			}
			if locked.PID != 0 || locked.Host != "" || !locked.Started.IsZero() {
				t.Errorf("second Lock = %+v; want no holder quoted from a lock file its holder couldn't write", locked)
			}
			want := "another process holds the lock " + path + ` for writer "w1" at ` + control
			if err.Error() != want {
				t.Errorf("second Lock = %q\nwant %q: no holder quoted from a lock file its holder couldn't write", err, want)
			}
		})
	}
}

// TestParseLockRecord: only a whole record names a holder. Anything else,
// including a hostname with characters a hostname doesn't have, names none,
// so a refusal never quotes what a damaged or planted file says.
func TestParseLockRecord(t *testing.T) {
	started := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		body string
		want *lockHolderRecord
	}{
		{"host=nas-1.lab pid=4242 started=2026-12-06T10:00:00Z\n", &lockHolderRecord{Host: "nas-1.lab", PID: 4242, Started: started}},
		{"pid=4242 started=2026-12-06T10:00:00Z\n", &lockHolderRecord{PID: 4242, Started: started}},
		{"", nil},
		{"x\n", nil},
		{"4242\n", nil},
		{"-4\n", nil},
		{"host=nas pid=-4 started=2026-12-06T10:00:00Z\n", nil},
		{"host=nas pid=4242\n", nil},
		{"host=nas pid=4242 started=yesterday\n", nil},
		{"host=nas pid=4242 started=2026-12-06T10:00:00Z extra=1\n", nil},
		{"host=nas\x1b[2J pid=4242 started=2026-12-06T10:00:00Z\n", nil},
		{"host=nas pid=4242 started=2026-12-06T10:00:00Z\nhost=b pid=1 started=2026-12-06T10:00:00Z\n", nil},
	} {
		got := parseLockRecord([]byte(tc.body))
		switch {
		case tc.want == nil && got != nil:
			t.Errorf("parseLockRecord(%q) = %+v, want none", tc.body, got)
		case tc.want != nil && (got == nil || got.Host != tc.want.Host || got.PID != tc.want.PID || !got.Started.Equal(tc.want.Started)):
			t.Errorf("parseLockRecord(%q) = %+v, want %+v", tc.body, got, tc.want)
		}
	}
}

func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("can't make a symbolic link here: %v", err)
	}
}
