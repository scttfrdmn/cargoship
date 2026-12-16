//go:build unix && !integration

package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// notifyChildEnv makes the test binary, run again by
// TestNotifyContext_ASecondSignalEndsTheProcess, be the process it signals.
const notifyChildEnv = "CARGOSHIP_TEST_NOTIFY_CONTEXT_CHILD"

// TestNotifyContext_ASecondSignalEndsTheProcess pins the #2314 review's item
// 6 for `ghostship run`: its first SIGINT or SIGTERM stops the agent once
// the cycle has saved its state, and a second ends it at once, as
// exit-codes.md says, for a save that hangs. It used signal.NotifyContext,
// which kept both signals registered until RunE returned, so every signal
// after the first was swallowed and the agent ran on. The process here is a
// copy of the test binary whose "save" hangs for 30 seconds after the first
// SIGTERM.
func TestNotifyContext_ASecondSignalEndsTheProcess(t *testing.T) {
	if os.Getenv(notifyChildEnv) == "1" {
		notifyChild()
		return
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	child := exec.Command(exe, "-test.run=^TestNotifyContext_ASecondSignalEndsTheProcess$")
	child.Env = append(os.Environ(), notifyChildEnv+"=1")
	out, err := child.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, child.Start())
	exited := make(chan error, 1)
	lines := bufio.NewScanner(out)
	waitFor := func(want string) string {
		t.Helper()
		for lines.Scan() {
			if strings.HasPrefix(lines.Text(), want) {
				return lines.Text()
			}
		}
		_ = child.Process.Kill()
		t.Fatalf("the child ended before it printed %q: %v", want, lines.Err())
		return ""
	}

	waitFor("ready")
	require.NoError(t, child.Process.Signal(syscall.SIGTERM))
	assert.Equal(t, "cancelled: terminated signal received", waitFor("cancelled"),
		"the first SIGTERM cancels the context, with the signal as its cause")

	go func() { exited <- child.Wait() }()
	// The release runs as the context is done, so the second signal is sent
	// until the child ends, or for 10 seconds.
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case err := <-exited:
			var ee *exec.ExitError
			require.True(t, errors.As(err, &ee), "the child must be ended by the second SIGTERM: %v", err)
			ws, ok := ee.Sys().(syscall.WaitStatus)
			require.True(t, ok)
			assert.True(t, ws.Signaled() && ws.Signal() == syscall.SIGTERM, "ended by SIGTERM: %v", err)
			return
		case <-tick.C:
			_ = child.Process.Signal(syscall.SIGTERM)
		case <-deadline:
			_ = child.Process.Kill()
			t.Fatalf("a second SIGTERM didn't end the process: notifyContext kept the signal registered (then killed: %v)",
				<-exited)
		}
	}
}

// notifyChild is the child process: it prints "ready", waits for a signal
// to cancel notifyContext's context, prints its cause, then hangs as a
// cycle's save would, and exits 0 if nothing ends it first.
func notifyChild() {
	ctx, _, stop := notifyContext(context.Background())
	defer stop()
	fmt.Println("ready")
	<-ctx.Done()
	fmt.Println("cancelled:", context.Cause(ctx))
	time.Sleep(30 * time.Second)
	os.Exit(0)
}
