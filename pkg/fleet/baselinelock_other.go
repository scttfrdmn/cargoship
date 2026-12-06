//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || windows)

package fleet

import (
	"fmt"
	"os"
	"runtime"
)

// lockFile refuses: this platform has no file lock the agent uses, and an
// agent that can't lock its writer's baseline doesn't run (#1614).
func lockFile(*os.File) error {
	return fmt.Errorf("locking a file isn't supported on %s", runtime.GOOS)
}

func unlockFile(*os.File) error { return nil }
