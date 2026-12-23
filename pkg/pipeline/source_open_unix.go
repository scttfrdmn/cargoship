//go:build unix

package pipeline

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/scttfrdmn/cargoship/internal/noatime"
	"github.com/scttfrdmn/cargoship/internal/sourcefs"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
)

// openBelowRoot opens rel, a cleaned path relative to sourceDir, for reading,
// one component at a time (#1711): each directory with openat(O_DIRECTORY |
// O_NOFOLLOW) relative to the one above it, and the file with openat(O_NOFOLLOW).
// No link below the root is followed, however the tree changes during the
// walk: each step opens what its parent's descriptor holds, never a path
// resolved again. A link in any component is refused, naming it.
//
// The file is checked with fstatat before the open, and anything but a
// regular file is refused unopened (#1010: opening a FIFO blocks until a
// writer appears, and a device can act on an open). It is opened O_NONBLOCK, so
// one swapped in after the check doesn't block either, and ensureRegularFile
// refuses it. A file another process holds a lease on is waited for, under
// ctx, when wait is set (openLeasedRetry).
//
// #2273: the root is the run's, held open, when sourceDir is its path (m's
// heldRoot): openat relative to a descriptor opened again on the directory
// the run opened, so a link swapped in on sourceDir's path since then isn't
// followed. Otherwise sourceDir is opened by its path.
func openBelowRoot(ctx context.Context, sourceDir, rel, fullPath string, wait bool, m *smbMounts) (*os.File, error) {
	dir, err := openRunRoot(sourceDir, m)
	if err != nil {
		// Can't anchor a root (e.g. sourceDir vanished): fail closed.
		return nil, fmt.Errorf("open source root %q: %w", sourceDir, err)
	}
	defer func() { _ = unix.Close(dir) }()

	parts := strings.Split(rel, string(os.PathSeparator))
	for i, name := range parts[:len(parts)-1] {
		next, err := openatRetry(dir, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC)
		if err != nil {
			return nil, componentError(dir, name, fullPath, filepath.Join(parts[:i+1]...), err)
		}
		_ = unix.Close(dir)
		dir = next
	}

	leaf := parts[len(parts)-1]
	var st unix.Stat_t
	if err := ignoringEINTR(func() error { return unix.Fstatat(dir, leaf, &st, unix.AT_SYMLINK_NOFOLLOW) }); err != nil {
		return nil, &os.PathError{Op: "fstatat", Path: fullPath, Err: err}
	}
	if mode := modeType(uint32(st.Mode)); mode&os.ModeSymlink != 0 { //nolint:gosec // G115: a mode is 16 or 32 bits
		return nil, linkOnPathError(fullPath, "")
	} else if !mode.IsRegular() {
		return nil, notRegularFile(fullPath, mode)
	}

	f, err := noatime.OpenWith(func(flag int) (*os.File, error) {
		fd, err := openLeasedRetry(ctx, dir, leaf, fullPath, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC|flag, wait)
		if err != nil {
			return nil, err // as it is, so noatime can tell a refused flag
		}
		if err := unix.SetNonblock(fd, false); err != nil {
			_ = unix.Close(fd)
			return nil, err
		}
		return os.NewFile(uintptr(fd), fullPath), nil
	})
	if err != nil {
		return nil, componentError(dir, leaf, fullPath, "", err)
	}
	return f, ensureRegularFile(f, fullPath)
}

// componentError is the error of an openat of name in dir that failed with
// err: a refusal of a link when name is one now (O_NOFOLLOW fails with ELOOP,
// or EMLINK on FreeBSD), otherwise err as a *os.PathError for fullPath, so a
// file gone since the scan is still os.ErrNotExist. component is name's path
// relative to the source root, or "" for the file itself.
func componentError(dir int, name, fullPath, component string, err error) error {
	var st unix.Stat_t
	if ignoringEINTR(func() error { return unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW) }) == nil &&
		st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return linkOnPathError(fullPath, component)
	}
	if component != "" && errors.Is(err, unix.ENOTDIR) {
		pe := &os.PathError{Op: "openat", Path: fullPath, Err: err}
		return notAFile(pe, "refusing to read %q: %s on its path is no longer a directory: %v", fullPath, component, pe)
	}
	return &os.PathError{Op: "openat", Path: fullPath, Err: err}
}

