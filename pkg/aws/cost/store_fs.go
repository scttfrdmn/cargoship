package cost

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"
)

// File operations on the local budget store that wait out transient sharing
// errors (#1031). On Windows, replacing budgets.json by rename fails with
// "Access is denied" while any other handle has it open without
// FILE_SHARE_DELETE. Go's os.Open, and so every concurrent Load, opens it that
// way, and so do antivirus scanners and the search indexer. A file that is
// being replaced, or a lock file that is being removed, refuses new opens the
// same way until the last handle closes. Each of these clears within
// milliseconds, so the operation is retried instead of failing the save. On
// other platforms isTransientFileError is always false and each helper is
// one plain call.

const (
	// transientFileRetryWindow bounds the retrying: long enough to outlast a
	// reader's or a scanner's handle, short enough not to hang a command on a
	// real permission error.
	transientFileRetryWindow = 2 * time.Second

	transientFileFirstWait = time.Millisecond
	transientFileMaxWait   = 50 * time.Millisecond
)

// retryTransient runs op until it succeeds, fails with an error transient
// does not accept, or window has passed, backing off from 1ms to 50ms between
// attempts. It returns op's last error.
func retryTransient(window time.Duration, transient func(error) bool, op func() error) error {
	deadline := time.Now().Add(window)
	wait := transientFileFirstWait
	for {
		err := op()
		if err == nil || !transient(err) || !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(wait)
		if wait < transientFileMaxWait {
			wait *= 2
		}
	}
}

// replaceFile renames from over to, waiting out transient sharing errors.
func replaceFile(from, to string) error {
	return retryTransient(transientFileRetryWindow, isTransientFileError, func() error {
		return os.Rename(from, to)
	})
}

// readStoreFile reads path, waiting out transient sharing errors, to at
// most maxStoreDocBytes (readBounded, #3003): a file over the bound is a
// *storeDocTooLargeError.
func readStoreFile(path string) ([]byte, error) {
	var data []byte
	err := retryTransient(transientFileRetryWindow, isTransientFileError, func() error {
		var rErr error
		data, rErr = readFileBounded(path, maxStoreDocBytes)
		return rErr
	})
	return data, err
}

// readFileBounded reads the file at path to at most limit bytes
// (readBounded).
func readFileBounded(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // the store path is derived from home/XDG, not user input
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	size := int64(-1)
	if info, err := f.Stat(); err == nil && info.Mode().IsRegular() {
		size = info.Size()
	}
	return readBounded(f, size, limit)
}

// maxStoreDocBytes bounds each read of a budget store's documents, local
// or in S3: the budgets, the accrual ledger and its listing record, and the
// budget gate's reservations (#3003). Anyone who can write to a store
// could plant a multi-GB one, and every gate and fleet agent that read it
// ran out of memory. It errs high, far above any such document cargoship
// writes in use: each budget record, accrual entry, listing or reservation
// is a kilobyte or less of JSON (an accrual entry about 750 bytes), the
// budgets keep at most 10,000 records, the reservations are only those of
// uploads in flight, and an S3 store's ledger is in 16 shards. A ledger or
// listing record of its own this size holds over 250,000 entries: the
// error says how to tell, and to report one that does.
const maxStoreDocBytes = 256 << 20

// storeDocTooLargeError is a budget store document over the bound
// (readBounded), which nothing reads, takes for empty, or writes over. It
// matches ErrBudgetStoreCorrupt, a document that can't be used, so the gate
// refuses as it does on one that can't be parsed, and no read of it is
// served from a local mirror. Its callers name the document, and say what
// to do with one that isn't cargoship's.
type storeDocTooLargeError struct {
	// size is its size, or -1 when all that is known is that it is over
	// limit.
	size, limit int64
}

func (e *storeDocTooLargeError) Error() string {
	size := "more than " + strconv.FormatInt(e.limit, 10) + " bytes"
	if e.size >= 0 {
		size = strconv.FormatInt(e.size, 10) + " bytes"
	}
	return fmt.Sprintf("it holds %s, over the %d bytes (%d MiB) cargoship reads of a budget store document, so it reads "+
		"none of it. To tell whether cargoship wrote it, look at how it starts and at its size: cargoship writes JSON, a "+
		"kilobyte or less for each budget record, accrual entry, listing or reservation, so one of its own this size holds "+
		"over %d of them. One that isn't JSON, or holds far fewer, another writer made. One that is cargoship's has outgrown "+
		"what this release reads: report it (https://github.com/scttfrdmn/cargoship/issues), and keep it", size, e.limit,
		e.limit>>20, e.limit>>10)
}

// Is reports whether target is ErrBudgetStoreCorrupt.
func (e *storeDocTooLargeError) Is(target error) bool { return target == ErrBudgetStoreCorrupt }

// readBounded reads all of r, a budget store document of size bytes, or of
// a size not known when size is negative, to at most limit bytes (#3003).
// One over the bound is a *storeDocTooLargeError: refused unread when its
// size says so, and else once a read past the bound finds more.
func readBounded(r io.Reader, size, limit int64) ([]byte, error) {
	if size > limit {
		return nil, &storeDocTooLargeError{size: size, limit: limit}
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, &storeDocTooLargeError{size: -1, limit: limit}
	}
	return data, nil
}

// objectSize is an S3 object's size as a GetObject response's
// ContentLength gives it, for readBounded: -1 when it gives none.
func objectSize(contentLength *int64) int64 {
	if contentLength == nil {
		return -1
	}
	return *contentLength
}

// isStoreDocTooLarge reports whether err is a *storeDocTooLargeError.
func isStoreDocTooLarge(err error) bool {
	var e *storeDocTooLargeError
	return errors.As(err, &e)
}

// removeStoreFile removes path, waiting out transient sharing errors. A path
// that is already gone is not an error.
func removeStoreFile(path string) error {
	err := retryTransient(transientFileRetryWindow, isTransientFileError, func() error {
		return os.Remove(path)
	})
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
