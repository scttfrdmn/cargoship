package restore

import "time"

// The job store's file operations wait out transient sharing errors, as the
// budget store's do (pkg/aws/cost/store_fs.go, #1031). On Windows a rename
// over a job file, or its removal, is refused while another handle has it
// open without FILE_SHARE_DELETE, as Go's os.Open, and so every other
// cargoship process reading the job, opens it, and so do antivirus scanners.
// A file being replaced refuses new opens the same way, for a moment. Each
// clears within milliseconds, so the operation is tried again, for a while
// (#3006 review, item 1). On other platforms isTransientFileError is always
// false, and each is one plain call.

const (
	// transientFileRetryWindow bounds the retrying: long enough to outlast a
	// reader's or a scanner's handle, short enough not to hang a command on a
	// real permission error.
	transientFileRetryWindow = 2 * time.Second

	transientFileFirstWait = time.Millisecond
	transientFileMaxWait   = 50 * time.Millisecond
)

// retryTransient runs op until it succeeds, fails with an error that isn't
// transient, or the window has passed, backing off from 1 ms to 50 ms
// between attempts. It returns op's last error.
func retryTransient(op func() error) error {
	deadline := time.Now().Add(transientFileRetryWindow)
	wait := transientFileFirstWait
	for {
		err := op()
		if err == nil || !isTransientFileError(err) || !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(wait)
		if wait < transientFileMaxWait {
			wait *= 2
		}
	}
}
