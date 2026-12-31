//go:build windows

package resume

import "syscall"

// errThere is the error a Mkdir gives here for a path that something is
// already at, as MkdirAll's for a symbolic link to nothing: readyStateDir
// gives it for one, so a dry run's refusal is the delete's word for word
// (#3155 review, round 8).
func errThere() error { return syscall.ERROR_ALREADY_EXISTS }
