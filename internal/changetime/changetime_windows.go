//go:build windows

package changetime

import (
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// fileBasicInfo is FILE_BASIC_INFO, which GetFileInformationByHandleEx
// gives for FileBasicInfo: the file's times, each a FILETIME's count of
// 100-nanosecond intervals since 1601, and its attributes.
type fileBasicInfo struct {
	CreationTime   int64
	LastAccessTime int64
	LastWriteTime  int64
	ChangeTime     int64
	FileAttributes uint32
	_              uint32 // the structure's padding, to its 8-byte alignment
}

// withChange is a file's stat, as os.File.Stat gives it, and its ChangeTime.
type withChange struct {
	os.FileInfo
	change time.Time
}

// Stat is f's stat, as f.Stat gives it, carrying the file's ChangeTime,
// which Of gives (#2418). It is read from f's handle first, so a change
// between the two reads shows as one. A volume that keeps no ChangeTime
// reports 0, and a handle that can't be asked for it gives none either:
// that stat carries none, and the checks compare the size and modification
// time alone. handleChangeTime's error is dropped here for that reason; its
// test fails on it.
func Stat(f *os.File) (os.FileInfo, error) {
	change, _ := handleChangeTime(f)
	info, err := f.Stat()
	if err != nil || change.IsZero() {
		return info, err
	}
	return withChange{FileInfo: info, change: change}, nil
}

// Of is the ChangeTime info carries, when Stat gave it, or the zero time.
func Of(info os.FileInfo) time.Time {
	if w, ok := info.(withChange); ok {
		return w.change
	}
	return time.Time{}
}

// handleChangeTime is the ChangeTime of the file f's handle is open on: the
// zero time where the volume keeps none, and an error where it can't be read
// (#2424 review: the error was dropped, so a test couldn't tell a reader
// that failed from a volume that keeps none).
func handleChangeTime(f *os.File) (time.Time, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return time.Time{}, err
	}
	var bi fileBasicInfo
	var infoErr error
	if err := rc.Control(func(h uintptr) {
		infoErr = windows.GetFileInformationByHandleEx(windows.Handle(h), windows.FileBasicInfo,
			(*byte)(unsafe.Pointer(&bi)), uint32(unsafe.Sizeof(bi)))
	}); err != nil {
		return time.Time{}, err
	}
	if infoErr != nil {
		return time.Time{}, &os.PathError{Op: "GetFileInformationByHandleEx", Path: f.Name(), Err: infoErr}
	}
	return fromFiletime(bi.ChangeTime), nil
}
