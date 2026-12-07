package pipeline

import "os"

// OpenSourceFile opens path, a file below root, for reading as an upload's
// archiver opens a source file (#1821). It follows no symbolic link below
// root, in any component (root itself may be one), and refuses a FIFO, socket
// or device before opening it, so a read can't block on one or leave the
// tree. A missing file's error matches fs.ErrNotExist. Callers must Close the
// returned file.
func OpenSourceFile(root, path string) (*os.File, error) {
	return probeContainedSourceFile(root, path, "", nil)
}
