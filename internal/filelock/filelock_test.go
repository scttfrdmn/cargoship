package filelock

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// testOptions names the lock as a caller of TryLock does.
var testOptions = Options{Name: "test lock", Owner: "the test", Again: "run the test again"}

// TestTryLock_RefusesASecondHolder: a flock and a LockFileEx lock both belong
// to the open file, so a second open in this process stands in for a second
// process, on Linux, macOS and Windows alike. The refusal names the holder
// its lock file records, this process; once the lock is released it is free.
func TestTryLock_RefusesASecondHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.lock")
	l, err := TryLock(path, testOptions)
	if err != nil {
		t.Fatalf("TryLock: %v", err)
	}
	_, err = TryLock(path, testOptions)
	var held *HeldError
	if !errors.As(err, &held) {
		t.Fatalf("second TryLock = %v, want a *HeldError", err)
	}
	if held.Path != path || held.Holder.PID != os.Getpid() || held.Holder.Started.IsZero() {
		t.Errorf("held = %+v, want path %s and pid %d", held, path, os.Getpid())
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("Close removed the lock file (%v); it leaves it for the next TryLock", err)
	}
	again, err := TryLock(path, testOptions)
	if err != nil {
		t.Fatalf("TryLock after Close: %v", err)
	}
	if err := again.Remove(); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Lstat after Remove = %v, want the lock file gone", err)
	}
	if err := again.Remove(); err != nil {
		t.Errorf("a second Remove = %v, want nothing to do", err)
	}
}

// TestTryLock_TakesAStaleLockFile: a lock file whose holder is gone, as a
// process that crashed leaves it, records that holder, but holds no lock.
// TryLock takes it, and records itself.
func TestTryLock_TakesAStaleLockFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.lock")
	stale := "host=elsewhere pid=99999 started=2026-01-01T00:00:00Z\n"
	if err := os.WriteFile(path, []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := TryLock(path, testOptions)
	if err != nil {
		t.Fatalf("TryLock of a stale lock file = %v, want it taken", err)
	}
	defer func() { _ = l.Remove() }()
	b, err := os.ReadFile(path) // #nosec G304 -- the test's own file
	if err != nil || !strings.Contains(string(b), fmt.Sprintf("pid=%d ", os.Getpid())) {
		t.Errorf("lock file = %q, %v; want this process's record", b, err)
	}
}

// holdEnv names the lock file TestHelperHoldLock takes.
const holdEnv = "CARGOSHIP_FILELOCK_TEST_HOLD"

// TestHelperHoldLock is the process TestTryLock_AKilledHolderLeavesNoLock
// kills: it takes the lock holdEnv names, says so, and waits to be killed.
func TestHelperHoldLock(t *testing.T) {
	path := os.Getenv(holdEnv)
	if path == "" {
		t.Skip("the helper process of TestTryLock_AKilledHolderLeavesNoLock")
	}
	if _, err := TryLock(path, testOptions); err != nil {
		fmt.Printf("error: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("held")
	time.Sleep(2 * time.Minute)
	os.Exit(1)
}

// TestTryLock_AKilledHolderLeavesNoLock pins #3137's rule that a run that
// crashed can't wedge the runs after it: the operating system releases the
// lock as the process that holds it exits, however it exits, here by
// SIGKILL (TerminateProcess on Windows). The refusal while it ran named its
// pid.
func TestTryLock_AKilledHolderLeavesNoLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.lock")
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperHoldLock$") // #nosec G204 -- this test binary
	cmd.Env = append(os.Environ(), holdEnv+"="+path)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	said := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(out).ReadString('\n')
		said <- line
	}()
	select {
	case line := <-said:
		if line != "held\n" {
			t.Fatalf("the helper said %q, want it holding the lock", line)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the helper didn't take the lock within 30s")
	}

	_, err = TryLock(path, testOptions)
	var held *HeldError
	if !errors.As(err, &held) || held.Holder.PID != cmd.Process.Pid {
		t.Fatalf("TryLock while the helper holds the lock = %v, want a *HeldError naming pid %d", err, cmd.Process.Pid)
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	// Windows releases the lock of a process it terminated soon after, not
	// at once.
	deadline := time.Now().Add(10 * time.Second)
	for {
		l, err := TryLock(path, testOptions)
		if err == nil {
			_ = l.Remove()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("TryLock 10s after its holder was killed = %v, want the lock released", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestTryLock_ChecksTheFileAgainOnceLocked pins the #1769 review: TryLock
// checked the lock file's names as it opened it, not once it held the lock.
// A lock file removed between the two was held, a lock that excludes no
// process that creates the file afresh. Remove relies on it: a process that
// opened the file before Remove removed it is refused once it has the lock.
func TestTryLock_ChecksTheFileAgainOnceLocked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows doesn't remove a file a handle holds open, so the file can't go between the open and the lock")
	}
	path := filepath.Join(t.TempDir(), "a.lock")
	o := testOptions
	o.BeforeLock = func(p string) {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	l, err := TryLock(path, o)
	if err == nil {
		_ = l.Close()
		t.Fatal("TryLock held a lock file removed between its open and its lock")
	}
	if !strings.Contains(err.Error(), "test lock "+path+" was removed as it was opened; run the test again") {
		t.Errorf("TryLock = %v, want the lock file's removal named", err)
	}
}

// TestParseRecord: only a whole record names a holder. Anything else,
// including a hostname with characters a hostname doesn't have, names none,
// so a refusal never quotes what a damaged or planted file says.
func TestParseRecord(t *testing.T) {
	started := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		body string
		want *Holder
	}{
		{"host=nas-1.lab pid=4242 started=2026-12-06T10:00:00Z\n", &Holder{Host: "nas-1.lab", PID: 4242, Started: started}},
		{"pid=4242 started=2026-12-06T10:00:00Z\n", &Holder{PID: 4242, Started: started}},
		{"", nil},
		{"x\n", nil},
		{"4242\n", nil},
		{"-4\n", nil},
		{"host=nas pid=-4 started=2026-12-06T10:00:00Z\n", nil},
		{"host=nas pid=4242\n", nil},
		{"host=nas pid=4242 started=yesterday\n", nil},
		{"host=nas pid=4242 started=2026-12-06T10:00:00Z extra=1\n", nil},
		{"host=nas pid=4242 pid=4243 started=2026-12-06T10:00:00Z\n", nil},
		{"host=nas\x1b[2J pid=4242 started=2026-12-06T10:00:00Z\n", nil},
		{"host=nas pid=4242 started=2026-12-06T10:00:00Z\nhost=b pid=1 started=2026-12-06T10:00:00Z\n", nil},
	} {
		got := parseRecord([]byte(tc.body))
		switch {
		case tc.want == nil && got != nil:
			t.Errorf("parseRecord(%q) = %+v, want none", tc.body, got)
		case tc.want != nil && (got == nil || got.Host != tc.want.Host || got.PID != tc.want.PID || !got.Started.Equal(tc.want.Started)):
			t.Errorf("parseRecord(%q) = %+v, want %+v", tc.body, got, tc.want)
		}
	}
}