// openatRetry is unix.Openat, retried on EINTR as package os retries its opens.
func openatRetry(dir int, name string, flags int) (int, error) {
	for {
		fd, err := openat(dir, name, flags, 0)
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}

// openat is unix.Openat; tests replace it.
var openat = unix.Openat

// leaseBreakWait bounds how long openLeasedRetry waits for a lease to be
// broken: Linux's default /proc/sys/fs/lease-break-time, 45 s, after which the
// kernel breaks the lease itself.
var leaseBreakWait = 45 * time.Second

// openLeasedRetry is openatRetry for the file, opened O_NONBLOCK (#1711
// review). On Linux an O_NONBLOCK open of a file another process holds a
// conflicting lease on (an SMB or NFS server, for a client's cached copy)
// fails with EWOULDBLOCK at once, rather than blocking while the lease is
// broken; the break still starts. It is retried, with a backoff, until the
// holder has let go or leaseBreakWait has passed, and then the error names the
// lease.
//
// #1732 review round 3: the wait ends when ctx does, with ctx's error, so an
// interrupt isn't held up by leased files. Without wait (the compression
// probe) a leased file is refused at once.
func openLeasedRetry(ctx context.Context, dir int, name, fullPath string, flags int, wait bool) (int, error) {
	deadline := time.Now().Add(leaseBreakWait)
	backoff := 10 * time.Millisecond
	for {
		fd, err := openatRetry(dir, name, flags)
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			return fd, err
		}
		if !wait {
			return -1, fmt.Errorf("another process holds a lease on %s (as an SMB or NFS server does for a "+
				"client's cached copy): %w", filepath.Base(fullPath), err)
		}
		if time.Now().Add(backoff).After(deadline) {
			return -1, fmt.Errorf("another process holds a lease on %s (as an SMB or NFS server does for a "+
				"client's cached copy), and it wasn't given up within %s: %w", filepath.Base(fullPath), leaseBreakWait, err)
		}
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return -1, fmt.Errorf("waiting for another process to give up its lease on %s: %w",
				filepath.Base(fullPath), ctx.Err())
		case <-t.C:
		}
		if backoff *= 2; backoff > time.Second {
			backoff = time.Second
		}
	}
}

// openedIdentity is the identity of the file f is open on, as
// scanTrail.identity gives the scan's (statIdentity).
func openedIdentity(f *os.File, m *smbMounts) (string, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return "", err
	}
	var st scanStat
	var statErr error
	if err := rc.Control(func(fd uintptr) {
		st, statErr = statIdentity(int(fd), "", m) //nolint:gosec // G115: a descriptor fits an int
	}); err != nil {
		return "", err
	}
	return st.id, statErr
}

// scanDir is a directory the scan holds open: a descriptor.
type scanDir = int

// invalidScanDir is no directory: an open's result when it fails.
const invalidScanDir scanDir = -1

