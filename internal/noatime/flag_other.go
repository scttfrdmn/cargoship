//go:build !linux

package noatime

// flag is 0: this platform has no open flag that leaves the access time alone.
const flag = 0