// openScanRoot opens the scan's root directory, by its path: a link there is
// followed, as openBelowRoot follows one (it is the source the user named).
// A run's scan opens the root it holds instead (openRunRoot).
func openScanRoot(path string) (scanDir, error) {
	fd, err := openatRetry(unix.AT_FDCWD, path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC)
	if err != nil {
		return -1, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return fd, nil
}

// openScanDir opens directory name in parent, relative to parent and without
// following a link, as openBelowRoot opens each directory on a path. It is
// errNowLink when name is now a link, and errNoLongerDir when it is now
// something else. m is the run's mounts.
func openScanDir(parent scanDir, name string, m *smbMounts) (scanDir, error) {
	fd, err := openatRetry(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC)
	if err == nil {
		return fd, nil
	}
	if st, serr := statIdentity(parent, name, m); serr == nil {
		switch {
		case st.mode&os.ModeSymlink != 0:
			return -1, errNowLink
		case !st.mode.IsDir():
			return -1, errNoLongerDir
		}
	}
	return -1, &os.PathError{Op: "openat", Path: name, Err: err}
}

// entryIdentity is what the scan records of name in parent (scanStat), not
// following a link, on the run's mounts m.
func entryIdentity(parent scanDir, name string, m *smbMounts) (scanStat, error) {
	st, err := statIdentity(parent, name, m)
	if err != nil {
		return scanStat{}, &os.PathError{Op: "fstatat", Path: name, Err: err}
	}
	return st, nil
}

// closeScanDir closes a directory openScanRoot or openScanDir opened.
func closeScanDir(d scanDir) { _ = unix.Close(d) }

// fstatIdentity is statIdentity with fstatat (fstat when name is ""), on a
// file system of type fsType, with birth, the birth time statx gave or ""
// (smbMounts.sourceIdentity, on the run's mounts m). stat gives none on
// Linux, and where it has one (macOS, FreeBSD) it can be changed
// (source_identity_other.go).
func fstatIdentity(dir int, name string, fsType int64, birth string, m *smbMounts) (scanStat, error) {
	var st unix.Stat_t
	err := ignoringEINTR(func() error {
		if name == "" {
			return unix.Fstat(dir, &st)
		}
		return unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	})
	if err != nil {
		return scanStat{}, err
	}
	return scanStat{
		id:    m.sourceIdentity(uint64(st.Dev), st.Ino, fsType, birth), //nolint:gosec // G115: a device number is never negative
		mode:  modeType(uint32(st.Mode)),                               //nolint:gosec // G115: a mode is 16 or 32 bits
		size:  st.Size,
		atime: time.Unix(st.Atim.Unix()),
		mtime: time.Unix(st.Mtim.Unix()),
		ctime: time.Unix(st.Ctim.Unix()),
	}, nil
}

// ignoringEINTR calls fn until it returns an error other than EINTR.
func ignoringEINTR(fn func() error) error {
	for {
		if err := fn(); !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

// modeType is the os.FileMode type bits of a stat mode.
func modeType(mode uint32) os.FileMode {
	switch mode & unix.S_IFMT {
	case unix.S_IFREG:
		return 0
	case unix.S_IFDIR:
		return os.ModeDir
	case unix.S_IFLNK:
		return os.ModeSymlink
	case unix.S_IFIFO:
		return os.ModeNamedPipe
	case unix.S_IFSOCK:
		return os.ModeSocket
	case unix.S_IFCHR:
		return os.ModeDevice | os.ModeCharDevice
	case unix.S_IFBLK:
		return os.ModeDevice
	}
	return os.ModeIrregular
}

// The statfs f_type of Linux's SMB clients: cifs and smb3 (CIFS_SUPER_MAGIC,
// SMB2_SUPER_MAGIC) and the old smbfs (SMB_SUPER_MAGIC).
const (
	cifsSuperMagic = 0xFF534D42
	smb2SuperMagic = 0xFE534D42
	smbSuperMagic  = 0x517B
)

// The statfs f_type of the Linux file systems that set a file's birth time
// once, when it is created (#1732 review round 5): ext2/3/4
// (EXT4_SUPER_MAGIC), xfs, btrfs and tmpfs.
const (
	ext4SuperMagic  = 0xEF53
	xfsSuperMagic   = 0x58465342
	btrfsSuperMagic = 0x9123683E
	tmpfsMagic      = 0x01021994
)

// identityFields is what a source file's identity is made of here, for a
// message.
const identityFields = "device and inode"

// smbMounts is, for one pipeline run, whether each SMB mount the run reads
// from numbers its inodes from the server's file IDs (#1732 review rounds 5
// and 6). A device is looked up once in a run, so the scan and the read of a
// file judge its identity alike. Round 6: it was kept for the life of the
// process. A cifs mount has an anonymous device number, which the kernel
// gives the next mount once it is unmounted, and `ghostship run` runs every
// cycle in one process, so after a remount between cycles the answer was the
// old mount's. Pipeline.Run makes one for each run, which all its stages
// share; round 7: a stage built outside a run (`cargoship estimate`'s scan)
// gets its own from its constructor. A nil *smbMounts, which no stage has,
// looks a device up each time it is asked.
//
// #2273: it also holds the run's source root, open, since every read of the
// run is given the run's smbMounts (heldRoot).
type smbMounts struct {
	root      *sourcefs.Root // the run's source root (Pipeline.Run); nil for a stage built outside a run
	mu        sync.Mutex
	serverino map[uint64]bool // by device, once looked up
	// mountinfo opens /proc/self/mountinfo; tests replace it.
	mountinfo func() (io.ReadCloser, error)
	// warn is where a mountinfo that can't be read is said, once for each
	// device in the run.
	warn io.Writer
}

// newSMBMounts returns a run's smbMounts.
func newSMBMounts() *smbMounts {
	return &smbMounts{serverino: map[uint64]bool{}, mountinfo: openMountInfo, warn: termsafe.Stderr()}
}

// openMountInfo opens the mount table of the process's mount namespace. Tests
// replace it, to count a run's reads of it (#1732 review round 7).
var openMountInfo = func() (io.ReadCloser, error) { return os.Open("/proc/self/mountinfo") }

// sourceIdentity is a source file's identity (#1711 review): its device and
// inode number and, on a file system of type fsType (statfs's f_type; 0
// where it isn't read) that sets it once, birth, the birth time statx gave
// ("@sec.nsec", or "") (#1732 review rounds 3 to 5).
//
// The birth time only tells a file apart from another given the inode number
// of one removed between the scan and the read, so it is used only where it
// is reliable. Round 5: on overlayfs a touch, append or chmod of a file in a
// lower layer copies it up into a new inode, with a new birth time, and on
// SMB the server can carry a removed file's creation time over to a new one
// given its name (NTFS tunneling) or derive one from the file's other times
// (Samba). Each false mismatch failed a whole backup.
//
// On Linux's SMB client the inode number is kept where the mount numbers
// inodes from the server's file IDs (serverino, the default; serverInodes),
// and left out where it makes them up (noserverino): there the identity is
// the device alone, and a file renamed over the scanned one isn't seen.
func (m *smbMounts) sourceIdentity(dev, ino uint64, fsType int64, birth string) string {
	switch uint32(fsType) { //nolint:gosec // G115: f_type magics are 32 bits; a 32-bit f_type is negative
	case ext4SuperMagic, xfsSuperMagic, btrfsSuperMagic, tmpfsMagic:
		return fmt.Sprintf("%d:%d", dev, ino) + birth
	case cifsSuperMagic, smb2SuperMagic, smbSuperMagic:
		if !m.serverInodes(dev) {
			return fmt.Sprintf("%d:-", dev)
		}
	}
	return fmt.Sprintf("%d:%d", dev, ino)
}

// serverInodes reports whether the SMB mount of device dev numbers its
// inodes from the server's persistent file IDs (#1732 review round 5): its
// super options in the mount table include serverino, the cifs default,
// which the client drops by itself, and says so there, when the server gives
// none. With noserverino it makes inode numbers up, and another for the same
// file once its inode leaves the cache. A mount table that can't be read is
// said on m.warn (round 6: it wasn't), and leaves the inode number out.
func (m *smbMounts) serverInodes(dev uint64) bool {
	if m == nil {
		m = newSMBMounts()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.serverino[dev]; ok {
		return v
	}
	majMin := fmt.Sprintf("%d:%d", unix.Major(dev), unix.Minor(dev))
	serverino, err := m.read(majMin)
	if err != nil {
		_, _ = fmt.Fprintf(m.warn, "⚠️  the mount table can't be read (%v), so the SMB mount of device %s is taken to make "+
			"its inode numbers up: its files' identity is the device only, and the check that a file wasn't replaced "+
			"since the scan is weaker there\n", err, majMin)
	}
	m.serverino[dev] = serverino
	return serverino
}

// read reports whether the mount table has an SMB mount of device majMin
// with serverino (cifsServerInodes).
func (m *smbMounts) read(majMin string) (bool, error) {
	r, err := m.mountinfo()
	if err != nil {
		return false, err
	}
	defer func() { _ = r.Close() }()
	return cifsServerInodes(r, majMin)
}

// cifsServerInodes reports whether mountinfo, in /proc/self/mountinfo's
// format, has an SMB mount (cifs, smb3) of device majMin ("major:minor")
// whose super options include serverino.
func cifsServerInodes(mountinfo io.Reader, majMin string) (bool, error) {
	sc := bufio.NewScanner(mountinfo)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		// ID, parent ID, major:minor, root, mount point, options, optional
		// fields, "-", type, source, super options.
		fields := strings.Fields(sc.Text())
		if len(fields) < 10 || fields[2] != majMin {
			continue
		}
		sep := slices.Index(fields[6:], "-")
		if sep < 0 || len(fields) < 6+sep+4 {
			continue
		}
		fsType, superOptions := fields[6+sep+1], fields[6+sep+3]
		if fsType != "cifs" && fsType != "smb3" {
			continue
		}
		return slices.Contains(strings.Split(superOptions, ","), "serverino"), nil
	}
	return false, sc.Err()
}
